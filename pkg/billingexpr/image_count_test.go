package billingexpr

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNanoBanana3ImageCountAnd8KTieredPricing(t *testing.T) {
	const exprStr = `param("generationConfig.imageConfig.imageSize") == "8K" ? tier("8k", 1500000 * image_count) : tier("standard", 900000 * image_count)`
	const quotaPerUnit = 500_000.0
	const groupRatio = 0.10 // 0.90 * 0.10 = 0.09 CNY/layer; 1.50 * 0.10 = 0.15 CNY/layer

	snap := &BillingSnapshot{
		BillingMode:  "tiered_expr",
		ModelName:    "gemini-nano-banana-3",
		ExprString:   exprStr,
		ExprHash:     ExprHashString(exprStr),
		GroupRatio:   groupRatio,
		QuotaPerUnit: quotaPerUnit,
		ExprVersion:  DefaultExprVersion,
	}

	tests := []struct {
		name       string
		body       string
		imageCount float64
		wantTier   string
		wantQuota  int
	}{
		{
			name:       "1K single image bills 0.09",
			body:       `{"generationConfig":{"imageConfig":{"imageSize":"1K"}}}`,
			imageCount: 1,
			wantTier:   "standard",
			wantQuota:  45_000,
		},
		{
			name:       "2K single image bills 0.09",
			body:       `{"generationConfig":{"imageConfig":{"imageSize":"2K"}}}`,
			imageCount: 1,
			wantTier:   "standard",
			wantQuota:  45_000,
		},
		{
			name:       "4K single image bills 0.09",
			body:       `{"generationConfig":{"imageConfig":{"imageSize":"4K"}}}`,
			imageCount: 1,
			wantTier:   "standard",
			wantQuota:  45_000,
		},
		{
			name:       "8K single image bills 0.15",
			body:       `{"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`,
			imageCount: 1,
			wantTier:   "8k",
			wantQuota:  75_000,
		},
		{
			name:       "1K SVG layering 2 parts bills 0.18",
			body:       `{"generationConfig":{"imageConfig":{"task":"SVG_LAYERING","imageSize":"1K"}}}`,
			imageCount: 2,
			wantTier:   "standard",
			wantQuota:  90_000,
		},
		{
			name:       "1K 3-layer bitmap bills 0.27",
			body:       `{"generationConfig":{"imageConfig":{"imageSize":"1K"}}}`,
			imageCount: 3,
			wantTier:   "standard",
			wantQuota:  135_000,
		},
		{
			name:       "0 images delivered bills 0",
			body:       `{"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`,
			imageCount: 0,
			wantTier:   "8k",
			wantQuota:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := ComputeTieredQuotaWithRequest(snap, TokenParams{ImageCount: tt.imageCount}, RequestInput{
				Body: []byte(tt.body),
			})
			require.NoError(t, err)
			assert.Equal(t, tt.wantTier, res.MatchedTier)
			assert.Equal(t, tt.wantQuota, res.ActualQuotaAfterGroup)
			assert.Nil(t, res.Clamp)
		})
	}
}

func TestExistingGeminiImageTieredExprUnchangedByImageCount(t *testing.T) {
	const proExpr = `tier("base", p * 2 + c * 12 + img_o * 120)`
	const flashExpr = `tier("base", p * 0.5 + c * 3 + img_o * 60)`

	for _, tc := range []struct {
		name string
		expr string
	}{
		{"gemini-3-pro-image-preview", proExpr},
		{"gemini-3.1-flash-image-preview", flashExpr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := &BillingSnapshot{
				BillingMode:  "tiered_expr",
				ExprString:   tc.expr,
				ExprHash:     ExprHashString(tc.expr),
				GroupRatio:   1,
				QuotaPerUnit: 500_000,
			}
			base, err := ComputeTieredQuota(snap, TokenParams{P: 500, C: 100, ImgO: 1120})
			require.NoError(t, err)
			withImgCount, err := ComputeTieredQuota(snap, TokenParams{P: 500, C: 100, ImgO: 1120, ImageCount: 3})
			require.NoError(t, err)
			assert.Equal(t, base.ActualQuotaAfterGroup, withImgCount.ActualQuotaAfterGroup)
			assert.False(t, UsedVars(tc.expr)["image_count"])
		})
	}
}
