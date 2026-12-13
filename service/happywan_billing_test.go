package service

import (
	"context"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHappyWanDefaultPricesAndMediaBillingUnits(t *testing.T) {
	defaults := ratio_setting.GetDefaultModelPriceMap()
	assert.InDelta(t, 0.60, defaults["happywan"], 1e-9)
	assert.InDelta(t, 0.90, defaults["happywan-prime"], 1e-9)
	assert.InDelta(t, 0.90, defaults["gemini-nano-banana-3"], 1e-9)

	assert.Equal(t, "seconds", model.MediaBillingUnit("happywan", true, ""))
	assert.Equal(t, "seconds", model.MediaBillingUnit("happywan-prime", true, ""))
	assert.Equal(t, "expression", model.MediaBillingUnit("gemini-nano-banana-3", false, "tiered_expr"))
	assert.Equal(t, "images", model.MediaBillingUnit("gemini-nano-banana-3", true, ""))
}

func TestHappyWanSettlementSmartDurationAndRequestIdLogAssociation(t *testing.T) {
	oldLogConsume := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = oldLogConsume })

	t.Run("Ali smart duration (-1 reserves 45s) settles at actual output + deduped ref video with request_id log", func(t *testing.T) {
		truncate(t)
		seedUser(t, 951, 50_000_000)
		seedToken(t, 952, 951, "hw-token", 50_000_000)
		seedChannel(t, 953)

		// happywan-prime base=0.90, cost_ratio/group=0.50, 1080P=2.0 -> 0.90 CNY/s = 450,000 quota/s.
		// Smart duration reserves 45s output + 8s ref video = 53s.
		const perSec = 450_000
		const reservedSec = 53.0
		pre := int(reservedSec) * perSec
		const reqID = "req-happywan-smart-001"

		task := makeTask(951, 953, pre, 952, "wallet", 0)
		task.TaskID = "task_hw_smart"
		task.SubmitTime = time.Now().Unix()
		task.Properties.OriginModelName = "happywan-prime"
		task.PrivateData.RequestId = reqID
		task.PrivateData.BillingContext = &model.TaskBillingContext{
			BillingUnit:        "output_seconds",
			ModelPrice:         0.90,
			GroupRatio:         0.50,
			InputVideoDuration: 8,
			WanInputBilled:     true,
			Resolution:         "1080P",
			OtherRatios:        map[string]float64{"seconds": reservedSec, "resolution": 2.0},
			OriginModelName:    "happywan-prime",
		}
		require.NoError(t, task.Insert())

		// Upstream finishes with 12s actual output -> total billed = (12 + 8) = 20s -> refund 33s.
		a := &wanBillingTestAdaptor{result: &relaycommon.TaskInfo{
			Status:              model.TaskStatusSuccess,
			Url:                 "https://dashscope-result.oss.aliyuncs.com/smart.mp4",
			OutputVideoDuration: 12,
		}}
		ch := &model.Channel{Id: 953, Type: 17, Key: "ali-key"}
		require.NoError(t, updateVideoSingleTask(context.Background(), a, ch, task.TaskID, map[string]*model.Task{task.TaskID: task}))

		wantActual := 20 * perSec
		wantRefund := pre - wantActual
		assert.Equal(t, wantActual, task.Quota)
		assert.Equal(t, 12.0, task.PrivateData.BillingContext.OutputVideoDuration)
		assert.False(t, task.PrivateData.BillingContext.OutputDurationUnverified)
		assert.Equal(t, 50_000_000+wantRefund, getUserQuota(t, 951))

		// GET /api/log/self?request_id=reqID (logType=0) must hit the settlement delta log with original model name.
		logs, total, err := model.GetUserLogs(951, model.LogTypeUnknown, 0, 0, "", "", 0, 10, "", reqID, "")
		require.NoError(t, err)
		require.Equal(t, int64(1), total)
		assert.Equal(t, reqID, logs[0].RequestId)
		assert.Equal(t, "happywan-prime", logs[0].ModelName)
		assert.Equal(t, model.LogTypeRefund, logs[0].Type)
		assert.Equal(t, wantRefund, logs[0].Quota)
	})

	t.Run("RollDek 45s output plus reference video exceeds 30s without tripping wan3.0 cap", func(t *testing.T) {
		truncate(t)
		seedUser(t, 961, 50_000_000)
		seedToken(t, 962, 961, "hw-token-2", 50_000_000)
		seedChannel(t, 963)

		// happywan base=0.60, group=0.50, 480P=0.5 -> 0.15 CNY/s = 75,000 quota/s.
		// 45s output + 10s ref video = 55s. RollDek omits output duration so settles at requested 45s + 10s.
		const perSec = 75_000
		const pre = 55 * perSec
		task := makeTask(961, 963, pre, 962, "wallet", 0)
		task.TaskID = "task_hw_45s"
		task.SubmitTime = time.Now().Unix()
		task.Properties.OriginModelName = "happywan"
		task.PrivateData.RequestId = "req-happywan-45s"
		task.PrivateData.BillingContext = &model.TaskBillingContext{
			BillingUnit:        "output_seconds",
			ModelPrice:         0.60,
			GroupRatio:         0.50,
			InputVideoDuration: 10,
			WanInputBilled:     true,
			Resolution:         "480P",
			OtherRatios:        map[string]float64{"seconds": 55, "resolution": 0.5},
			OriginModelName:    "happywan",
		}
		require.NoError(t, task.Insert())

		a := &wanBillingTestAdaptor{result: &relaycommon.TaskInfo{
			Status: model.TaskStatusSuccess,
			Url:    "https://routek.ai/v1/tasks/task_1/artifacts/video/content",
		}}
		ch := &model.Channel{Id: 963, Type: 1, Key: "rolldek-key"}
		require.NoError(t, updateVideoSingleTask(context.Background(), a, ch, task.TaskID, map[string]*model.Task{task.TaskID: task}))

		assert.Equal(t, pre, task.Quota)
		assert.Equal(t, 45.0, task.PrivateData.BillingContext.OutputVideoDuration)
		assert.True(t, task.PrivateData.BillingContext.OutputDurationUnverified)
	})

	t.Run("Failed HappyWan task refunds full pre-consume and associates request_id", func(t *testing.T) {
		truncate(t)
		seedUser(t, 971, 50_000_000)
		seedToken(t, 972, 971, "hw-token-fail", 50_000_000)
		seedChannel(t, 973)

		const pre = 750_000
		const reqID = "req-happywan-fail-001"
		task := makeTask(971, 973, pre, 972, "wallet", 0)
		task.TaskID = "task_hw_fail"
		task.SubmitTime = time.Now().Unix()
		task.Properties.OriginModelName = "happywan"
		task.PrivateData.RequestId = reqID
		task.PrivateData.BillingContext = &model.TaskBillingContext{
			BillingUnit:     "output_seconds",
			ModelPrice:      0.60,
			GroupRatio:      0.50,
			OtherRatios:     map[string]float64{"seconds": 5, "resolution": 1.0},
			OriginModelName: "happywan",
		}
		require.NoError(t, task.Insert())

		a := &wanBillingTestAdaptor{result: &relaycommon.TaskInfo{
			Status: model.TaskStatusFailure,
			Reason: "content policy violation",
		}}
		ch := &model.Channel{Id: 973, Type: 17, Key: "ali-key"}
		require.NoError(t, updateVideoSingleTask(context.Background(), a, ch, task.TaskID, map[string]*model.Task{task.TaskID: task}))

		assert.Equal(t, 0, task.Quota)
		assert.Equal(t, 50_000_000+pre, getUserQuota(t, 971))

		logs, total, err := model.GetUserLogs(971, model.LogTypeUnknown, 0, 0, "", "", 0, 10, "", reqID, "")
		require.NoError(t, err)
		require.Equal(t, int64(1), total)
		assert.Equal(t, reqID, logs[0].RequestId)
		assert.Equal(t, "happywan", logs[0].ModelName)
		assert.Equal(t, model.LogTypeRefund, logs[0].Type)
		assert.Equal(t, pre, logs[0].Quota)
	})
}
