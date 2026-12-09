package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRelayClaudeKeepAlive covers end-to-end Claude stream keepalive behavior:
// 1. Slow upstream 500 after `: PING` still fails over to backup channel;
// 2. Fast failure before any `: PING` returns clean JSON with no leaked SSE headers;
// 3. Exhausted retries after `: PING` terminate with a Claude SSE error frame.
func TestRelayClaudeKeepAlive(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Token{}, &model.Log{}))
	oldBatch, oldCache := common.BatchUpdateEnabled, common.MemoryCacheEnabled
	common.BatchUpdateEnabled, common.MemoryCacheEnabled = false, false
	oldModelRatio := ratio_setting.ModelRatio2JSONString()
	generalSettings := operation_setting.GetGeneralSetting()
	oldPingEnabled, oldPingInterval := generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds
	t.Cleanup(func() {
		common.BatchUpdateEnabled, common.MemoryCacheEnabled = oldBatch, oldCache
		generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds = oldPingEnabled, oldPingInterval
		require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(oldModelRatio))
	})
	require.NoError(t, ratio_setting.UpdateModelRatioByJSONString(`{"claude-ka-failover":1,"claude-ka-fastfail":1,"claude-ka-exhausted":1}`))
	service.InitHttpClient()

	t.Run("failover succeeds after slow channel 1 triggers keepalive ping", func(t *testing.T) {
		generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds = true, 1
		var ch1Calls, ch2Calls atomic.Int32
		ch1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			ch1Calls.Add(1)
			time.Sleep(1200 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"slow upstream failure"}}`))
		}))
		t.Cleanup(ch1.Close)

		ch2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			ch2Calls.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_ka\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-ka-failover\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":1}}}\n\n" +
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"recovered\"}}\n\n" +
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n" +
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
			))
		}))
		t.Cleanup(ch2.Close)

		require.NoError(t, db.Create(&model.User{Id: 8101, Username: "ka-user-1", AffCode: "ka1", Quota: 1000000, Group: "default"}).Error)
		require.NoError(t, db.Create(&model.Token{Id: 8101, UserId: 8101, Key: "ka-token-1", RemainQuota: 1000000, Status: common.TokenStatusEnabled}).Error)
		weight, p1, p2 := uint(100), int64(20), int64(10)
		c1 := &model.Channel{Id: 8110, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Name: "ch1-slow-500", Key: "k1", BaseURL: &ch1.URL, Group: "default", Models: "claude-ka-failover", Weight: &weight, Priority: &p1, OtherSettings: `{"reliability":{"max_attempts":1}}`}
		c2 := &model.Channel{Id: 8111, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Name: "ch2-ok", Key: "k2", BaseURL: &ch2.URL, Group: "default", Models: "claude-ka-failover", Weight: &weight, Priority: &p2, OtherSettings: `{"reliability":{"max_attempts":1}}`}
		require.NoError(t, db.Create(c1).Error)
		require.NoError(t, db.Create(c2).Error)
		require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "claude-ka-failover", ChannelId: c1.Id, Enabled: true, Priority: &p1, Weight: weight}).Error)
		require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "claude-ka-failover", ChannelId: c2.Id, Enabled: true, Priority: &p2, Weight: weight}).Error)

		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-ka-failover","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		ctx.Request.Header.Set("Content-Type", "application/json")
		for k, v := range map[string]any{"id": 8101, "token_id": 8101, "token_key": "ka-token-1", "token_name": "ka-token-1", "token_group": "default", "group": "default"} {
			ctx.Set(k, v)
		}
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyUsingGroup, "default")
		require.Nil(t, middleware.SetupContextForSelectedChannel(ctx, c1, "claude-ka-failover"))
		t.Cleanup(func() { common.CleanupBodyStorage(ctx) })

		Relay(ctx, types.RelayFormatClaude)

		assert.Equal(t, int32(1), ch1Calls.Load())
		assert.Equal(t, int32(1), ch2Calls.Load(), "must fail over to ch2 even after : PING was sent during ch1 slow failure")
		body := rec.Body.String()
		assert.True(t, strings.HasPrefix(body, ": PING\n\n"), "expected keepalive ping before failover stream, got: %q", body)
		assert.Contains(t, body, "recovered")
	})

	t.Run("fast failure before first ping returns JSON without SSE headers", func(t *testing.T) {
		generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds = true, 60
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"bad input"}}`))
		}))
		t.Cleanup(upstream.Close)

		require.NoError(t, db.Create(&model.User{Id: 8102, Username: "ka-user-2", AffCode: "ka2", Quota: 1000000, Group: "default"}).Error)
		require.NoError(t, db.Create(&model.Token{Id: 8102, UserId: 8102, Key: "ka-token-2", RemainQuota: 1000000, Status: common.TokenStatusEnabled}).Error)
		weight, p1 := uint(100), int64(10)
		ch := &model.Channel{Id: 8112, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Name: "fast-400", Key: "k1", BaseURL: &upstream.URL, Group: "default", Models: "claude-ka-fastfail", Weight: &weight, Priority: &p1, OtherSettings: `{"reliability":{"max_attempts":1}}`}
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "claude-ka-fastfail", ChannelId: ch.Id, Enabled: true, Priority: &p1, Weight: weight}).Error)

		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-ka-fastfail","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		ctx.Request.Header.Set("Content-Type", "application/json")
		for k, v := range map[string]any{"id": 8102, "token_id": 8102, "token_key": "ka-token-2", "token_name": "ka-token-2", "token_group": "default", "group": "default"} {
			ctx.Set(k, v)
		}
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyUsingGroup, "default")
		require.Nil(t, middleware.SetupContextForSelectedChannel(ctx, ch, "claude-ka-fastfail"))
		t.Cleanup(func() { common.CleanupBodyStorage(ctx) })

		Relay(ctx, types.RelayFormatClaude)

		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.True(t, strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json"))
		assert.Empty(t, rec.Header().Get("Cache-Control"))
		assert.Empty(t, rec.Header().Get("X-Accel-Buffering"))
		require.Eventually(t, func() bool {
			var user model.User
			return db.First(&user, 8102).Error == nil && user.Quota == 1000000
		}, 5*time.Second, time.Millisecond)
	})

	t.Run("exhausted retries after keepalive ping emits Claude SSE error event", func(t *testing.T) {
		generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds = true, 1
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			time.Sleep(1200 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"all upstream down"}}`))
		}))
		t.Cleanup(upstream.Close)

		require.NoError(t, db.Create(&model.User{Id: 8103, Username: "ka-user-3", AffCode: "ka3", Quota: 1000000, Group: "default"}).Error)
		require.NoError(t, db.Create(&model.Token{Id: 8103, UserId: 8103, Key: "ka-token-3", RemainQuota: 1000000, Status: common.TokenStatusEnabled}).Error)
		weight, p1 := uint(100), int64(10)
		ch := &model.Channel{Id: 8113, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled, Name: "slow-500-only", Key: "k1", BaseURL: &upstream.URL, Group: "default", Models: "claude-ka-exhausted", Weight: &weight, Priority: &p1, OtherSettings: `{"reliability":{"max_attempts":1}}`}
		require.NoError(t, db.Create(ch).Error)
		require.NoError(t, db.Create(&model.Ability{Group: "default", Model: "claude-ka-exhausted", ChannelId: ch.Id, Enabled: true, Priority: &p1, Weight: weight}).Error)

		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-ka-exhausted","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		ctx.Request.Header.Set("Content-Type", "application/json")
		for k, v := range map[string]any{"id": 8103, "token_id": 8103, "token_key": "ka-token-3", "token_name": "ka-token-3", "token_group": "default", "group": "default"} {
			ctx.Set(k, v)
		}
		common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
		common.SetContextKey(ctx, constant.ContextKeyUsingGroup, "default")
		require.Nil(t, middleware.SetupContextForSelectedChannel(ctx, ch, "claude-ka-exhausted"))
		t.Cleanup(func() { common.CleanupBodyStorage(ctx) })

		Relay(ctx, types.RelayFormatClaude)

		body := rec.Body.String()
		assert.True(t, strings.HasPrefix(body, ": PING\n\n"))
		assert.Contains(t, body, "event: error\n")
		assert.Contains(t, body, "all upstream down")
		require.Eventually(t, func() bool {
			var user model.User
			return db.First(&user, 8103).Error == nil && user.Quota == 1000000
		}, 5*time.Second, time.Millisecond)
	})
}
