package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestImageHelperGIFParamsNonPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)

	settings := model_setting.GetGlobalSettings()
	previous := settings.PassThroughRequestEnabled
	settings.PassThroughRequestEnabled = false
	t.Cleanup(func() { settings.PassThroughRequestEnabled = previous })

	channels := []struct {
		name        string
		channelType int
	}{
		{name: "openai", channelType: constant.ChannelTypeOpenAI},
		{name: "newapi", channelType: constant.ChannelTypeNewAPI},
	}

	cases := []struct {
		name     string
		model    string
		raw      string
		wantJSON string
		wantKeys map[string]int64
		absent   []string
	}{
		{
			name:     "forwards frame_count and frame_duration_ms for gpt-image-2.6",
			model:    "gpt-image-2.6",
			raw:      `{"model":"gpt-image-2.6","prompt":"a waving cat","output_format":"gif","frame_count":6,"frame_duration_ms":200,"unknown_param":"drop-me"}`,
			wantJSON: `{"frame_count":6,"frame_duration_ms":200,"model":"gpt-image-2.6","n":1,"output_format":"gif","prompt":"a waving cat"}`,
			wantKeys: map[string]int64{"frame_count": 6, "frame_duration_ms": 200},
			absent:   []string{"unknown_param"},
		},
		{
			name:     "preserves explicit zero GIF params through deepcopy",
			model:    "gpt-image-2.6",
			raw:      `{"model":"gpt-image-2.6","prompt":"a waving cat","output_format":"gif","frame_count":0,"frame_duration_ms":0}`,
			wantJSON: `{"frame_count":0,"frame_duration_ms":0,"model":"gpt-image-2.6","n":1,"output_format":"gif","prompt":"a waving cat"}`,
			wantKeys: map[string]int64{"frame_count": 0, "frame_duration_ms": 0},
		},
		{
			name:     "omits GIF params when absent on gpt-image-2.6",
			model:    "gpt-image-2.6",
			raw:      `{"model":"gpt-image-2.6","prompt":"a waving cat","output_format":"gif"}`,
			wantJSON: `{"model":"gpt-image-2.6","n":1,"output_format":"gif","prompt":"a waving cat"}`,
			absent:   []string{"frame_count", "frame_duration_ms"},
		},
		{
			name:     "leaves other image models unchanged",
			model:    "gpt-image-1",
			raw:      `{"model":"gpt-image-1","prompt":"a waving cat","output_format":"png"}`,
			wantJSON: `{"model":"gpt-image-1","n":1,"output_format":"png","prompt":"a waving cat","quality":"auto"}`,
			absent:   []string{"frame_count", "frame_duration_ms"},
		},
	}

	for _, ch := range channels {
		t.Run(ch.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					received := make(chan []byte, 1)
					upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						body, err := io.ReadAll(r.Body)
						assert.NoError(t, err)
						received <- body
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusBadRequest)
						_, _ = io.WriteString(w, `{"error":{"message":"captured upstream request","type":"invalid_request_error"}}`)
					}))
					defer upstream.Close()

					ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
					ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/images/generations", strings.NewReader(tc.raw))
					ctx.Request.Header.Set("Content-Type", "application/json")
					defer common.CleanupBodyStorage(ctx)

					request, err := helper.GetAndValidOpenAIImageRequest(ctx, relayconstant.RelayModeImagesGenerations)
					require.NoError(t, err)

					common.SetContextKey(ctx, constant.ContextKeyChannelType, ch.channelType)
					common.SetContextKey(ctx, constant.ContextKeyChannelBaseUrl, upstream.URL)
					common.SetContextKey(ctx, constant.ContextKeyChannelKey, "test-key")
					common.SetContextKey(ctx, constant.ContextKeyOriginalModel, tc.model)
					common.SetContextKey(ctx, constant.ContextKeyChannelSetting, dto.ChannelSettings{
						PassThroughBodyEnabled: false,
					})

					info := &relaycommon.RelayInfo{
						OriginModelName: tc.model,
						Request:         request,
						RequestURLPath:  "/v1/images/generations",
						RelayMode:       relayconstant.RelayModeImagesGenerations,
					}

					apiErr := ImageHelper(ctx, info)
					require.NotNil(t, apiErr)
					require.Len(t, received, 1, "handler must have reached the upstream")

					actual := <-received
					assert.Equal(t, tc.wantJSON, string(actual))
					for key, want := range tc.wantKeys {
						val := gjson.GetBytes(actual, key)
						assert.True(t, val.Exists(), key)
						assert.Equal(t, want, val.Int(), key)
					}
					for _, key := range tc.absent {
						assert.False(t, gjson.GetBytes(actual, key).Exists(), key)
					}
				})
			}
		})
	}
}
