package helper

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"

	"github.com/gin-gonic/gin"
)

const (
	InitialScannerBufferSize    = 64 << 10  // 64KB (64*1024)
	DefaultMaxScannerBufferSize = 128 << 20 // 128MB (128*1024*1024) default SSE buffer size
	DefaultPingInterval         = 10 * time.Second
	// streamWriteTimeout bounds a write blocked on a client that stopped
	// reading so the unconditional wg.Wait() in cleanup can always finish.
	// Without it, a connected client with a full TCP buffer (no server
	// WriteTimeout) could hang the handler forever. StreamWriteBudget adds the
	// time a client reading at streamMinClientRate needs for the data.
	streamWriteTimeout      = 30 * time.Second
	streamMinClientRate     = 8 << 10 // bytes per second
	streamMaxWriteCarryOver = 10 * time.Minute
)

func getScannerBufferSize() int {
	if constant.StreamScannerMaxBufferMB > 0 {
		return constant.StreamScannerMaxBufferMB << 20
	}
	return DefaultMaxScannerBufferSize
}

func NewStreamScanner(reader io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, InitialScannerBufferSize), getScannerBufferSize())
	return scanner
}

func copyCodexSSEHeaders(c *gin.Context, resp *http.Response) {
	if c == nil || c.Writer == nil || resp == nil {
		return
	}
	// codex
	for _, name := range []string{"X-Reasoning-Included", "X-Codex-Turn-State"} {
		values := resp.Header.Values(name)
		if !service.ShouldCopyUpstreamHeader(c, name, values) {
			continue
		}
		for _, value := range values {
			if value != "" {
				c.Writer.Header().Add(name, value)
			}
		}
	}
}

// StreamWriteBudget gives the writes of one stream a deadline of
// streamWriteTimeout past the time a client reading at streamMinClientRate
// needs for everything written so far. A fixed deadline per write cut slow
// clients off in the middle of a multi-megabyte image event, and the timeout
// looked like a client disconnect. The budget carries over between writes
// because the kernel can still hold megabytes of earlier writes and wakes a
// blocked writer only after a large part of them drains. A client that stops
// reading is still cut off once the budget runs out. Callers serialize writes.
type StreamWriteBudget struct {
	drainBy time.Time
}

// Deadline returns the write deadline for n more bytes written at now.
// Prior carry-over is capped at streamMaxWriteCarryOver because a kernel socket
// buffer cannot hold arbitrary megabytes of earlier writes; otherwise a fast
// client that stalls after a large burst would defer write timeouts for hours.
func (b *StreamWriteBudget) Deadline(now time.Time, n int) time.Time {
	if b.drainBy.Before(now) {
		b.drainBy = now
	}
	if maxCarry := now.Add(streamMaxWriteCarryOver); b.drainBy.After(maxCarry) {
		b.drainBy = maxCarry
	}
	b.drainBy = b.drainBy.Add(time.Duration(n) * time.Second / streamMinClientRate)
	return b.drainBy.Add(streamWriteTimeout)
}

// streamResponseWriter sets the connection write deadline from its budget
// before every write. Writers that don't support deadlines (e.g. httptest
// recorders) are silently ignored.
type streamResponseWriter struct {
	gin.ResponseWriter
	budget StreamWriteBudget
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(p)))
	return w.ResponseWriter.Write(p)
}

func (w *streamResponseWriter) WriteString(s string) (int, error) {
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(w.budget.Deadline(time.Now(), len(s)))
	return w.ResponseWriter.WriteString(s)
}

// Unwrap lets http.ResponseController reach the connection.
func (w *streamResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func StreamScannerHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, dataHandler func(data string, sr *StreamResult)) {
	_ = streamScannerHandler(c, resp, info, "", dataHandler)
}

// StreamScannerHandlerWithGate holds neutral upstream events until the first
// protocol-valid content event or until the held prefix reaches its cap. A
// returned error is safe for transparent failover only while
// info.StreamStatus.IsCommitted() is false.
func StreamScannerHandlerWithGate(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, protocol StreamProtocol, dataHandler func(data string, sr *StreamResult)) *types.NewAPIError {
	return streamScannerHandler(c, resp, info, protocol, dataHandler)
}

type streamIdleReader struct {
	io.Reader
	timer   *time.Ticker
	timeout time.Duration
}

func (r *streamIdleReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

func streamScannerHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, protocol StreamProtocol, dataHandler func(data string, sr *StreamResult)) *types.NewAPIError {

	if resp == nil || dataHandler == nil || info == nil {
		return nil
	}
	gateEnabled := protocol != ""

	// 无条件新建 StreamStatus
	if gateEnabled {
		info.StreamStatus = relaycommon.NewGatedStreamStatus()
	} else {
		info.StreamStatus = relaycommon.NewStreamStatus()
	}

	ctx, cancel := context.WithCancel(context.Background())

	// A positive channel value wins; 0 or unset falls back to the global
	// STREAMING_TIMEOUT. When neither is positive, idleC stays nil and the
	// stream has no idle timer.
	streamingTimeout := time.Duration(constant.StreamingTimeout) * time.Second
	if settings := info.ChannelOtherSettings.Reliability; settings != nil && settings.StreamingIdleTimeoutSeconds != nil && *settings.StreamingIdleTimeoutSeconds > 0 {
		streamingTimeout = time.Duration(*settings.StreamingIdleTimeoutSeconds) * time.Second
	}
	var idleC <-chan time.Time
	var ticker *time.Ticker
	if streamingTimeout > 0 {
		ticker = time.NewTicker(streamingTimeout)
		idleC = ticker.C
	}

	var streamReader io.Reader = resp.Body
	if ticker != nil {
		streamReader = &streamIdleReader{Reader: resp.Body, timer: ticker, timeout: streamingTimeout}
	}
	var (
		stopChan    = make(chan bool, 3) // 增加缓冲区避免阻塞
		scanner     = NewStreamScanner(streamReader)
		pingTicker  *time.Ticker
		writeMutex  sync.Mutex     // Mutex to protect concurrent writes
		wg          sync.WaitGroup // 用于等待所有 goroutine 退出
		cleanupOnce sync.Once
		stopOnce    sync.Once
	)

	stop := func() {
		stopOnce.Do(func() {
			close(stopChan)
		})
	}

	generalSettings := operation_setting.GetGeneralSetting()
	pingEnabled := generalSettings.PingIntervalEnabled && !info.DisablePing
	pingInterval := time.Duration(generalSettings.PingIntervalSeconds) * time.Second
	if pingInterval <= 0 {
		pingInterval = DefaultPingInterval
	}

	if pingEnabled {
		pingTicker = time.NewTicker(pingInterval)
	}

	logger.LogDebug(c, "relay timeout seconds: %d", common.RelayTimeout)
	logger.LogDebug(c, "relay max idle conns: %d", common.RelayMaxIdleConns)
	logger.LogDebug(c, "relay max idle conns per host: %d", common.RelayMaxIdleConnsPerHost)
	logger.LogDebug(c, "streaming timeout seconds: %d", int64(streamingTimeout.Seconds()))
	logger.LogDebug(c, "ping interval seconds: %d", int64(pingInterval.Seconds()))

	cleanup := func() {
		cleanupOnce.Do(func() {
			cancel()
			stop()
			if resp.Body != nil {
				_ = resp.Body.Close()
			}

			if ticker != nil {
				ticker.Stop()
			}
			if pingTicker != nil {
				pingTicker.Stop()
			}

			wg.Wait()
		})
	}
	// Ensure gin.Context is not returned to Gin's pool while any stream goroutine can still use it.
	defer cleanup()

	scanner.Split(bufio.ScanLines)
	if !gateEnabled {
		// Finish the request keepalive before changing headers. The scanner owns
		// subsequent ping and data writes through its shared write mutex.
		stopStreamKeepAlive(c)
		copyCodexSSEHeaders(c, resp)
		SetEventStreamHeaders(c)
	}

	ctx = context.WithValue(ctx, "stop_chan", stopChan)

	// Handle ping data sending with improved error handling
	if pingEnabled && pingTicker != nil {
		wg.Add(1)
		gopool.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					logger.LogError(c, fmt.Sprintf("ping goroutine panic: %v", r))
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("ping panic: %v", r))
					stop()
				}
				logger.LogDebug(c, "ping goroutine exited")
				wg.Done()
			}()

			// 添加超时保护，防止 goroutine 无限运行
			maxPingDuration := 30 * time.Minute // 最大 ping 持续时间
			pingTimeout := time.NewTimer(maxPingDuration)
			defer pingTimeout.Stop()

			for {
				select {
				case <-pingTicker.C:
					if gateEnabled && !info.StreamStatus.IsCommitted() {
						continue
					}
					var err error
					func() {
						writeMutex.Lock()
						defer writeMutex.Unlock()
						err = PingData(c)
					}()
					if err != nil {
						logger.LogError(c, "ping data error: "+err.Error())
						info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPingFail, err)
						return
					}
					logger.LogDebug(c, "ping data sent")
				case <-ctx.Done():
					return
				case <-stopChan:
					return
				case <-c.Request.Context().Done():
					// 监听客户端断开连接
					return
				case <-pingTimeout.C:
					logger.LogError(c, "ping goroutine max duration reached")
					return
				}
			}
		})
	}

	dataChan := make(chan string, 10)
	sr := newStreamResult(info.StreamStatus)
	var precommitErr error
	var precommitMu sync.Mutex
	setPrecommitErr := func(err error) {
		precommitMu.Lock()
		if precommitErr == nil {
			precommitErr = err
		}
		precommitMu.Unlock()
	}

	wg.Add(1)
	gopool.Go(func() {
		defer func() {
			if r := recover(); r != nil {
				logger.LogError(c, fmt.Sprintf("data handler goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("handler panic: %v", r))
			}
			stop()
			wg.Done()
		}()
		for data := range dataChan {
			sr.reset()
			func() {
				writeMutex.Lock()
				defer writeMutex.Unlock()
				dataHandler(data, sr)
			}()
			if sr.IsStopped() {
				return
			}
		}
	})

	// Scanner goroutine with improved error handling
	wg.Add(1)
	common.RelayCtxGo(ctx, func() {
		defer func() {
			close(dataChan)
			if r := recover(); r != nil {
				logger.LogError(c, fmt.Sprintf("scanner goroutine panic: %v", r))
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonPanic, fmt.Errorf("scanner panic: %v", r))
			}
			stop()
			logger.LogDebug(c, "scanner goroutine exited")
			wg.Done()
		}()

		buffered := make([]string, 0, 8)
		bufferedEvents := 0
		bufferedBytes := 0
		totalBufferedBytes := 0
		// commitBufferedStream opens the gate: it publishes the SSE headers,
		// marks the attempt as owning the response and replays every event held
		// back so far. It reports false when the request is going away and the
		// scanner must stop.
		commitBufferedStream := func() bool {
			writeMutex.Lock()
			stopStreamKeepAlive(c)
			copyCodexSSEHeaders(c, resp)
			SetEventStreamHeaders(c)
			info.StreamStatus.MarkCommitted()
			writeMutex.Unlock()
			for _, pending := range buffered {
				select {
				case dataChan <- pending:
				case <-ctx.Done():
					return false
				case <-stopChan:
					return false
				}
			}
			buffered = nil
			return true
		}
		for scanner.Scan() {
			// 检查是否需要停止
			select {
			case <-stopChan:
				return
			case <-ctx.Done():
				return
			default:
			}

			data := scanner.Text()
			logger.LogDebug(c, "stream scanner data: %s", data)

			data, hasDataPrefix := strings.CutPrefix(data, "data:")
			data = strings.TrimSpace(data)
			if !hasDataPrefix && data != "[DONE]" {
				continue
			}
			if data == "" {
				continue
			}
			if gateEnabled && !info.StreamStatus.IsCommitted() {
				verdict := classifyStreamFrame(protocol, data)
				switch verdict {
				case streamFrameError:
					err := &StreamPrecommitFailure{Reason: "upstream_error", Frame: truncateStreamFrame(data)}
					setPrecommitErr(err)
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, err)
					return
				case streamFrameMalformed:
					err := &StreamPrecommitFailure{Reason: "malformed_event", Frame: truncateStreamFrame(data)}
					setPrecommitErr(err)
					info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonHandlerStop, err)
					return
				case streamFrameTerminal:
					// A bare termination marker is only suspicious when the
					// upstream produced nothing at all. After any neutral event
					// it is a legitimate content-free completion (usage-only
					// tail frame, immediate stop) and must be released instead
					// of replayed on another channel.
					if len(buffered) == 0 {
						err := &StreamPrecommitFailure{Reason: "empty_stream", Frame: truncateStreamFrame(data)}
						setPrecommitErr(err)
						info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, err)
						return
					}
					if !commitBufferedStream() {
						return
					}
				case streamFrameNeutral:
					buffered = append(buffered, data)
					totalBufferedBytes += len(data)
					if !isStreamRequestEcho(protocol, data) {
						bufferedBytes += len(data)
					}
					// Keepalive heartbeats arrive on a wall-clock cadence, not per
					// upstream event, so they must not consume the event budget:
					// a 10s ping would otherwise open the gate after ~11 minutes
					// without content. The byte caps above still bound them.
					if !isStreamKeepAlive(data) {
						bufferedEvents++
					}
					capReached := bufferedEvents > streamGateEventCap || bufferedBytes > streamGateByteCap || totalBufferedBytes > 2*streamGateByteCap
					// Buffered events are handed to dataChan by
					// commitBufferedStream, bypassing the accounting below, so
					// record first-byte latency here. TTFT must keep meaning
					// "first upstream event" for gated and non-gated channels
					// alike, otherwise perf_metrics mixes two definitions.
					info.SetFirstResponseTime()
					info.ReceivedResponseCount++
					// The caps bound memory, not upstream health: a frame the
					// classifier does not recognize is no failure signal, so a
					// full prefix, this frame included, is released in order.
					if capReached {
						logger.LogWarn(c, fmt.Sprintf("stream gate opened at prefix cap without content: protocol=%s events=%d bytes=%d", protocol, bufferedEvents, totalBufferedBytes))
						if !commitBufferedStream() {
							return
						}
					}
					continue
				case streamFrameCompleted, streamFrameContent:
					if !commitBufferedStream() {
						return
					}
				}
			}

			if data != "[DONE]" {
				info.SetFirstResponseTime()
				info.ReceivedResponseCount++

				select {
				case dataChan <- data:
				case <-ctx.Done():
					return
				case <-stopChan:
					return
				}
			} else {
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonDone, nil)
				logger.LogDebug(c, "received [DONE], stopping scanner")
				return
			}
		}

		// Closing the upstream body is part of stopping the scanner. Its EOF or
		// read error must not replace the actual stop reason or add a false error.
		if ctx.Err() != nil {
			return
		}
		if err := scanner.Err(); err != nil {
			if err != io.EOF {
				logger.LogError(c, "scanner error: "+err.Error())
				info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonScannerErr, err)
			}
		}
		if gateEnabled && !info.StreamStatus.IsCommitted() {
			err := &StreamPrecommitFailure{Reason: "empty_stream"}
			setPrecommitErr(err)
			info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, err)
			return
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonEOF, nil)
	})

	// 主循环等待完成或超时
	select {
	case <-idleC:
		err := fmt.Errorf("streaming idle timeout")
		if gateEnabled && !info.StreamStatus.IsCommitted() {
			setPrecommitErr(&StreamPrecommitFailure{Reason: "idle_timeout"})
		}
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonTimeout, err)
	case <-stopChan:
		// EndReason already set by the goroutine that triggered stopChan
	case <-c.Request.Context().Done():
		// 客户端断开：立即 cleanup 关闭上游 resp.Body，解除 scanner 阻塞并让上游停止生成，
		// 避免为已放弃的请求继续消费上游 token。
		info.StreamStatus.SetEndReason(relaycommon.StreamEndReasonClientGone, c.Request.Context().Err())
	}

	cleanup()
	// All stream goroutines have joined. Done from a successfully delivered
	// protocol completion can now correct a cancellation that won while its
	// callback was still running. Bare EOF and failed writes never qualify.
	if sr.done && info.StreamStatus.ResponseOutcome() == string(relaycommon.ResponseOutcomeCompleted) &&
		info.StreamStatus.EndReason == relaycommon.StreamEndReasonClientGone &&
		errors.Is(info.StreamStatus.EndError, context.Canceled) && !info.StreamStatus.HasErrors() {
		info.StreamStatus.EndReason = relaycommon.StreamEndReasonDone
		info.StreamStatus.EndError = nil
	}
	if info.StreamStatus.IsNormalEnd() && !info.StreamStatus.HasErrors() {
		logger.LogInfo(c, fmt.Sprintf("stream ended: %s", info.StreamStatus.Summary()))
	} else {
		logger.LogError(c, fmt.Sprintf("stream ended: %s, received=%d", info.StreamStatus.Summary(), info.ReceivedResponseCount))
	}
	precommitMu.Lock()
	err := precommitErr
	precommitMu.Unlock()
	if gateEnabled && !info.StreamStatus.IsCommitted() && err == nil && info.StreamStatus.EndReason != relaycommon.StreamEndReasonClientGone {
		err = &StreamPrecommitFailure{Reason: string(info.StreamStatus.EndReason)}
	}
	if err != nil && !info.StreamStatus.IsCommitted() {
		return types.NewOpenAIError(err, types.ErrorCodeBadResponseBody, http.StatusBadGateway)
	}
	return nil
}
