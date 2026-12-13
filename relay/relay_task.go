package relay

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relay/channel"
	taskfastaitoken "github.com/QuantumNous/new-api/relay/channel/task/fastaitoken"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

type TaskSubmitResult struct {
	UpstreamTaskID string
	TaskData       []byte
	Platform       constant.TaskPlatform
	Quota          int
	//PerCallPrice   types.PriceData
}

// ResolveOriginTask 处理基于已有任务的提交（remix / continuation）：
// 查找原始任务、从中提取模型名称、将渠道锁定到原始任务的渠道
// （通过 info.LockedChannel，重试时复用同一渠道并轮换 key），
// 以及提取 OtherRatios（时长、分辨率）。
// 该函数在控制器的重试循环之前调用一次，其结果通过 info 字段和上下文持久化。
func ResolveOriginTask(c *gin.Context, info *relaycommon.RelayInfo) *dto.TaskError {
	// 检测 remix action
	path := c.Request.URL.Path
	if strings.Contains(path, "/v1/videos/") && strings.HasSuffix(path, "/remix") {
		info.Action = constant.TaskActionRemix
	}

	// 提取 remix 任务的 video_id
	if info.Action == constant.TaskActionRemix {
		videoID := c.Param("video_id")
		if strings.TrimSpace(videoID) == "" {
			return service.TaskErrorWrapperLocal(fmt.Errorf("video_id is required"), "invalid_request", http.StatusBadRequest)
		}
		info.OriginTaskID = videoID
	}

	if info.OriginTaskID == "" {
		return nil
	}

	// 查找原始任务
	originTask, exist, err := model.GetByTaskId(info.UserId, info.OriginTaskID)
	if err != nil {
		return service.TaskErrorWrapper(err, "get_origin_task_failed", http.StatusInternalServerError)
	}
	if !exist {
		return service.TaskErrorWrapperLocal(errors.New("task_origin_not_exist"), "task_not_exist", http.StatusBadRequest)
	}

	// 从原始任务推导模型名称
	if info.OriginModelName == "" {
		if originTask.Properties.OriginModelName != "" {
			info.OriginModelName = originTask.Properties.OriginModelName
		} else if originTask.Properties.UpstreamModelName != "" {
			info.OriginModelName = originTask.Properties.UpstreamModelName
		} else {
			var taskData map[string]interface{}
			_ = common.Unmarshal(originTask.Data, &taskData)
			if m, ok := taskData["model"].(string); ok && m != "" {
				info.OriginModelName = m
			}
		}
	}

	// 锁定到原始任务的渠道（重试时复用同一渠道，轮换 key）
	ch, err := model.GetChannelById(originTask.ChannelId, true)
	if err != nil {
		return service.TaskErrorWrapperLocal(err, "channel_not_found", http.StatusBadRequest)
	}
	if ch.Status != common.ChannelStatusEnabled {
		return service.TaskErrorWrapperLocal(errors.New("the channel of the origin task is disabled"), "task_channel_disable", http.StatusBadRequest)
	}
	info.LockedChannel = ch

	if originTask.ChannelId != info.ChannelId {
		key, _, newAPIError := ch.GetNextEnabledKey()
		if newAPIError != nil {
			return service.TaskErrorWrapper(newAPIError, "channel_no_available_key", newAPIError.StatusCode)
		}
		common.SetContextKey(c, constant.ContextKeyChannelKey, key)
		common.SetContextKey(c, constant.ContextKeyChannelType, ch.Type)
		common.SetContextKey(c, constant.ContextKeyChannelBaseUrl, ch.GetBaseURL())
		common.SetContextKey(c, constant.ContextKeyChannelId, originTask.ChannelId)
		common.SetContextKey(c, constant.ContextKeyChannelGeneration, ch.Generation)
		common.SetContextKey(c, constant.ContextKeyChannelCostRatio, ch.GetCostRatio())

		info.ChannelBaseUrl = ch.GetBaseURL()
		info.ChannelId = originTask.ChannelId
		info.ChannelType = ch.Type
		info.ApiKey = key
	}

	// 提取 remix 参数（时长、分辨率 → OtherRatios）
	if info.Action == constant.TaskActionRemix {
		if originTask.PrivateData.BillingContext != nil {
			// 新的 remix 逻辑：直接从原始任务的 BillingContext 中提取 OtherRatios（如果存在）
			for s, f := range originTask.PrivateData.BillingContext.OtherRatios {
				info.PriceData.AddOtherRatio(s, f)
			}
		} else {
			// 旧的 remix 逻辑：直接从 task data 解析 seconds 和 size（如果存在）
			var taskData map[string]interface{}
			_ = common.Unmarshal(originTask.Data, &taskData)
			secondsStr, _ := taskData["seconds"].(string)
			seconds, _ := strconv.Atoi(secondsStr)
			if seconds <= 0 {
				seconds = 4
			}
			// 历史任务数据可能包含未经校验的时长，作为计费乘数前必须钳制
			if seconds > relaycommon.MaxTaskDurationSeconds {
				seconds = relaycommon.MaxTaskDurationSeconds
			}
			sizeStr, _ := taskData["size"].(string)
			info.PriceData.AddOtherRatio("seconds", float64(seconds))
			info.PriceData.AddOtherRatio("size", 1)
			if sizeStr == "1792x1024" || sizeStr == "1024x1792" {
				info.PriceData.AddOtherRatio("size", 1.666667)
			}
		}
	}

	return nil
}

// RelayTaskSubmit 完成 task 提交的全部流程（每次尝试调用一次）：
// 刷新渠道元数据 → 确定 platform/adaptor → 验证请求 →
// 估算计费(EstimateBilling) → 计算价格 → 预扣费（仅首次）→
// 构建/发送/解析上游请求 → 提交后计费调整(AdjustBillingOnSubmit)。
// 控制器负责 defer Refund 和成功后 Settle。
func RelayTaskSubmit(c *gin.Context, info *relaycommon.RelayInfo) (*TaskSubmitResult, *dto.TaskError) {
	info.InitChannelMeta(c)
	if _, validatedKling4 := c.Get("kling4_request"); validatedKling4 && info.ChannelOtherSettings.VideoProtocol != dto.Kling4ProtocolRolldek {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("Kling 4 retry requires the same billing profile"), "unsupported_channel_protocol", http.StatusBadRequest)
	}
	if info.ChannelOtherSettings.VideoProtocol == dto.Kling4ProtocolRolldek && info.ChannelType != constant.ChannelTypeOpenAI && info.ChannelType != constant.ChannelTypeSora {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("Kling 4 profile requires an OpenAI or Sora channel"), "unsupported_channel_protocol", http.StatusBadRequest)
	}

	// 1. 确定 platform → 创建适配器 → 验证请求
	platform := constant.TaskPlatform(c.GetString("platform"))
	if platform == "" {
		platform = GetTaskPlatform(c)
	}
	if info.ChannelOtherSettings.VideoProtocol == dto.Kling4ProtocolRolldek && platform != constant.TaskPlatform(strconv.Itoa(info.ChannelType)) {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("Kling 4 profile requires the channel's video task adaptor"), "unsupported_channel_protocol", http.StatusBadRequest)
	}
	adaptor := GetTaskAdaptor(platform)
	if adaptor == nil {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("invalid api platform: %s", platform), "invalid_api_platform", http.StatusBadRequest)
	}
	adaptor.Init(info)
	if taskErr := adaptor.ValidateRequestAndSetAction(c, info); taskErr != nil {
		return nil, taskErr
	}

	// 2. 确定模型名称
	modelName := info.OriginModelName
	if modelName == "" {
		modelName = service.CoverTaskActionToModelName(platform, info.Action)
	}

	// 2.5 应用渠道的模型映射（与同步任务对齐）
	info.OriginModelName = modelName
	info.UpstreamModelName = modelName
	if err := helper.ModelMappedHelper(c, info, nil); err != nil {
		return nil, service.TaskErrorWrapperLocal(err, "model_mapping_failed", http.StatusBadRequest)
	}
	if info.ChannelOtherSettings.VideoProtocol == dto.Kling4ProtocolRolldek && info.UpstreamModelName != "kling-4.0" {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("Kling 4 profile requires upstream model kling-4.0"), "model_mapping_failed", http.StatusBadRequest)
	}
	if info.ChannelType == constant.ChannelTypeFastAIToken {
		if _, _, ok := taskfastaitoken.ResolveModel(info.UpstreamModelName); !ok {
			return nil, service.TaskErrorWrapperLocal(fmt.Errorf("unsupported FastAI video model: %s", info.UpstreamModelName), "invalid_request", http.StatusBadRequest)
		}
	}

	// 3. 预生成公开 task ID（仅首次）
	if info.PublicTaskID == "" {
		info.PublicTaskID = model.GenerateTaskID()
	}

	// 4. 价格计算：基础模型价格
	info.OriginModelName = modelName
	priceData, err := helper.ModelPriceHelperPerCall(c, info)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "model_price_error", http.StatusBadRequest)
	}
	if _, ok := c.Get("wan_request"); ok && !priceData.UsePrice {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("Wan requires an explicit per-second ModelPrice"), "model_price_error", http.StatusBadRequest)
	}
	if _, ok := c.Get("happywan_request"); ok && !priceData.UsePrice {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("HappyWan requires an explicit per-second ModelPrice"), "model_price_error", http.StatusBadRequest)
	}
	if _, ok := c.Get("kling4_request"); ok && (!priceData.UsePrice || common.StringsContains(constant.TaskPricePatches, modelName)) {
		return nil, service.TaskErrorWrapperLocal(fmt.Errorf("Kling 4 requires a per-second ModelPrice without TASK_PRICE_PATCH"), "model_price_error", http.StatusBadRequest)
	}
	info.PriceData = priceData

	// 5. 计费估算：让适配器根据用户请求提供 OtherRatios（时长、分辨率等）
	//    必须在 ModelPriceHelperPerCall 之后调用（它会重建 PriceData）。
	//    ResolveOriginTask 可能已在 remix 路径中预设了 OtherRatios，此处合并。
	info.H3Billing = false
	if estimatedRatios := adaptor.EstimateBilling(c, info); len(estimatedRatios) > 0 {
		for k, v := range estimatedRatios {
			info.PriceData.AddOtherRatio(k, v)
		}
	}

	info.BillingUnit = c.GetString("task_billing_unit")
	if info.ChannelType == constant.ChannelTypeFastAIToken {
		if info.BillingUnit == "seconds" && !info.PriceData.UsePrice {
			return nil, service.TaskErrorWrapperLocal(fmt.Errorf("FastAI time models require a per-second ModelPrice"), "model_price_error", http.StatusBadRequest)
		}
		if info.BillingUnit == "tokens" && info.PriceData.UsePrice {
			return nil, service.TaskErrorWrapperLocal(fmt.Errorf("FastAI token models require ModelRatio without ModelPrice"), "model_price_error", http.StatusBadRequest)
		}
	}

	// 6. 将 OtherRatios 应用到基础额度（饱和转换，防止溢出成负数）
	if !common.StringsContains(constant.TaskPricePatches, modelName) {
		quota, clamp := taskQuotaWithRatios(info.PriceData)
		info.PriceData.Quota = quota
		noteTaskQuotaClamp(info, clamp)
	}

	// 7. 预扣费（仅首次 — 重试时 info.Billing 已存在，跳过）
	if info.H3Billing && info.Billing != nil {
		return nil, service.TaskErrorWrapperLocal(errors.New("cannot reuse another reservation for H3"), "reservation_conflict", http.StatusConflict)
	}
	if !info.H3Billing && info.Billing == nil && !info.PriceData.FreeModel {
		info.ForcePreConsume = true
		if apiErr := service.PreConsumeBilling(c, info.PriceData.Quota, info); apiErr != nil {
			return nil, service.TaskErrorFromAPIError(apiErr)
		}
	} else if info.Billing != nil {
		if err := info.Billing.Reserve(info.PriceData.Quota); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "reserve_billing_failed", http.StatusForbidden)
		}
	}

	// 8. 构建请求体
	requestBody, err := adaptor.BuildRequestBody(c, info)
	if err != nil {
		return nil, service.TaskErrorWrapper(err, "build_request_failed", http.StatusInternalServerError)
	}

	// 9. 发送请求
	if submissionID := c.GetInt("task_submission_id"); submissionID != 0 {
		billingContext := model.NewTaskBillingContext(info)
		if reqValue, ok := c.Get("wan_request"); ok {
			req := reqValue.(*dto.WanRequest)
			billingContext.BillingUnit = "output_seconds"
			billingContext.PerCallBilling = false
			billingContext.Resolution = req.Parameters.Resolution
			billingContext.WanInputBilled = true
		} else if reqValue, ok := c.Get("happywan_request"); ok && reqValue != nil {
			req := reqValue.(*dto.HappyWanRequest)
			billingContext.BillingUnit = "output_seconds"
			billingContext.PerCallBilling = false
			billingContext.Resolution = req.Resolution
			billingContext.WanInputBilled = true
		}
		billingContext.InputVideoDuration = c.GetFloat64(relaycommon.TaskInputVideoSecondsKey)
		route := model.TaskSubmissionRoute{
			ChannelID: info.ChannelId, ChannelType: info.ChannelType,
			APIKey: info.ApiKey, BaseURL: info.ChannelBaseUrl,
			UpstreamModelName: func() string {
				if info.UpstreamModelName != "" {
					return info.UpstreamModelName
				}
				return modelName
			}(),
			ChannelOtherSettings: info.ChannelOtherSettings,
			BillingContext:       billingContext, ReservedQuota: info.PriceData.Quota,
			FundingSource: info.BillingSource, SubscriptionID: info.SubscriptionId, Group: info.UsingGroup,
		}
		if err := model.PrepareTaskSubmissionDispatch(submissionID, info.UserId, info.TokenId, route); err != nil {
			return nil, service.TaskErrorWrapperLocal(err, "submission_storage_failed", http.StatusInternalServerError)
		}
		c.Set("task_submission_dispatched", true)
		c.Set("task_submission_uncertain", true)
	}
	if info.H3Billing {
		task := model.InitTask(platform, info)
		task.Status, task.Action, task.Quota = model.TaskStatusAdmitted, info.Action, info.PriceData.Quota
		info.BillingSource = service.BillingSourceWallet
		if info.UserUnlimitedQuota {
			info.BillingSource = service.BillingSourceUnlimited
		}
		task.PrivateData.H3ReservationConfirmed = common.GetPointer(true)
		task.PrivateData.BillingSource, task.PrivateData.NodeName = info.BillingSource, common.NodeName
		if !info.IsPlayground {
			task.PrivateData.TokenId = info.TokenId
		}
		task.PrivateData.BillingContext = model.NewTaskBillingContext(info)
		task.PrivateData.BillingContext.InputVideoDuration = c.GetFloat64(relaycommon.TaskInputVideoSecondsKey)
		if err := task.ReserveH3Dispatch(info.TokenKey, info.TokenUnlimited); err != nil {
			switch {
			case errors.Is(err, model.ErrH3AdmissionUnconfirmed):
				c.Set("h3_dispatch", task)
				return nil, service.TaskErrorWrapperLocal(err, "h3_admission_unconfirmed", http.StatusServiceUnavailable)
			case errors.Is(err, model.ErrH3WalletQuota), errors.Is(err, model.ErrH3TokenQuota):
				return nil, service.TaskErrorWrapperLocal(err, "h3_reservation_failed", http.StatusForbidden)
			case errors.Is(err, model.ErrH3DispatchExists):
				return nil, service.TaskErrorWrapperLocal(err, "h3_dispatch_exists", http.StatusConflict)
			default:
				return nil, service.TaskErrorWrapperLocal(err, "h3_reservation_failed", http.StatusServiceUnavailable)
			}
		}
		info.FinalPreConsumedQuota = task.Quota
		c.Set("h3_dispatch", task)
	}
	c.Set("task_paid_dispatched", true)
	resp, err := adaptor.DoRequest(c, info, requestBody)
	if err != nil {
		if info.H3Billing && !c.GetBool("h3_send_started") {
			return nil, service.TaskErrorWrapperLocal(err, "h3_dispatch_unsent", http.StatusServiceUnavailable)
		}
		return nil, service.TaskErrorWrapper(err, "do_request_failed", http.StatusInternalServerError)
	}
	if resp != nil && (resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices) {
		defer resp.Body.Close()
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout {
			c.Set("task_submission_uncertain", false)
			c.Set("task_submission_definite_failure", true)
		}
		if errorAdaptor, ok := adaptor.(channel.TaskErrorResponseAdaptor); ok {
			if taskErr := errorAdaptor.DoErrorResponse(c, resp, info); taskErr != nil {
				return nil, taskErr
			}
		}
		responseBody, _ := io.ReadAll(resp.Body)
		return nil, service.TaskErrorWrapper(fmt.Errorf("%s", string(responseBody)), "fail_to_fetch_task", resp.StatusCode)
	}

	// 10. 返回 OtherRatios 给下游（header 必须在 DoResponse 写 body 之前设置）
	otherRatios := info.PriceData.OtherRatios()
	if otherRatios == nil {
		otherRatios = map[string]float64{}
	}
	ratiosJSON, _ := common.Marshal(otherRatios)
	c.Header("X-New-Api-Other-Ratios", string(ratiosJSON))

	// 11. 解析响应
	upstreamTaskID, taskData, taskErr := adaptor.DoResponse(c, resp, info)
	if taskErr != nil {
		return nil, taskErr
	}

	c.Set("task_submission_uncertain", false)

	// 11. 提交后计费调整：让适配器根据上游实际返回调整 OtherRatios
	finalQuota := info.PriceData.Quota
	if adjustedRatios := adaptor.AdjustBillingOnSubmit(info, taskData); len(adjustedRatios) > 0 {
		if adjustedQuota, ok := recalcQuotaFromRatios(info, adjustedRatios); ok {
			// 基于调整后的 ratios 重新计算 quota
			finalQuota = adjustedQuota
			info.PriceData.ReplaceOtherRatios(adjustedRatios)
			info.PriceData.Quota = finalQuota
		}
	}

	return &TaskSubmitResult{
		UpstreamTaskID: upstreamTaskID,
		TaskData:       taskData,
		Platform:       platform,
		Quota:          finalQuota,
	}, nil
}

// recalcQuotaFromRatios 根据 adjustedRatios 重新计算 quota。
// 公式: baseQuota × ∏(ratio) — 其中 baseQuota 是不含 OtherRatios 的基础额度。
func recalcQuotaFromRatios(info *relaycommon.RelayInfo, ratios map[string]float64) (int, bool) {
	// 从 PriceData 获取不含 OtherRatios 的基础价格
	baseQuota := info.PriceData.RemoveOtherRatiosFromFloat(float64(info.PriceData.Quota))
	priceData := info.PriceData
	if !priceData.ReplaceOtherRatios(ratios) {
		return 0, false
	}
	// 应用新的 ratios
	result := priceData.ApplyOtherRatiosToFloat(baseQuota)
	quota, clamp := common.QuotaFromFloatChecked(result)
	noteTaskQuotaClamp(info, clamp)
	return quota, true
}

// taskQuotaWithRatios is the task reservation: base price × route ratio ×
// OtherRatios, truncated. The product runs in decimal because float truncation
// loses one quota on exact prices (for example 0.15 × 0.41 × 4 or 0.15 × 5/3).
// Rounding to 6 places first absorbs the float residue of repeating ratios
// such as seconds/60, which would otherwise truncate to one below.
func taskQuotaWithRatios(priceData types.PriceData) (int, *common.QuotaClamp) {
	base, ratio := priceData.PreConsumeQuotaBeforeGroup, priceData.GroupRatioInfo.GroupRatio
	for _, factor := range []float64{base, ratio, priceData.ModelPrice} {
		if math.IsNaN(factor) || math.IsInf(factor, 0) {
			return common.QuotaFromFloatChecked(priceData.ApplyOtherRatiosToFloat(base * ratio))
		}
	}
	value := decimal.NewFromFloat(base)
	if priceData.UsePrice {
		value = decimal.NewFromFloat(priceData.ModelPrice).Mul(decimal.NewFromFloat(common.QuotaPerUnit))
	}
	value = priceData.ApplyOtherRatiosToDecimal(value)
	if priceData.TaskInputImageCount > 0 {
		price := priceData.TaskInputImagePrice
		if math.IsNaN(price) || math.IsInf(price, 0) || price < 0 {
			return common.QuotaFromFloatChecked(math.Inf(1))
		}
		value = value.Add(decimal.NewFromFloat(price).Mul(decimal.NewFromInt(int64(priceData.TaskInputImageCount))).Mul(decimal.NewFromFloat(common.QuotaPerUnit)))
	}
	value = value.Mul(decimal.NewFromFloat(ratio))
	return common.QuotaFromDecimalChecked(value.Round(6).Truncate(0))
}

// noteTaskQuotaClamp records the first quota saturation event onto the task's
// RelayInfo so LogTaskConsumption can surface it on the submit log's
// admin_info. First non-nil clamp wins.
func noteTaskQuotaClamp(info *relaycommon.RelayInfo, clamp *common.QuotaClamp) {
	if clamp == nil || info == nil {
		return
	}
	if info.QuotaClamp == nil {
		info.QuotaClamp = clamp
	}
}

var fetchRespBuilders = map[int]func(c *gin.Context) (respBody []byte, taskResp *dto.TaskError){
	relayconstant.RelayModeSunoFetchByID:  sunoFetchByIDRespBodyBuilder,
	relayconstant.RelayModeSunoFetch:      sunoFetchRespBodyBuilder,
	relayconstant.RelayModeVideoFetchByID: videoFetchByIDRespBodyBuilder,
}

func RelayTaskFetch(c *gin.Context, relayMode int) (taskResp *dto.TaskError) {
	respBuilder, ok := fetchRespBuilders[relayMode]
	if !ok {
		taskResp = service.TaskErrorWrapperLocal(errors.New("invalid_relay_mode"), "invalid_relay_mode", http.StatusBadRequest)
	}

	respBody, taskErr := respBuilder(c)
	if taskErr != nil {
		return taskErr
	}
	if len(respBody) == 0 {
		respBody = []byte("{\"code\":\"success\",\"data\":null}")
	}

	c.Writer.Header().Set("Content-Type", "application/json")
	_, err := io.Copy(c.Writer, bytes.NewBuffer(respBody))
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "copy_response_body_failed", http.StatusInternalServerError)
		return
	}
	return
}

func sunoFetchRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	userId := c.GetInt("id")
	var condition = struct {
		IDs    []any  `json:"ids"`
		Action string `json:"action"`
	}{}
	err := c.BindJSON(&condition)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "invalid_request", http.StatusBadRequest)
		return
	}
	var tasks []any
	if len(condition.IDs) > 0 {
		taskModels, err := model.GetByTaskIds(userId, condition.IDs)
		if err != nil {
			taskResp = service.TaskErrorWrapper(err, "get_tasks_failed", http.StatusInternalServerError)
			return
		}
		for _, task := range taskModels {
			tasks = append(tasks, TaskModel2Dto(task))
		}
	} else {
		tasks = make([]any, 0)
	}
	respBody, err = common.Marshal(dto.TaskResponse[[]any]{
		Code: "success",
		Data: tasks,
	})
	return
}

func sunoFetchByIDRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	taskId := c.Param("id")
	userId := c.GetInt("id")

	originTask, exist, err := model.GetByTaskId(userId, taskId)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
		return
	}
	if !exist {
		taskResp = service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
		return
	}

	respBody, err = common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: TaskModel2Dto(originTask),
	})
	return
}

func videoFetchByIDRespBodyBuilder(c *gin.Context) (respBody []byte, taskResp *dto.TaskError) {
	taskId := c.Param("task_id")
	if taskId == "" {
		taskId = c.GetString("task_id")
	}
	userId := c.GetInt("id")

	originTask, exist, err := model.GetByTaskId(userId, taskId)
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "get_task_failed", http.StatusInternalServerError)
		return
	}
	if !exist {
		taskResp = service.TaskErrorWrapperLocal(errors.New("task_not_exist"), "task_not_exist", http.StatusBadRequest)
		return
	}
	defer func() {
		if taskResp == nil && len(respBody) > 0 {
			respBody = videoTaskTimingResponse(c.Request.Context(), originTask, respBody)
		}
	}()

	if strings.HasPrefix(c.Request.URL.Path, "/api/v1/tasks/") {
		if !dto.IsWanModel(originTask.Properties.OriginModelName) && !dto.IsHappyWanModel(originTask.Properties.OriginModelName) {
			return nil, service.TaskErrorWrapperLocal(fmt.Errorf("not a Wan task"), "task_not_exist", 400)
		}
		out := dto.WanOutput{TaskID: originTask.TaskID, TaskStatus: "PENDING"}
		switch originTask.Status {
		case model.TaskStatusInProgress:
			out.TaskStatus = "RUNNING"
		case model.TaskStatusSuccess:
			out.TaskStatus = "SUCCEEDED"
			out.VideoURL = originTask.GetResultURL()
		case model.TaskStatusFailure:
			out.TaskStatus = "FAILED"
			out.Code = "TaskFailed"
			out.Message = originTask.FailReason
		case model.TaskStatusUnknown:
			out.TaskStatus = "UNKNOWN"
		}
		response := dto.WanResponse{Output: out}
		if bc := originTask.PrivateData.BillingContext; bc != nil && originTask.Status == model.TaskStatusSuccess {
			response.Usage = &dto.WanUsage{VideoCount: 1, InputVideoDuration: bc.InputVideoDuration, Duration: bc.OutputVideoDuration, OutputVideoDuration: bc.OutputVideoDuration}
		}
		data, e := common.Marshal(response)
		if e != nil {
			return nil, service.TaskErrorWrapper(e, "marshal_response_failed", 500)
		}
		return data, nil
	}
	isOpenAIVideoAPI := strings.HasPrefix(c.Request.RequestURI, "/v1/videos/")

	// Gemini/Vertex 支持实时查询：用户 fetch 时直接从上游拉取最新状态
	if realtimeResp := tryRealtimeFetch(originTask, isOpenAIVideoAPI); len(realtimeResp) > 0 {
		respBody = realtimeResp
		return
	}

	// OpenAI Video API 格式: 走各 adaptor 的 ConvertToOpenAIVideo
	if isOpenAIVideoAPI {
		adaptor := GetTaskAdaptor(originTask.Platform)
		if adaptor == nil {
			taskResp = service.TaskErrorWrapperLocal(fmt.Errorf("invalid channel id: %d", originTask.ChannelId), "invalid_channel_id", http.StatusBadRequest)
			return
		}
		if converter, ok := adaptor.(channel.OpenAIVideoConverter); ok {
			openAIVideoData, err := converter.ConvertToOpenAIVideo(originTask)
			if err != nil {
				taskResp = service.TaskErrorWrapper(err, "convert_to_openai_video_failed", http.StatusInternalServerError)
				return
			}
			respBody = openAIVideoData
			return
		}
		taskResp = service.TaskErrorWrapperLocal(fmt.Errorf("not_implemented:%s", originTask.Platform), "not_implemented", http.StatusNotImplemented)
		return
	}

	// 通用 TaskDto 格式
	data := TaskModel2Dto(originTask)
	if originTask.Status == model.TaskStatusPollReview {
		data.Status = model.TaskStatusFailure
	}
	data.SettledQuota = originTask.SettledQuota
	confirmed := originTask.PrivateData.H3ReservationConfirmed
	terminal := originTask.Status == model.TaskStatusSuccess || originTask.Status == model.TaskStatusFailure
	data.SettlementPending = confirmed != nil && *confirmed && terminal && originTask.PendingQuota != nil && data.SettledQuota == nil
	respBody, err = common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: data,
	})
	if err != nil {
		taskResp = service.TaskErrorWrapper(err, "marshal_response_failed", http.StatusInternalServerError)
	}
	return
}

// tryRealtimeFetch 尝试从上游实时拉取 Gemini/Vertex 任务状态。
// 仅当渠道类型为 Gemini 或 Vertex 时触发；其他渠道或出错时返回 nil。
// 当非 OpenAI Video API 时，还会构建自定义格式的响应体。
func tryRealtimeFetch(task *model.Task, isOpenAIVideoAPI bool) []byte {
	if task.PrivateData.H3ReservationConfirmed != nil {
		return nil
	}
	channelModel, err := model.GetChannelById(task.ChannelId, true)
	if err != nil {
		return nil
	}
	if channelModel.Type != constant.ChannelTypeVertexAi && channelModel.Type != constant.ChannelTypeGemini {
		return nil
	}

	baseURL := constant.ChannelBaseURLs[channelModel.Type]
	if channelModel.GetBaseURL() != "" {
		baseURL = channelModel.GetBaseURL()
	}
	proxy := channelModel.GetSetting().Proxy
	adaptor := GetTaskAdaptor(constant.TaskPlatform(strconv.Itoa(channelModel.Type)))
	if adaptor == nil {
		return nil
	}

	resp, err := adaptor.FetchTask(baseURL, channelModel.Key, map[string]any{
		"task_id": task.GetUpstreamTaskID(),
		"action":  task.Action,
	}, proxy)
	if err != nil || resp == nil {
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}

	ti, err := adaptor.ParseTaskResult(body)
	if err != nil || ti == nil {
		return nil
	}

	snap := task.Snapshot()

	// 将上游最新状态更新到 task
	if ti.Status != "" {
		task.Status = model.TaskStatus(ti.Status)
	}
	if ti.Progress != "" {
		task.Progress = ti.Progress
	}
	if strings.HasPrefix(ti.Url, "data:") {
		// data: URI — kept in Data, not ResultURL
	} else if ti.Url != "" {
		task.PrivateData.ResultURL = ti.Url
	} else if task.Status == model.TaskStatusSuccess {
		// No URL from adaptor — construct proxy URL using public task ID
		task.PrivateData.ResultURL = taskcommon.BuildProxyURL(task.TaskID)
	}

	if !snap.Equal(task.Snapshot()) {
		_, _ = task.UpdateWithStatus(snap.Status)
	}

	// OpenAI Video API 由调用者的 ConvertToOpenAIVideo 分支处理
	if isOpenAIVideoAPI {
		return nil
	}

	// 非 OpenAI Video API: 构建自定义格式响应
	format := detectVideoFormat(body)
	out := map[string]any{
		"error":    nil,
		"format":   format,
		"metadata": nil,
		"status":   mapTaskStatusToSimple(task.Status),
		"task_id":  task.TaskID,
		"url":      task.GetResultURL(),
	}
	respBody, _ := common.Marshal(dto.TaskResponse[any]{
		Code: "success",
		Data: out,
	})
	return respBody
}

// detectVideoFormat 从 Gemini/Vertex 原始响应中探测视频格式
func detectVideoFormat(rawBody []byte) string {
	var raw map[string]any
	if err := common.Unmarshal(rawBody, &raw); err != nil {
		return "mp4"
	}
	respObj, ok := raw["response"].(map[string]any)
	if !ok {
		return "mp4"
	}
	vids, ok := respObj["videos"].([]any)
	if !ok || len(vids) == 0 {
		return "mp4"
	}
	v0, ok := vids[0].(map[string]any)
	if !ok {
		return "mp4"
	}
	mt, ok := v0["mimeType"].(string)
	if !ok || mt == "" || strings.Contains(mt, "mp4") {
		return "mp4"
	}
	return mt
}

// mapTaskStatusToSimple 将内部 TaskStatus 映射为简化状态字符串
func mapTaskStatusToSimple(status model.TaskStatus) string {
	switch status {
	case model.TaskStatusSuccess:
		return "succeeded"
	case model.TaskStatusFailure:
		return "failed"
	case model.TaskStatusQueued, model.TaskStatusSubmitted:
		return "queued"
	default:
		return "processing"
	}
}

func TaskModel2Dto(task *model.Task) *dto.TaskDto {
	return &dto.TaskDto{
		ID:         task.ID,
		CreatedAt:  task.CreatedAt,
		UpdatedAt:  task.UpdatedAt,
		TaskID:     task.TaskID,
		Platform:   string(task.Platform),
		UserId:     task.UserId,
		Group:      task.Group,
		ChannelId:  task.ChannelId,
		Quota:      task.Quota,
		Action:     task.Action,
		Status:     string(task.Status),
		FailReason: task.FailReason,
		ResultURL:  task.GetResultURL(),
		SubmitTime: task.SubmitTime,
		StartTime:  task.StartTime,
		FinishTime: task.FinishTime,
		Progress:   task.Progress,
		Properties: task.Properties,
		Username:   task.Username,
		Data:       task.Data,
	}
}
