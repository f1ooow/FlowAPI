package service

import (
	"errors"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/stretchr/testify/assert"
)

func TestShouldDisableChannelSkipsLocalErrors(t *testing.T) {
	oldAutoDisable := common.AutomaticDisableChannelEnabled
	common.AutomaticDisableChannelEnabled = true
	t.Cleanup(func() { common.AutomaticDisableChannelEnabled = oldAutoDisable })

	localEcho := types.NewErrorWithStatusCode(
		errors.New("invalid request: insufficient_quota"),
		types.ErrorCodeInvalidRequest,
		http.StatusUnauthorized,
	)
	assert.Equal(t, "local", RelayErrorSource(localEcho))
	assert.False(t, ShouldDisableChannel(localEcho))

	channelErr := types.NewError(errors.New("bad override"), types.ErrorCodeChannelParamOverrideInvalid)
	assert.Equal(t, "channel", RelayErrorSource(channelErr))
	assert.True(t, ShouldDisableChannel(channelErr))

	upstreamBadResp := types.NewErrorWithStatusCode(
		errors.New("upstream 401"),
		types.ErrorCodeBadResponseStatusCode,
		http.StatusUnauthorized,
	)
	assert.Equal(t, "upstream", RelayErrorSource(upstreamBadResp))
	assert.True(t, ShouldDisableChannel(upstreamBadResp))

	assert.Equal(t, "", RelayErrorSource(nil))

	// Local 500 errors (such as ErrorCodeBadRequestBody from AWS/Volcengine)
	// must neither retry nor auto-ban channels in ClassifyRelayRetry.
	local500 := types.NewErrorWithStatusCode(
		errors.New("bad request body"),
		types.ErrorCodeBadRequestBody,
		http.StatusInternalServerError,
	)
	assert.Equal(t, "local", RelayErrorSource(local500))
	assert.False(t, ShouldDisableChannel(local500))
	decision := ClassifyRelayRetry(nil, local500, false)
	assert.False(t, decision.Retryable)
	assert.False(t, decision.AutoBanEligible)
	assert.Equal(t, "local_or_client_error", decision.Reason)
}
