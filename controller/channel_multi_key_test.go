package controller

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
)

func TestRestoreMultiKeyChannelIfAvailable(t *testing.T) {
	t.Run("restores auto-disabled channel when all keys had failed and one is re-enabled", func(t *testing.T) {
		ch := &model.Channel{
			Status: common.ChannelStatusAutoDisabled,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey:         true,
				MultiKeySize:       2,
				MultiKeyStatusList: map[int]int{1: common.ChannelStatusAutoDisabled},
			},
		}
		ch.SetOtherInfo(map[string]any{
			"status_reason": "All keys are disabled",
			"status_time":   int64(12345),
		})

		restoreMultiKeyChannelIfAvailable(ch)

		assert.Equal(t, common.ChannelStatusEnabled, ch.Status)
		info := ch.GetOtherInfo()
		assert.NotContains(t, info, "status_reason")
		assert.NotContains(t, info, "status_time")
	})

	t.Run("keeps later manual admin disable", func(t *testing.T) {
		ch := &model.Channel{
			Status: common.ChannelStatusManuallyDisabled,
			ChannelInfo: model.ChannelInfo{
				IsMultiKey:         true,
				MultiKeySize:       2,
				MultiKeyStatusList: map[int]int{},
			},
		}
		ch.SetOtherInfo(map[string]any{
			"status_reason": "disabled by admin",
		})

		restoreMultiKeyChannelIfAvailable(ch)

		assert.Equal(t, common.ChannelStatusManuallyDisabled, ch.Status)
		assert.Equal(t, "disabled by admin", ch.GetOtherInfo()["status_reason"])
	})
}
