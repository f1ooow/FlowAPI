package controller

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func relayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits:
		err = relay.ImageHelper(c, info)
	case relayconstant.RelayModeAudioSpeech:
		fallthrough
	case relayconstant.RelayModeAudioTranslation:
		fallthrough
	case relayconstant.RelayModeAudioTranscription:
		err = relay.AudioHelper(c, info)
	case relayconstant.RelayModeRerank:
		err = relay.RerankHelper(c, info)
	case relayconstant.RelayModeEmbeddings:
		err = relay.EmbeddingHelper(c, info)
	case relayconstant.RelayModeResponses, relayconstant.RelayModeResponsesCompact:
		err = relay.ResponsesHelper(c, info)
	case relayconstant.RelayModeAlphaSearch:
		err = relay.AlphaSearchHelper(c, info)
	default:
		err = relay.TextHelper(c, info)
	}
	return err
}

func geminiRelayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	if strings.Contains(c.Request.URL.Path, "embed") {
		err = relay.GeminiEmbeddingHandler(c, info)
	} else {
		err = relay.GeminiHelper(c, info)
	}
	return err
}

func Relay(c *gin.Context, relayFormat types.RelayFormat) {

	requestId := c.GetString(common.RequestIdKey)
	//group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	//originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)

	var (
		newAPIError *types.NewAPIError
		ws          *websocket.Conn
	)

	if relayFormat == types.RelayFormatOpenAIRealtime {
		var err error
		ws, err = upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			helper.WssError(c, ws, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry()).ToOpenAIError())
			return
		}
		defer ws.Close()
	}

	defer func() {
		if newAPIError != nil {
			// Save one terminal error log after a resilient route has exhausted
			// its decision chain; processChannelError skips the per-attempt logs
			// while the chain is still running.
			if c.GetBool("resilient_route_started") && constant.ErrorLogEnabled && types.IsRecordErrorLog(newAPIError) {
				recordErrorLog(c, newAPIError)
			}
			logger.LogError(c, fmt.Sprintf("relay error: %s", common.LocalLogPreview(newAPIError.Error())))
			newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.Error(), requestId))
			if relayFormat != types.RelayFormatOpenAIRealtime && c.Writer.Written() {
				if strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream") {
					writeRelayStreamError(c, relayFormat, newAPIError)
				}
				return
			}
			if relayFormat != types.RelayFormatOpenAIRealtime {
				c.Header("Content-Type", "application/json; charset=utf-8")
			}
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				helper.WssError(c, ws, newAPIError.ToOpenAIError())
			case types.RelayFormatClaude:
				c.JSON(newAPIError.StatusCode, gin.H{
					"type":  "error",
					"error": newAPIError.ToClaudeError(),
				})
			default:
				c.JSON(newAPIError.StatusCode, gin.H{
					"error": newAPIError.ToOpenAIError(),
				})
			}
		}
	}()

	request, err := helper.GetAndValidateRequest(c, relayFormat)
	if err != nil {
		// Map "request body too large" to 413 so clients can handle it correctly
		if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		} else {
			newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest)
		}
		return
	}

	relayInfo, err := relaycommon.GenRelayInfo(c, relayFormat, request, ws)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
		return
	}

	generalSettings := operation_setting.GetGeneralSetting()
	if relayFormat == types.RelayFormatClaude && relayInfo.IsStream && generalSettings.PingIntervalEnabled && !relayInfo.DisablePing {
		stopKeepAlive := helper.StartStreamKeepAlive(c, time.Duration(generalSettings.PingIntervalSeconds)*time.Second)
		defer stopKeepAlive()
	}

	needSensitiveCheck := setting.ShouldCheckPromptSensitive()
	needCountToken := constant.CountToken
	// Avoid building huge CombineText (strings.Join) when token counting and sensitive check are both disabled.
	var meta *types.TokenCountMeta
	if needSensitiveCheck || needCountToken {
		meta = request.GetTokenCountMeta()
	} else {
		meta = fastTokenCountMetaForPricing(request)
	}

	if needSensitiveCheck && meta != nil {
		contains, words := service.CheckSensitiveText(meta.CombineText)
		if contains {
			logger.LogWarn(c, fmt.Sprintf("user sensitive words detected: %s", strings.Join(words, ", ")))
			newAPIError = types.NewError(err, types.ErrorCodeSensitiveWordsDetected)
			return
		}
	}

	tokens, err := service.EstimateRequestToken(c, meta, relayInfo)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeCountTokenFailed)
		return
	}

	relayInfo.SetEstimatePromptTokens(tokens)

	priceData, err := helper.ModelPriceHelper(c, relayInfo, tokens, meta)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
		return
	}

	// common.SetContextKey(c, constant.ContextKeyTokenCountMeta, meta)

	if priceData.FreeModel {
		logger.LogInfo(c, fmt.Sprintf("模型 %s 免费，跳过预扣费", relayInfo.OriginModelName))
	} else {
		newAPIError = service.PreConsumeBilling(c, priceData.QuotaToPreConsume, relayInfo)
		if newAPIError != nil {
			return
		}
	}

	defer func() {
		// Only return quota if downstream failed and quota was actually pre-consumed
		if newAPIError != nil {
			newAPIError = service.NormalizeViolationFeeError(newAPIError)
			if relayInfo.Billing != nil {
				relayInfo.Billing.Refund(c)
			}
			service.ChargeViolationFeeIfNeeded(c, relayInfo, newAPIError)
		}
	}()

	routeState := service.NewRouteState()
	requestStart := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if requestStart.IsZero() {
		requestStart = time.Now()
		common.SetContextKey(c, constant.ContextKeyRequestStartTime, requestStart)
	}
	c.Set("resilient_route_started", true)
	c.Set("route_state", routeState)
	retryParam := &service.RetryParam{
		Ctx:                c,
		TokenGroup:         relayInfo.TokenGroup,
		ModelName:          relayInfo.OriginModelName,
		RequestPath:        c.Request.URL.Path,
		ExcludedChannelIDs: routeState.ExcludedChannelIDs,
	}
	relayInfo.RetryIndex = 0
	relayInfo.LastError = nil

	transparentFailover := supportsTransparentFailover(relayInfo)
	c.Set("resilient_route", true)
	_, specificChannel := c.Get("specific_channel_id")
	if specificChannel || c.GetInt("minimax_resource_channel_id") != 0 {
		transparentFailover = false
	}
	var channel *model.Channel
	rawAttemptIndex := 0
	if currentChannelID := common.GetContextKeyInt(c, constant.ContextKeyChannelId); currentChannelID > 0 {
		channel, _ = model.CacheGetChannel(currentChannelID)
	}
	if channel != nil && channel.Status != common.ChannelStatusEnabled && !specificChannel {
		routeState.Exclude(channel.Id)
		channel = nil
	}
	for routeState.CanSelectMoreChannels() {
		if channel == nil {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				if newAPIError == nil {
					newAPIError = channelErr
				}
				break
			}
		}

		addUsedChannel(c, channel.Id)
		relayInfo.PriceData.GroupRatioInfo = helper.HandleGroupRatio(c, relayInfo)
		if billingErr := service.PrepareBillingForSelectedRoute(c, relayInfo); billingErr != nil {
			newAPIError = billingErr
			break
		}

		maxAttempts := channel.GetReliabilitySettings().MaxAttempts
		if !transparentFailover {
			maxAttempts = 1
		}
		stopTraversal := false
		terminalFailureAutoBanEligible := false
		for routeState.CanAttempt(channel.Id, maxAttempts) {
			attempt := routeState.BeginAttempt(channel.Id)
			terminalFailureAutoBanEligible = false
			c.Set("route_attempt_channel_id", channel.Id)
			c.Set("route_attempt_channel_name", channel.Name)
			c.Set("route_attempt_priority", channel.GetPriority())
			c.Set("route_attempt_weight", channel.GetWeight())
			c.Set("route_attempt_number", attempt)
			relayInfo.RetryIndex = rawAttemptIndex
			rawAttemptIndex++
			if attempt > 1 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					newAPIError = setupErr
					stopTraversal = true
					break
				}
			}

			bodyStorage, bodyErr := common.GetBodyStorage(c)
			if bodyErr != nil {
				if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
					newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
				} else {
					newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
				}
				stopTraversal = true
				break
			}
			c.Request.Body = io.NopCloser(bodyStorage)

			attemptStart := time.Now()
			routeState.StartAttemptTiming(channel.Id, attempt, requestStart, attemptStart)
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				newAPIError = relay.WssHelper(c, relayInfo)
			case types.RelayFormatClaude:
				newAPIError = relay.ClaudeHelper(c, relayInfo)
			case types.RelayFormatGemini:
				newAPIError = geminiRelayHandler(c, relayInfo)
			default:
				newAPIError = relayHandler(c, relayInfo)
			}
			routeState.FinishAttemptTiming(channel.Id, attempt, time.Now())
			// attempt 级打点：这一行同时覆盖本次尝试的成功与失败，紧贴上游调用，
			// 是文本 relay 里唯一的 attempt 汇合点。
			perfmetrics.RecordChannelAttempt(relayInfo, channel.Id, attemptStart, newAPIError == nil)

			if newAPIError == nil {
				routeState.RecordDetails(service.RouteAttempt{
					ChannelID:   channel.Id,
					ChannelName: channel.Name,
					Attempt:     attempt,
					Outcome:     service.RouteAttemptSucceeded,
					StatusCode:  http.StatusOK,
					Priority:    channel.GetPriority(),
					Weight:      channel.GetWeight(),
				})
				relayInfo.LastError = nil
				service.RecordAutoBanSuccess(channel.Id)
				logRouteHistory(c, routeState)
				return
			}

			newAPIError = service.NormalizeViolationFeeError(newAPIError)
			relayInfo.LastError = newAPIError
			processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError)

			// Only a gated stream reader buffers upstream events until the first
			// valid content event, so only it can report commitment explicitly:
			// headers alone must not prevent failover there. Every other stream
			// handler writes upstream frames straight to the client and never
			// calls MarkCommitted, so written bytes remain the only truth for
			// them — trusting IsCommitted() would replay a half-written SSE
			// response onto the same connection.
			responseCommitted := c.Writer.Written()
			if relayInfo.IsStream && relayInfo.StreamStatus.GateEnabled() {
				responseCommitted = relayInfo.StreamStatus.IsCommitted()
			}
			decision := service.ClassifyRelayRetry(c, newAPIError, responseCommitted)
			terminalFailureAutoBanEligible = decision.AutoBanEligible
			if !transparentFailover || !decision.Retryable {
				routeState.RecordDetails(service.RouteAttempt{
					ChannelID:   channel.Id,
					ChannelName: channel.Name,
					Attempt:     attempt,
					Outcome:     service.RouteAttemptStopped,
					Reason:      decision.Reason,
					StatusCode:  newAPIError.StatusCode,
					Priority:    channel.GetPriority(),
					Weight:      channel.GetWeight(),
				})
				stopTraversal = true
				break
			}
			// Only reached for a retryable decision: we are about to move off
			// this channel, so the affinity pin to it must go too, otherwise the
			// next request for the same key sticks to the channel that just
			// failed.
			service.ClearCurrentChannelAffinityCache(c)
			if attempt < maxAttempts {
				routeState.RecordDetails(service.RouteAttempt{
					ChannelID:   channel.Id,
					ChannelName: channel.Name,
					Attempt:     attempt,
					Outcome:     service.RouteAttemptRetrying,
					Reason:      decision.Reason,
					StatusCode:  newAPIError.StatusCode,
					Priority:    channel.GetPriority(),
					Weight:      channel.GetWeight(),
				})
			}
		}

		if terminalFailureAutoBanEligible {
			service.RecordAutoBanFailure(*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError.ErrorWithStatusCode())
		}
		if stopTraversal {
			break
		}
		routeState.Exclude(channel.Id)
		routeState.RecordDetails(service.RouteAttempt{
			ChannelID:   channel.Id,
			ChannelName: channel.Name,
			Attempt:     routeState.AttemptsByChannel[channel.Id],
			Outcome:     service.RouteAttemptExcluded,
			Reason:      "attempts_exhausted",
			StatusCode:  newAPIError.StatusCode,
			Priority:    channel.GetPriority(),
			Weight:      channel.GetWeight(),
		})
		channel = nil
	}
	logRouteHistory(c, routeState)

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}
	if newAPIError != nil {
		gopool.Go(func() {
			perfmetrics.RecordRelaySample(relayInfo, false, 0)
		})
	}
}

func writeRelayStreamError(c *gin.Context, format types.RelayFormat, apiError *types.NewAPIError) {
	// 心跳提交响应头后，最终错误继续通过同一个流返回。
	status, _ := common.GetContextKeyType[*relaycommon.StreamStatus](c, constant.ContextKeyResponseStreamStatus)
	if status == nil {
		status = relaycommon.NewStreamStatus()
		common.SetContextKey(c, constant.ContextKeyResponseStreamStatus, status)
	}
	status.MarkFailed(string(apiError.GetErrorCode()), string(apiError.GetErrorType()), apiError.StatusCode)
	helper.ExtendWriteDeadline(c)
	if format == types.RelayFormatClaude {
		_ = helper.ClaudeData(c, dto.ClaudeResponse{Type: "error", Error: apiError.ToClaudeError()})
		return
	}
	_ = helper.ObjectData(c, gin.H{"error": apiError.ToOpenAIError()})
	helper.Done(c)
}

// recordTaskRelaySample feeds Midjourney / Suno / video relays into perf_metrics.
//
// 口径：任务类 relay 是「提交-轮询」异步模型，这里**只记录提交阶段**的成败与耗时，
// 不追踪任务最终的执行结果。分组监控关心的是网关到上游这条链路通不通，任务本身
// 执行失败属于业务结果而非可用性，跟踪它会把上游的业务失败算成网关不可用。
//
// 与同步 relay 一致，提交阶段的失败按「重试耗尽后的终态」记一次，中途 attempt 不记。
func recordTaskRelaySample(info *relaycommon.RelayInfo, success bool) {
	if info == nil {
		return
	}
	gopool.Go(func() {
		perfmetrics.RecordRelaySample(info, success, 0)
	})
}

func supportsTransparentFailover(info *relaycommon.RelayInfo) bool {
	if info == nil || info.RelayFormat == types.RelayFormatOpenAIRealtime {
		return false
	}
	switch info.RelayMode {
	case relayconstant.RelayModeAudioSpeech,
		relayconstant.RelayModeAudioTranslation,
		relayconstant.RelayModeAudioTranscription:
		return false
	default:
		return true
	}
}

func logRouteHistory(c *gin.Context, state *service.RouteState) {
	if state == nil || len(state.History) == 0 {
		return
	}
	data, err := common.Marshal(state.History)
	if err != nil {
		logger.LogError(c, "marshal route history failed: "+err.Error())
		return
	}
	c.Set("route_history", state.History)
	logger.LogInfo(c, "route history: "+string(data))
}

var upgrader = websocket.Upgrader{
	Subprotocols: []string{"realtime"}, // WS 握手支持的协议，如果有使用 Sec-WebSocket-Protocol，则必须在此声明对应的 Protocol TODO add other protocol
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许跨域
	},
}

func addUsedChannel(c *gin.Context, channelId int) {
	useChannel := c.GetStringSlice("use_channel")
	useChannel = append(useChannel, fmt.Sprintf("%d", channelId))
	c.Set("use_channel", useChannel)
}

func fastTokenCountMetaForPricing(request dto.Request) *types.TokenCountMeta {
	if request == nil {
		return &types.TokenCountMeta{}
	}
	meta := &types.TokenCountMeta{
		TokenType: types.TokenTypeTokenizer,
	}
	switch r := request.(type) {
	case *dto.GeneralOpenAIRequest:
		maxCompletionTokens := lo.FromPtrOr(r.MaxCompletionTokens, uint(0))
		maxTokens := lo.FromPtrOr(r.MaxTokens, uint(0))
		if maxCompletionTokens > maxTokens {
			meta.MaxTokens = int(maxCompletionTokens)
		} else {
			meta.MaxTokens = int(maxTokens)
		}
	case *dto.OpenAIResponsesRequest:
		meta.MaxTokens = int(lo.FromPtrOr(r.MaxOutputTokens, uint(0)))
	case *dto.ClaudeRequest:
		meta.MaxTokens = int(lo.FromPtr(r.MaxTokens))
	case *dto.ImageRequest:
		// Pricing for image requests depends on ImagePriceRatio; safe to compute even when CountToken is disabled.
		return r.GetTokenCountMeta()
	default:
		// Best-effort: leave CombineText empty to avoid large allocations.
	}
	return meta
}

func getChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam) (*model.Channel, *types.NewAPIError) {
	if id := c.GetInt("minimax_resource_channel_id"); id != 0 {
		ch, err := model.GetChannelById(id, true)
		if err != nil {
			return nil, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
		}
		return ch, middleware.SetupContextForSelectedChannel(c, ch, info.OriginModelName)
	}
	if info.ChannelMeta == nil {
		autoBan := c.GetBool("auto_ban")
		autoBanInt := 1
		if !autoBan {
			autoBanInt = 0
		}
		return &model.Channel{
			Id:      c.GetInt("channel_id"),
			Type:    c.GetInt("channel_type"),
			Name:    c.GetString("channel_name"),
			AutoBan: &autoBanInt,
		}, nil
	}
	channel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam)
	if err != nil {
		return nil, types.NewError(fmt.Errorf("获取分组 %s 下模型 %s 的可用渠道失败（retry）: %s", selectGroup, info.OriginModelName, err.Error()), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channel == nil {
		return nil, types.NewError(fmt.Errorf("分组 %s 下模型 %s 的可用渠道不存在（retry）", selectGroup, info.OriginModelName), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}

	newAPIError := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName)
	if newAPIError != nil {
		return nil, newAPIError
	}
	return channel, nil
}

func processChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError) {
	logger.LogError(c, fmt.Sprintf("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, common.LocalLogPreview(err.Error())))
	// 不要使用context获取渠道信息，异步处理时可能会出现渠道信息不一致的情况
	// do not use context to get channel info, there may be inconsistent channel info when processing asynchronously
	if service.ShouldDisableChannel(err) && channelError.AutoBan && !c.GetBool("resilient_route") {
		gopool.Go(func() {
			service.RecordAutoBanFailure(channelError, err.ErrorWithStatusCode())
		})
	}

	if constant.ErrorLogEnabled && types.IsRecordErrorLog(err) && !c.GetBool("resilient_route_started") {
		recordErrorLog(c, err)
	}
}

func recordErrorLog(c *gin.Context, err *types.NewAPIError) {
	userId := c.GetInt("id")
	tokenName := c.GetString("token_name")
	modelName := c.GetString("original_model")
	tokenId := c.GetInt("token_id")
	userGroup := c.GetString("group")
	channelId := c.GetInt("channel_id")
	other := make(map[string]interface{})
	if c.Request != nil && c.Request.URL != nil {
		other["request_path"] = c.Request.URL.Path
	}
	other["error_type"] = err.GetErrorType()
	other["error_code"] = err.GetErrorCode()
	other["status_code"] = err.StatusCode
	other["channel_id"] = channelId
	other["channel_name"] = c.GetString("channel_name")
	other["channel_type"] = c.GetInt("channel_type")
	adminInfo := make(map[string]interface{})
	adminInfo["use_channel"] = c.GetStringSlice("use_channel")
	isMultiKey := common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey)
	if isMultiKey {
		adminInfo["is_multi_key"] = true
		adminInfo["multi_key_index"] = common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
	}
	service.AppendChannelAffinityAdminInfo(c, adminInfo)
	// Keep the routing chain admin-only: model.formatUserLogs drops admin_info
	// wholesale for non-admin log views.
	if history, exists := c.Get("route_history"); exists {
		adminInfo["route_history"] = history
	}
	other["admin_info"] = adminInfo
	startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
	if startTime.IsZero() {
		startTime = time.Now()
	}
	useTimeSeconds := int(time.Since(startTime).Seconds())
	model.RecordErrorLog(c, userId, channelId, modelName, tokenName, err.MaskSensitiveErrorWithStatusCode(), tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), userGroup, other)
}

func RelayMidjourney(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatMjProxy, nil, nil)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"description": fmt.Sprintf("failed to generate relay info: %s", err.Error()),
			"type":        "upstream_error",
			"code":        4,
		})
		return
	}

	var mjErr *taskdto.MidjourneyResponse
	// Only the submit-style modes actually relay to an upstream provider; notify and
	// task/seed fetches are served from local storage and must not be sampled.
	isUpstreamSubmit := false
	submitStart := time.Now()
	switch relayInfo.RelayMode {
	case relayconstant.RelayModeMidjourneyNotify:
		mjErr = relay.RelayMidjourneyNotify(c)
	case relayconstant.RelayModeMidjourneyTaskFetch, relayconstant.RelayModeMidjourneyTaskFetchByCondition:
		mjErr = relay.RelayMidjourneyTask(c, relayInfo.RelayMode)
	case relayconstant.RelayModeMidjourneyTaskImageSeed:
		mjErr = relay.RelayMidjourneyTaskImageSeed(c)
	case relayconstant.RelayModeSwapFace:
		isUpstreamSubmit = true
		mjErr = relay.RelaySwapFace(c, relayInfo)
	default:
		isUpstreamSubmit = true
		mjErr = relay.RelayMidjourneySubmit(c, relayInfo)
	}
	if isUpstreamSubmit {
		recordTaskRelaySample(relayInfo, mjErr == nil)
		// Midjourney has no retry loop, so one submit is one channel attempt.
		perfmetrics.RecordChannelAttempt(relayInfo, common.GetContextKeyInt(c, constant.ContextKeyChannelId), submitStart, mjErr == nil)
	}
	//err = relayMidjourneySubmit(c, relayMode)
	log.Println(mjErr)
	if mjErr != nil {
		statusCode := http.StatusBadRequest
		if mjErr.Code == 30 {
			mjErr.Result = "当前分组负载已饱和，请稍后再试，或升级账户以提升服务质量。"
			statusCode = http.StatusTooManyRequests
		}
		c.JSON(statusCode, gin.H{
			"description": fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result),
			"type":        "upstream_error",
			"code":        mjErr.Code,
		})
		channelId := c.GetInt("channel_id")
		logger.LogError(c, fmt.Sprintf("relay error (channel #%d, status code %d): %s", channelId, statusCode, fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)))
	}
}

func RelayNotImplemented(c *gin.Context) {
	err := types.OpenAIError{
		Message: "API not implemented",
		Type:    "new_api_error",
		Param:   "",
		Code:    "api_not_implemented",
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": err,
	})
}

func RelayNotFound(c *gin.Context) {
	err := types.OpenAIError{
		Message: fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path),
		Type:    "invalid_request_error",
		Param:   "",
		Code:    "",
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": err,
	})
}

func RelayTaskFetch(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if taskErr := relay.RelayTaskFetch(c, relayInfo.RelayMode); taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

func RelayTask(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}

	if publicID := c.GetString("task_submission_public_id"); publicID != "" {
		relayInfo.PublicTaskID = publicID
	}

	if taskErr := relay.ResolveOriginTask(c, relayInfo); taskErr != nil {
		respondTaskError(c, taskErr)
		return
	}

	var result *relay.TaskSubmitResult
	var taskErr *taskdto.TaskError
	var h3Acknowledged bool
	var h3AcceptanceErr error
	defer func() {
		_, h3Dispatched := c.Get("h3_dispatch")
		if taskErr != nil && relayInfo.Billing != nil && !h3Dispatched && !c.GetBool("task_submission_uncertain") {
			relayInfo.Billing.Refund(c)
		}
	}()

	// Publish the task ID only after the task is durably queryable.
	respBuffer := newTaskResponseBuffer(c.Writer)
	c.Writer = respBuffer
	defer func() {
		c.Writer = respBuffer.ResponseWriter
		respBuffer.flushToClient()
	}()

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: c.Request.URL.Path,
		Retry:       common.GetPointer(0),
	}

	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		var channel *model.Channel

		if lockedCh, ok := relayInfo.LockedChannel.(*model.Channel); ok && lockedCh != nil {
			channel = lockedCh
			if retryParam.GetRetry() > 0 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
			}
		} else {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				taskErr = service.TaskErrorWrapperLocal(channelErr.Err, "get_channel_failed", http.StatusInternalServerError)
				break
			}
		}

		addUsedChannel(c, channel.Id)
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusRequestEntityTooLarge)
			} else {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusBadRequest)
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		respBuffer.reset()
		c.Set("task_submission_definite_failure", false)
		attemptStart := time.Now()
		result, taskErr = relay.RelayTaskSubmit(c, relayInfo)
		if value, ok := c.Get("h3_dispatch"); ok && taskErr == nil {
			h3Acknowledged, h3AcceptanceErr = value.(*model.Task).AcceptH3Dispatch(result.UpstreamTaskID, result.TaskData)
		}
		// 与同步 relay 同口径：这里记的是一次渠道尝试，重试循环每转一圈都记一次。
		perfmetrics.RecordChannelAttempt(relayInfo, channel.Id, attemptStart, taskErr == nil)
		if taskErr == nil {
			break
		}

		if !taskErr.LocalError {
			processChannelError(c,
				*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey,
					common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()),
				types.NewOpenAIError(taskErr.Error, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode))
		}

		if relayInfo.H3Billing || !shouldRetryTaskRelay(c, channel.Id, taskErr, common.RetryTimes-retryParam.GetRetry()) {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}

	recordTaskRelaySample(relayInfo, taskErr == nil)

	// ── 成功：结算 + 日志 + 插入任务 ──
	if taskErr == nil {
		if value, ok := c.Get("h3_dispatch"); ok {
			service.LogTaskConsumption(c, relayInfo)
			task := value.(*model.Task)
			if h3AcceptanceErr != nil {
				common.SysError(fmt.Sprintf("H3 acceptance public=%s channel=%d upstream=%s acknowledged=%t: %v", task.TaskID, task.ChannelId, result.UpstreamTaskID, h3Acknowledged, h3AcceptanceErr))
				code := "acceptance_recovery_pending"
				if !h3Acknowledged {
					code = "provider_acknowledgement_unrecorded"
					if err := task.MarkH3DispatchUnknown(); err != nil {
						logger.LogError(c, fmt.Sprintf("H3 dispatch %s: %v", task.TaskID, err))
					}
				}
				respBuffer.reset()
				c.JSON(http.StatusAccepted, gin.H{"id": task.TaskID, "task_id": task.TaskID, "code": code})
			}
			return
		}
		if err := service.SettleBilling(c, relayInfo, result.Quota); err != nil {
			common.SysError("settle task billing error: " + err.Error())
		}
		service.LogTaskConsumption(c, relayInfo)

		task := model.InitTask(result.Platform, relayInfo)
		task.PrivateData.UpstreamTaskID = result.UpstreamTaskID
		task.PrivateData.BillingSource = relayInfo.BillingSource
		task.PrivateData.SubscriptionId = relayInfo.SubscriptionId
		task.PrivateData.TokenId = relayInfo.TokenId
		task.PrivateData.NodeName = common.NodeName
		task.PrivateData.BillingContext = model.NewTaskBillingContext(relayInfo)
		if reqValue, ok := c.Get("wan_request"); ok {
			req := reqValue.(*taskdto.WanRequest)
			task.PrivateData.BillingContext.BillingUnit = "output_seconds"
			task.PrivateData.BillingContext.PerCallBilling = false
			task.PrivateData.BillingContext.Resolution = req.Parameters.Resolution
			task.PrivateData.BillingContext.WanInputBilled = true
		}
		task.PrivateData.BillingContext.InputVideoDuration = c.GetFloat64(relaycommon.TaskInputVideoSecondsKey)
		task.Quota = result.Quota
		task.Data = result.TaskData
		task.Action = relayInfo.Action
		if value, ok := c.Get("media_sync_result"); ok {
			if completed, ok := value.(*relaycommon.TaskInfo); ok && completed.Status == model.TaskStatusSuccess {
				task.Status = model.TaskStatusSuccess
				task.Progress = "100%"
				task.FinishTime = time.Now().Unix()
				task.PrivateData.ResultURL = completed.Url
			}
		}
		var insertErr error
		if submissionID := c.GetInt("task_submission_id"); submissionID != 0 {
			insertErr = model.InsertTaskForSubmission(task, submissionID)
		} else {
			insertErr = task.Insert()
		}
		if insertErr != nil {
			common.SysError("insert task error: " + insertErr.Error())
			respBuffer.reset()
			c.JSON(http.StatusInternalServerError, gin.H{"code": "task_persistence_failed"})
		}

	}

	if taskErr != nil {
		respBuffer.reset()
		if value, ok := c.Get("h3_dispatch"); ok {
			task := value.(*model.Task)
			if !c.GetBool("h3_send_started") {
				if task.ID == 0 {
					if errors.Is(taskErr.Error, model.ErrH3AdmissionRolledBack) {
						c.JSON(taskErr.StatusCode, gin.H{"code": "h3_admission_rolled_back"})
					} else {
						c.JSON(taskErr.StatusCode, gin.H{"id": task.TaskID, "task_id": task.TaskID, "code": taskErr.Code, "message": "Admission could not be verified. Keep this ID for reconciliation after database recovery."})
					}
					return
				}
				if task.Status == model.TaskStatusAdmitted {
					service.LogTaskConsumption(c, relayInfo)
					service.FailH3Task(c, task, "h3_dispatch_unsent")
				}
				c.JSON(http.StatusAccepted, gin.H{"id": task.TaskID, "task_id": task.TaskID, "code": taskErr.Code})
				return
			}
			service.LogTaskConsumption(c, relayInfo)
			if !c.GetBool("task_submission_definite_failure") {
				if err := task.MarkH3DispatchUnknown(); err != nil {
					logger.LogError(c, fmt.Sprintf("H3 dispatch %s: %v", task.TaskID, err))
				}
				c.JSON(http.StatusAccepted, gin.H{"id": task.TaskID, "task_id": task.TaskID, "code": "provider_acceptance_unknown"})
				return
			}
			ackErr := task.AcknowledgeH3Rejection(taskErr.Code)
			code := taskErr.Code
			if !service.FailH3Task(c, task, taskErr.Code) {
				code = "rejection_recovery_pending"
				if ackErr != nil {
					code = "rejection_reconciliation_required"
					logger.LogError(c, fmt.Sprintf("H3 rejection requires reconciliation: task=%s channel=%d provider_code=%s acknowledgement=%v", task.TaskID, task.ChannelId, taskErr.Code, ackErr))
				}
			}
			c.JSON(http.StatusAccepted, gin.H{"id": task.TaskID, "task_id": task.TaskID, "code": code})
			return
		}
		if relayInfo.H3Billing {
			taskErr.Data = gin.H{"task_id": relayInfo.PublicTaskID}
		}
		respondTaskError(c, taskErr)
	}
}

// respondTaskError 统一输出 Task 错误响应（含 429 限流提示改写）
func respondTaskError(c *gin.Context, taskErr *taskdto.TaskError) {
	if taskErr.StatusCode == http.StatusTooManyRequests {
		taskErr.Message = "当前分组上游负载已饱和，请稍后再试"
	}
	c.JSON(taskErr.StatusCode, taskErr)
}

func shouldRetryTaskRelay(c *gin.Context, channelId int, taskErr *taskdto.TaskError, retryTimes int) bool {
	if _, dispatched := c.Get("h3_dispatch"); dispatched {
		return false
	}
	if c.GetInt("minimax_resource_channel_id") != 0 || c.Request.URL.Path == taskdto.WanCreatePath || (c.GetBool("task_paid_dispatched") && !c.GetBool("task_submission_definite_failure")) {
		return false
	}
	if taskErr == nil {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	if taskErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if taskErr.StatusCode == 307 {
		return true
	}
	if taskErr.StatusCode/100 == 5 {
		// 超时不重试
		if operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
			return false
		}
		return true
	}
	if taskErr.StatusCode == http.StatusBadRequest {
		return false
	}
	if taskErr.StatusCode == 408 {
		// azure处理超时不重试
		return false
	}
	if taskErr.LocalError {
		return false
	}
	if taskErr.StatusCode/100 == 2 {
		return false
	}
	return true
}
