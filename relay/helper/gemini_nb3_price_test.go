package helper

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelPriceHelperTieredPreConsumeImageCountAnd8K(t *testing.T) {
	gin.SetMode(gin.TestMode)

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		saved[key] = value
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
	})

	const nb3Expr = `param("generationConfig.imageConfig.imageSize") == "8K" ? tier("8k", 1500000 * image_count) : tier("standard", 900000 * image_count)`
	exprJSON, err := common.Marshal(map[string]string{"gemini-nano-banana-3": nb3Expr})
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode":    `{"gemini-nano-banana-3":"tiered_expr"}`,
		"billing_setting.billing_expr":    string(exprJSON),
		"group_ratio_setting.group_ratio": `{"banana":0.1}`,
	}))

	tests := []struct {
		name      string
		body      string
		wantQuota int
		wantTier  string
	}{
		{
			name:      "1K native Gemini defaults image_count to 1",
			body:      `{"contents":[{"role":"user","parts":[{"text":"cat"}]}],"generationConfig":{"imageConfig":{"imageSize":"1K"}}}`,
			wantQuota: 45_000,
			wantTier:  "standard",
		},
		{
			name:      "8K native Gemini pre-consumes 8K single image",
			body:      `{"contents":[{"role":"user","parts":[{"text":"cat"}]}],"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`,
			wantQuota: 75_000,
			wantTier:  "8k",
		},
		{
			name:      "explicit n scales pre-consume image_count",
			body:      `{"n":3,"generationConfig":{"imageConfig":{"imageSize":"1K"}}}`,
			wantQuota: 135_000,
			wantTier:  "standard",
		},
		{
			name:      "non-positive n clamps to 1",
			body:      `{"n":0,"generationConfig":{"imageConfig":{"imageSize":"1K"}}}`,
			wantQuota: 45_000,
			wantTier:  "standard",
		},
		{
			name:      "oversized n clamps to MaxImageN",
			body:      `{"n":999999,"generationConfig":{"imageConfig":{"imageSize":"1K"}}}`,
			wantQuota: dto.MaxImageN * 45_000,
			wantTier:  "standard",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:generateContent", bytes.NewReader([]byte(tt.body)))
			ctx.Request.Header.Set("Content-Type", "application/json")
			ctx.Set("group", "banana")

			info := &relaycommon.RelayInfo{
				OriginModelName: "gemini-nano-banana-3",
				UserGroup:       "banana",
				UsingGroup:      "banana",
			}

			priceData, err := ModelPriceHelper(ctx, info, 100, &types.TokenCountMeta{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantQuota, priceData.QuotaToPreConsume)
			require.NotNil(t, info.TieredBillingSnapshot)
			assert.Equal(t, tt.wantTier, info.TieredBillingSnapshot.EstimatedTier)
		})
	}
}
