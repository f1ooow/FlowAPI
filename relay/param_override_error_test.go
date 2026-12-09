package relay

import (
	"errors"
	"net/http"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewAPIErrorFromParamOverride_ClassifiesRequestValueVsConfigError(t *testing.T) {
	reqErr := newAPIErrorFromParamOverride(&relaycommon.ParamOverrideRequestValueError{
		Path: "temperature",
		Err:  errors.New("numeric comparison requires both values to be numbers"),
	})
	require.NotNil(t, reqErr)
	assert.Equal(t, http.StatusBadRequest, reqErr.StatusCode)
	assert.Equal(t, types.ErrorCodeInvalidRequest, reqErr.GetErrorCode())
	assert.True(t, types.IsSkipRetryError(reqErr))
	assert.False(t, types.IsChannelError(reqErr))

	cfgErr := newAPIErrorFromParamOverride(errors.New("unsupported comparison mode: bogus"))
	require.NotNil(t, cfgErr)
	assert.Equal(t, types.ErrorCodeChannelParamOverrideInvalid, cfgErr.GetErrorCode())
	assert.True(t, types.IsChannelError(cfgErr))
}

func TestParamOverrideContextMismatchIsConfigErrorNotRequestError(t *testing.T) {
	body := []byte(`{"model":"gpt-4o"}`)
	override := map[string]any{
		"operations": []any{
			map[string]any{
				"path":  "temperature",
				"mode":  "set",
				"value": 0.5,
				"conditions": []any{
					map[string]any{
						"path":  "user_id",
						"mode":  "full",
						"value": "not-a-number",
					},
				},
			},
		},
	}
	_, err := relaycommon.ApplyParamOverride(body, override, map[string]any{"user_id": 42})
	require.Error(t, err)
	var reqValErr *relaycommon.ParamOverrideRequestValueError
	assert.False(t, errors.As(err, &reqValErr), "internal contextJSON mismatch must stay a channel config error, not a 400 request error")
	apiErr := newAPIErrorFromParamOverride(err)
	assert.Equal(t, types.ErrorCodeChannelParamOverrideInvalid, apiErr.GetErrorCode())
}
