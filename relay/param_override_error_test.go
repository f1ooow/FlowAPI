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
