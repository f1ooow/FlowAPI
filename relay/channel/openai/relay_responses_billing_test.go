package openai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOaiResponsesHandlerCountsOutputCallsNotDeclarations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	operation_setting.SetToolPriceForTest("priced_fn", 5.0)
	t.Cleanup(func() {
		operation_setting.DeleteToolPriceForTest("priced_fn")
	})

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallWebSearchCall},
			{Type: dto.BuildInCallFunctionCall, Name: "priced_fn"},
			{Type: dto.BuildInCallFunctionCall, Name: "unpriced_fn"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	usage, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, "priced_fn")
	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools["priced_fn"].CallCount)
	assert.NotContains(t, info.ResponsesUsageInfo.BuiltInTools, "unpriced_fn")
}

func TestOaiResponsesHandlerDeclaredToolsWithoutOutputCountZero(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Tools: []map[string]any{
			{"type": "web_search_preview"},
			{"type": "file_search"},
		},
		Output: []dto.ResponsesOutput{
			{Type: "message", Role: "assistant"},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolWebSearchPreview: {ToolName: dto.BuildInToolWebSearchPreview, CallCount: 0},
				dto.BuildInToolFileSearch:       {ToolName: dto.BuildInToolFileSearch, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolFileSearch].CallCount)
}

func TestOaiResponsesHandlerCountsCompletedImageGenerationOutputs(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"completed"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_2",
				Status: "completed",
				Result: "base64-b",
			},
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_empty",
				Status: "completed",
				Result: "",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{OriginModelName: "gpt-5.1"}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	assert.Equal(t, 2, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
	assert.False(t, c.GetBool("image_generation_call"))
}

func TestOaiResponsesHandlerIncompleteStatusCommitsZeroImageGeneration(t *testing.T) {
	gin.SetMode(gin.TestMode)

	body, err := common.Marshal(dto.OpenAIResponsesResponse{
		Status: []byte(`"incomplete"`),
		Output: []dto.ResponsesOutput{
			{
				Type:   dto.ResponsesOutputTypeImageGenerationCall,
				ID:     "img_1",
				Status: "completed",
				Result: "base64-a",
			},
		},
		Usage: &dto.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	})
	require.NoError(t, err)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{
			BuiltInTools: map[string]*relaycommon.BuildInToolInfo{
				dto.BuildInToolImageGeneration: {ToolName: dto.BuildInToolImageGeneration, CallCount: 0},
			},
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(bytes.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}

	_, apiErr := OaiResponsesHandler(c, info, resp)
	require.Nil(t, apiErr)
	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func runResponsesImageBillingStream(t *testing.T, events ...string) *relaycommon.RelayInfo {
	t.Helper()
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	var body strings.Builder
	for _, event := range events {
		body.WriteString("data: ")
		body.WriteString(event)
		body.WriteString("\n\n")
	}
	body.WriteString("data: [DONE]\n\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	c.Set(common.RequestIdKey, "responses-image-billing-test")
	info := &relaycommon.RelayInfo{
		OriginModelName: "gpt-5.1",
		DisablePing:     true,
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "gpt-5.1",
		},
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(body.String())),
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
	}

	_, apiErr := OaiResponsesStreamHandler(c, info, resp)
	require.Nil(t, apiErr)
	require.NotNil(t, info.ResponsesUsageInfo)
	require.Contains(t, info.ResponsesUsageInfo.BuiltInTools, dto.BuildInToolImageGeneration)
	return info
}

func TestOaiResponsesStreamHandlerDeduplicatesCompletedImageOutput(t *testing.T) {
	item := `{"type":"image_generation_call","id":"img_1","call_id":"call_1","status":"completed","result":"base64-a"}`
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":`+item+`}`,
		`{"type":"response.completed","response":{"status":"completed","output":[`+item+`],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`,
	)

	assert.Equal(t, 1, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerDiscardsImageOutputOnIncomplete(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"image_generation_call","id":"img_1","status":"completed","result":"base64-a"}}`,
		`{"type":"response.incomplete","response":{"status":"incomplete"}}`,
	)

	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerDoesNotCountPartialImageEvent(t *testing.T) {
	info := runResponsesImageBillingStream(
		t,
		`{"type":"response.image_generation_call.partial_image","output_index":0,"partial_image_b64":"partial-bytes"}`,
		`{"type":"response.completed","response":{"status":"completed","output":[]}}`,
	)

	assert.Equal(t, 0, info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolImageGeneration].CallCount)
}

func TestOaiResponsesStreamHandlerMissingUsageEstimation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = oldTimeout
	})

	const model = "gpt-4o"
	const summary = "Inspect the repository before editing."
	const arguments = `{"command":["bash","-lc","ls"]}`

	for _, tc := range []struct {
		name           string
		events         []string
		wantPrompt     int
		wantCompletion int
	}{
		{
			name: "tool call stream cut before terminal usage",
			events: []string{
				`{"type":"response.created","response":{"status":"in_progress"}}`,
				`{"type":"response.reasoning_summary_text.delta","delta":"` + summary + `"}`,
				`{"type":"response.function_call_arguments.delta","delta":"{\"command\":[\"bash\",\"-lc\",\"ls\"]}"}`,
				`{"type":"response.output_item.done","item":{"type":"function_call","name":"shell"}}`,
			},
			wantPrompt:     100,
			wantCompletion: service.CountTextToken(summary+arguments, model),
		},
		{
			name: "incomplete without usage bills the prompt",
			events: []string{
				`{"type":"response.created","response":{"status":"in_progress"}}`,
				`{"type":"response.incomplete","response":{"status":"incomplete"}}`,
			},
			wantPrompt: 100,
		},
		{
			name: "completed without usage estimates from terminal output",
			events: []string{
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"final answer"}]}]}}`,
			},
			wantPrompt:     100,
			wantCompletion: service.CountTextToken("final answer", model),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body strings.Builder
			for _, event := range tc.events {
				body.WriteString("data: ")
				body.WriteString(event)
				body.WriteString("\n\n")
			}

			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Set(common.RequestIdKey, "responses-missing-usage-test")

			info := &relaycommon.RelayInfo{
				OriginModelName: model,
				DisablePing:     true,
				ChannelMeta: &relaycommon.ChannelMeta{
					UpstreamModelName: model,
				},
			}
			info.SetEstimatePromptTokens(100)

			resp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body.String())),
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			}

			usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
			require.Nil(t, apiErr)
			require.NotNil(t, usage)
			assert.Equal(t, tc.wantPrompt, usage.PromptTokens)
			assert.Equal(t, tc.wantCompletion, usage.CompletionTokens)
			assert.Equal(t, tc.wantPrompt+tc.wantCompletion, usage.TotalTokens)
		})
	}
}

type failingFlushWriter struct {
	*httptest.ResponseRecorder
	failWrite int
	writes    int
	writeErr  error
	flushErr  error
	onFlush   func()
}

func (w *failingFlushWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.failWrite > 0 && w.writes == w.failWrite {
		return 0, w.writeErr
	}
	return w.ResponseRecorder.Write(p)
}

func (w *failingFlushWriter) Flush() {
	if w.onFlush != nil {
		w.onFlush()
	}
	w.ResponseRecorder.Flush()
}

func (w *failingFlushWriter) FlushError() error {
	return w.flushErr
}

type blockingStreamBody struct {
	data   *strings.Reader
	closed chan struct{}
	once   sync.Once
}

func (b *blockingStreamBody) Read(p []byte) (int, error) {
	if b.data.Len() > 0 {
		return b.data.Read(p)
	}
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *blockingStreamBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

func TestOaiResponsesStreamHandlerDeliveredCompletionLifecycle(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	completedPayload := `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":7,"output_tokens":5,"total_tokens":12}}}`

	t.Run("stops after delivered response.completed without waiting for upstream EOF", func(t *testing.T) {
		body := &blockingStreamBody{
			data:   strings.NewReader("data: " + completedPayload + "\n\n"),
			closed: make(chan struct{}),
		}
		t.Cleanup(func() { _ = body.Close() })

		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			StartTime:       time.Now(),
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		resp := &http.Response{StatusCode: http.StatusOK, Body: body, Header: http.Header{"Content-Type": {"text/event-stream"}}}
		usage, apiErr := OaiResponsesStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
		assert.Equal(t, string(relaycommon.ResponseOutcomeCompleted), info.StreamStatus.ResponseOutcome())
		assert.False(t, info.StreamStatus.HasErrors())
		assert.Equal(t, 7, usage.PromptTokens)
		assert.Equal(t, 5, usage.CompletionTokens)
	})

	t.Run("reconciles concurrent cancel during completed flush as done", func(t *testing.T) {
		body := &blockingStreamBody{
			data:   strings.NewReader("data: " + completedPayload + "\n\n"),
			closed: make(chan struct{}),
		}
		t.Cleanup(func() { _ = body.Close() })

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		writer := &failingFlushWriter{
			ResponseRecorder: httptest.NewRecorder(),
			onFlush:          cancel,
		}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			StartTime:       time.Now(),
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		resp := &http.Response{StatusCode: http.StatusOK, Body: body, Header: http.Header{"Content-Type": {"text/event-stream"}}}
		_, apiErr := OaiResponsesStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		assert.Equal(t, relaycommon.StreamEndReasonDone, info.StreamStatus.EndReason)
		assert.NoError(t, info.StreamStatus.EndError)
	})

	t.Run("propagates flush error and stops stream", func(t *testing.T) {
		body := &blockingStreamBody{
			data:   strings.NewReader("data: " + completedPayload + "\n\n"),
			closed: make(chan struct{}),
		}
		t.Cleanup(func() { _ = body.Close() })
		flushErr := errors.New("downstream flush failed")
		writer := &failingFlushWriter{
			ResponseRecorder: httptest.NewRecorder(),
			flushErr:         flushErr,
		}
		c, _ := gin.CreateTestContext(writer)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			StartTime:       time.Now(),
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Body:       body,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
		}
		_, apiErr := OaiResponsesStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		assert.Equal(t, relaycommon.StreamEndReasonHandlerStop, info.StreamStatus.EndReason)
		assert.ErrorIs(t, info.StreamStatus.EndError, flushErr)
	})
}

func TestOaiResponsesToChatStreamHandlerFailureAfterOutputBillsDelivered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	streamBody := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"hello world"}`,
		`data: {"type":"response.failed","response":{"status":"failed","error":{"type":"server_error","message":"upstream failed"}}}`,
		``,
	}, "\n\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set(common.RequestIdKey, "converted-fail-test")
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		OriginModelName: "gpt-4o",
		IsStream:        true,
		DisablePing:     true,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
	}
	info.SetEstimatePromptTokens(25)

	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(streamBody)),
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
	}

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, resp)
	require.Nil(t, apiErr, "upstream failure after delivered output must settle and not return retryable error")
	require.NotNil(t, usage)
	assert.Equal(t, 25, usage.PromptTokens)
	assert.Greater(t, usage.CompletionTokens, 0)
	assert.Contains(t, w.Body.String(), "upstream failed")
}

func TestOaiResponsesToChatStreamHandlerPartialFailedUsageSyncsBillingUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	streamBody := strings.Join([]string{
		`data: {"type":"response.output_text.delta","delta":"This partial output must be billed accurately even when failed usage reports zero output."}`,
		`data: {"type":"response.failed","response":{"status":"failed","usage":{"input_tokens":100,"output_tokens":0,"total_tokens":100},"error":{"type":"server_error","message":"partial failure"}}}`,
		``,
	}, "\n\n")

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	c.Set(common.RequestIdKey, "partial-failed-billing-test")
	info := &relaycommon.RelayInfo{
		RelayFormat:     types.RelayFormatOpenAI,
		OriginModelName: "gpt-4o",
		IsStream:        true,
		DisablePing:     true,
		ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
	}
	info.SetEstimatePromptTokens(25)

	usage, apiErr := OaiResponsesToChatStreamHandler(c, info, &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(streamBody)),
		Header:     http.Header{"Content-Type": {"text/event-stream"}},
	})
	require.Nil(t, apiErr)
	require.NotNil(t, usage)
	assert.Equal(t, 100, usage.PromptTokens)
	assert.Greater(t, usage.CompletionTokens, 0)
	require.NotNil(t, usage.BillingUsage)
	require.NotNil(t, usage.BillingUsage.OpenAIUsage)
	assert.True(t, usage.BillingUsage.Estimated)
	assert.Equal(t, usage.CompletionTokens, usage.BillingUsage.OpenAIUsage.OutputTokens)
	assert.Equal(t, usage.CompletionTokens, usage.BillingUsage.OpenAIUsage.CompletionTokens)
	assert.Equal(t, 100, usage.BillingUsage.OpenAIUsage.InputTokens)
}

type writeTimeoutRecorder struct {
	*httptest.ResponseRecorder
	writes    int
	failAfter int
}

func (r *writeTimeoutRecorder) Write(p []byte) (int, error) {
	r.writes++
	if r.writes > r.failAfter {
		return 0, os.ErrDeadlineExceeded
	}
	return r.ResponseRecorder.Write(p)
}

func (r *writeTimeoutRecorder) FlushError() error {
	if r.writes > r.failAfter {
		return os.ErrDeadlineExceeded
	}
	return nil
}

func TestConvertedStreamsWriteTimeoutSettlesDeliveredUsageWithout500(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	t.Run("R2C OpenAI write timeout without canceled ctx settles delivered usage", func(t *testing.T) {
		rec := &writeTimeoutRecorder{ResponseRecorder: httptest.NewRecorder(), failAfter: 1}
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(30)
		body := strings.Join([]string{
			`data: {"type":"response.output_text.delta","delta":"first chunk delivered to client"}`,
			`data: {"type":"response.output_text.delta","delta":"second chunk hits write timeout"}`,
			``,
		}, "\n\n")
		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 30, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.NotContains(t, rec.Body.String(), "[DONE]")
	})

	t.Run("R2C Claude write timeout via ClaudeData settles delivered usage", func(t *testing.T) {
		rec := &writeTimeoutRecorder{ResponseRecorder: httptest.NewRecorder(), failAfter: 2}
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatClaude,
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(30)
		body := strings.Join([]string{
			`data: {"type":"response.output_text.delta","delta":"first claude chunk"}`,
			`data: {"type":"response.output_text.delta","delta":"second claude chunk hits timeout"}`,
			``,
		}, "\n\n")
		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.NotContains(t, rec.Body.String(), "message_stop")
	})

	t.Run("C2R write timeout without canceled ctx settles delivered usage", func(t *testing.T) {
		rec := &writeTimeoutRecorder{ResponseRecorder: httptest.NewRecorder(), failAfter: 2}
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIResponses,
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(30)
		body := strings.Join([]string{
			`data: {"id":"chatcmpl_1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"first chunk delivered"}}]}`,
			`data: {"id":"chatcmpl_1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"second chunk hits timeout"}}]}`,
			``,
		}, "\n\n")
		usage, apiErr := OaiChatToResponsesStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 30, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.NotContains(t, rec.Body.String(), "response.completed")
	})
}

func TestConvertedStreamsMidStreamErrorsAndTopLevelError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	t.Run("R2C intercepts top-level type=error instead of emitting stop", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAI,
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(15)
		body := strings.Join([]string{
			`data: {"type":"response.output_text.delta","delta":"partial text"}`,
			`data: {"type":"error","code":"server_error","message":"top-level stream boom"}`,
			``,
		}, "\n\n")
		usage, apiErr := OaiResponsesToChatStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Contains(t, w.Body.String(), "top-level stream boom")
		assert.NotContains(t, w.Body.String(), `"finish_reason":"stop"`)
	})

	t.Run("C2R mid-stream error after output bills delivered output and emits Responses error", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatOpenAIResponses,
			OriginModelName: "gpt-4o",
			IsStream:        true,
			DisablePing:     true,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(20)
		body := strings.Join([]string{
			`data: {"id":"chatcmpl_1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"delivered output before failure"}}]}`,
			`data: {"error":{"type":"server_error","message":"upstream broke mid-stream"}}`,
			``,
		}, "\n\n")
		usage, apiErr := OaiChatToResponsesStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 20, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
		assert.Contains(t, w.Body.String(), "event: error\n")
		assert.Contains(t, w.Body.String(), "upstream broke mid-stream")
	})
}

func TestOaiResponsesStreamHandlerIncompleteUsageAndCustomToolDelta(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 5
	t.Cleanup(func() { constant.StreamingTimeout = oldTimeout })

	t.Run("preserves upstream Response.Usage on response.incomplete", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-5",
			DisablePing:     true,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-5"},
		}
		info.SetEstimatePromptTokens(100)
		body := strings.Join([]string{
			`data: {"type":"response.created","response":{"status":"in_progress"}}`,
			`data: {"type":"response.incomplete","response":{"status":"incomplete","usage":{"input_tokens":10000,"output_tokens":4096,"total_tokens":14096,"input_tokens_details":{"cached_tokens":9000,"cache_creation_input_tokens":200},"output_tokens_details":{"reasoning_tokens":1024}}}}`,
			``,
		}, "\n\n")
		usage, apiErr := OaiResponsesStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 10000, usage.PromptTokens)
		assert.Equal(t, 4096, usage.CompletionTokens)
		assert.Equal(t, 9000, usage.PromptTokensDetails.CachedTokens)
		assert.Equal(t, 200, usage.PromptTokensDetails.CacheCreationInputTokens)
		assert.Equal(t, 1024, usage.CompletionTokenDetails.ReasoningTokens)
	})

	t.Run("accumulates custom_tool_call_input.delta and mcp_call_arguments.delta", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		info := &relaycommon.RelayInfo{
			OriginModelName: "gpt-4o",
			DisablePing:     true,
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gpt-4o"},
		}
		info.SetEstimatePromptTokens(40)
		body := strings.Join([]string{
			`data: {"type":"response.created","response":{"status":"in_progress"}}`,
			`data: {"type":"response.custom_tool_call_input.delta","delta":"*** Begin Patch\n+hello world\n*** End Patch"}`,
			`data: {"type":"response.mcp_call_arguments.delta","delta":"{\"query\":\"flowapi\"}"}`,
			``,
		}, "\n\n")
		usage, apiErr := OaiResponsesStreamHandler(c, info, &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))})
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 40, usage.PromptTokens)
		assert.Greater(t, usage.CompletionTokens, 0)
	})
}
