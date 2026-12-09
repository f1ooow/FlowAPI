package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestoreAutoDisabledMultiKeyChannel(t *testing.T) {
	t.Run("restores auto-disabled channel and clears auto-ban counters", func(t *testing.T) {
		ch := &model.Channel{
			Status: common.ChannelStatusAutoDisabled,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey:         true,
				MultiKeySize:       2,
				MultiKeyStatusList: map[int]int{1: common.ChannelStatusAutoDisabled},
			},
		}
		ch.SetOtherInfo(map[string]any{
			"status_reason":     "All keys are disabled",
			"status_time":       int64(12345),
			"auto_ban_failures": 4,
			"auto_ban_until":    int64(99999),
		})

		assert.True(t, ch.RestoreAutoDisabledMultiKeyChannel())
		assert.Equal(t, common.ChannelStatusEnabled, ch.Status)
		info := ch.GetOtherInfo()
		assert.NotContains(t, info, "status_reason")
		assert.NotContains(t, info, "status_time")
		assert.NotContains(t, info, "auto_ban_failures")
		assert.NotContains(t, info, "auto_ban_until")
	})

	t.Run("never resurrects manually disabled channel even with stale all-keys reason", func(t *testing.T) {
		ch := &model.Channel{
			Status: common.ChannelStatusManuallyDisabled,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey:         true,
				MultiKeySize:       2,
				MultiKeyStatusList: map[int]int{},
			},
		}
		ch.SetOtherInfo(map[string]any{
			"status_reason": "All keys are disabled",
		})

		assert.False(t, ch.RestoreAutoDisabledMultiKeyChannel())
		assert.Equal(t, common.ChannelStatusManuallyDisabled, ch.Status)
		assert.Equal(t, "All keys are disabled", ch.GetOtherInfo()["status_reason"])
	})
}

func TestManageMultiKeys_NeverResurrectsTagDisabledOrConcurrentManualDisable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := setupModelListControllerTestDB(t)
	oldCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = oldCache })

	tag := "manual-tag"
	weight, priority := uint(100), int64(10)

	t.Run("DisableChannelByTag is not resurrected by enable_key", func(t *testing.T) {
		ch := &model.Channel{
			Id:       9101,
			Type:     constant.ChannelTypeOpenAI,
			Status:   common.ChannelStatusAutoDisabled,
			Name:     "tag-disabled-mk",
			Key:      "k1\nk2",
			Group:    "default",
			Models:   "gpt-4o",
			Tag:      &tag,
			Weight:   &weight,
			Priority: &priority,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey:   true,
				MultiKeySize: 2,
				MultiKeyStatusList: map[int]int{
					0: common.ChannelStatusAutoDisabled,
					1: common.ChannelStatusAutoDisabled,
				},
			},
		}
		ch.SetOtherInfo(map[string]any{
			"status_reason":     "All keys are disabled",
			"auto_ban_failures": 4,
		})
		require.NoError(t, db.Create(ch).Error)

		// Admin disables by tag, which sets status=ManuallyDisabled without overwriting status_reason.
		require.NoError(t, model.DisableChannelByTag(tag))

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/channel/multi_key/manage", bytes.NewBufferString(`{"channel_id":9101,"action":"enable_key","key_index":0}`))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Set("id", 1)
		c.Set("role", common.RoleRootUser)

		ManageMultiKeys(c)
		require.Equal(t, http.StatusOK, rec.Code)

		reloaded, err := model.GetChannelById(9101, true)
		require.NoError(t, err)
		assert.Equal(t, common.ChannelStatusManuallyDisabled, reloaded.Status)
	})

	t.Run("reloads channel inside pollingLock so concurrent manual disable is preserved", func(t *testing.T) {
		ch := &model.Channel{
			Id:       9102,
			Type:     constant.ChannelTypeOpenAI,
			Status:   common.ChannelStatusAutoDisabled,
			Name:     "race-mk",
			Key:      "k1\nk2",
			Group:    "default",
			Models:   "gpt-4o",
			Weight:   &weight,
			Priority: &priority,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey:   true,
				MultiKeySize: 2,
				MultiKeyStatusList: map[int]int{
					0: common.ChannelStatusAutoDisabled,
					1: common.ChannelStatusAutoDisabled,
				},
			},
		}
		ch.SetOtherInfo(map[string]any{
			"status_reason": "All keys are disabled",
		})
		require.NoError(t, db.Create(ch).Error)

		// Hold pollingLock so ManageMultiKeys reads the initial AutoDisabled snapshot
		// before blocking on the lock, while an admin manual disable commits to DB.
		lock := model.GetChannelPollingLock(9102)
		lock.Lock()

		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/api/channel/multi_key/manage", bytes.NewBufferString(`{"channel_id":9102,"action":"enable_key","key_index":0}`))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Set("id", 1)
			c.Set("role", common.RoleRootUser)
			ManageMultiKeys(c)
			done <- rec.Code
		}()

		// Commit manual disable directly to DB while holding the polling lock.
		require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", 9102).Update("status", common.ChannelStatusManuallyDisabled).Error)
		lock.Unlock()

		assert.Equal(t, http.StatusOK, <-done)
		reloaded, err := model.GetChannelById(9102, true)
		require.NoError(t, err)
		assert.Equal(t, common.ChannelStatusManuallyDisabled, reloaded.Status)
	})
}
