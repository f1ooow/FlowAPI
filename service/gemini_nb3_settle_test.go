package service

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNanoBanana3PostTextConsumeQuotaAndRequestIdLog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const exprStr = `param("generationConfig.imageConfig.imageSize") == "8K" ? tier("8k", 1500000 * image_count) : tier("standard", 900000 * image_count)`

	oldLogConsume := common.LogConsumeEnabled
	common.LogConsumeEnabled = true
	t.Cleanup(func() { common.LogConsumeEnabled = oldLogConsume })

	tests := []struct {
		name           string
		requestID      string
		reqBody        string
		isStream       bool
		preConsume     int
		deliveredCount int
		usage          *dto.Usage
		wantQuota      int
		wantWallet     int
	}{
		{
			name:           "1K single image sync",
			requestID:      "req-nb3-1k-sync",
			reqBody:        `{"generationConfig":{"imageConfig":{"imageSize":"1K"}}}`,
			preConsume:     45_000,
			deliveredCount: 1,
			usage:          &dto.Usage{PromptTokens: 10, CompletionTokens: 1290, TotalTokens: 1300},
			wantQuota:      45_000,
			wantWallet:     1_000_000 - 45_000,
		},
		{
			name:           "8K single image sync",
			requestID:      "req-nb3-8k-sync",
			reqBody:        `{"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`,
			preConsume:     75_000,
			deliveredCount: 1,
			usage:          &dto.Usage{PromptTokens: 10, CompletionTokens: 1290, TotalTokens: 1300},
			wantQuota:      75_000,
			wantWallet:     1_000_000 - 75_000,
		},
		{
			name:           "1K SVG layering 2 parts stream supplements delta",
			requestID:      "req-nb3-svg-stream",
			reqBody:        `{"generationConfig":{"imageConfig":{"task":"SVG_LAYERING","imageSize":"1K"}}}`,
			isStream:       true,
			preConsume:     45_000,
			deliveredCount: 2,
			usage:          &dto.Usage{PromptTokens: 15, CompletionTokens: 2000, TotalTokens: 2015},
			wantQuota:      90_000,
			wantWallet:     1_000_000 - 90_000,
		},
		{
			name:           "1K 3-layer bitmap URI delivery with 0 tokens still bills",
			requestID:      "req-nb3-uri-3layer",
			reqBody:        `{"generationConfig":{"imageConfig":{"imageSize":"1K"},"responseFormat":{"image":{"delivery":"URI"}}}}`,
			preConsume:     45_000,
			deliveredCount: 3,
			usage:          &dto.Usage{PromptTokens: 0, CompletionTokens: 0, TotalTokens: 0},
			wantQuota:      135_000,
			wantWallet:     1_000_000 - 135_000,
		},
		{
			name:           "0 images delivered refunds full pre-consume",
			requestID:      "req-nb3-zero-img",
			reqBody:        `{"generationConfig":{"imageConfig":{"imageSize":"8K"}}}`,
			preConsume:     75_000,
			deliveredCount: 0,
			usage:          &dto.Usage{PromptTokens: 20, CompletionTokens: 10, TotalTokens: 30},
			wantQuota:      0,
			wantWallet:     1_000_000,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			truncate(t)
			const userID = 901
			const channelID = 903
			seedUser(t, userID, 1_000_000-tt.preConsume)
			seedChannel(t, channelID)

			ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
			ctx.Set(common.RequestIdKey, tt.requestID)
			ctx.Set("token_name", "nb3-token")

			info := &relaycommon.RelayInfo{
				UserId:                 userID,
				OriginModelName:        "gemini-nano-banana-3",
				UsingGroup:             "banana",
				IsStream:               tt.isStream,
				IsPlayground:           true,
				StartTime:              time.Now(),
				FinalPreConsumedQuota:  tt.preConsume,
				DeliveredImageCount:    tt.deliveredCount,
				HasDeliveredImageCount: true,
				ChannelMeta:            &relaycommon.ChannelMeta{ChannelId: channelID},
				PriceData: hosttypes.PriceData{
					GroupRatioInfo: hosttypes.GroupRatioInfo{GroupRatio: 0.10},
				},
				TieredBillingSnapshot: &billingexpr.BillingSnapshot{
					BillingMode:              "tiered_expr",
					ModelName:                "gemini-nano-banana-3",
					ExprString:               exprStr,
					ExprHash:                 billingexpr.ExprHashString(exprStr),
					GroupRatio:               0.10,
					EstimatedQuotaAfterGroup: tt.preConsume,
					QuotaPerUnit:             common.QuotaPerUnit,
				},
				BillingRequestInput: &billingexpr.RequestInput{
					Body: []byte(tt.reqBody),
				},
			}
			info.Billing = &BillingSession{
				relayInfo:        info,
				funding:          &WalletFunding{userId: userID, consumed: tt.preConsume},
				preConsumedQuota: tt.preConsume,
			}

			PostTextConsumeQuota(ctx, info, tt.usage, nil)

			walletQuota, err := model.GetUserQuota(userID, false)
			require.NoError(t, err)
			assert.Equal(t, tt.wantWallet, walletQuota)

			logs, total, err := model.GetUserLogs(userID, model.LogTypeConsume, 0, 0, "", "", 0, 10, "", tt.requestID, "")
			require.NoError(t, err)
			require.Equal(t, int64(1), total)
			require.Len(t, logs, 1)
			assert.Equal(t, tt.requestID, logs[0].RequestId)
			assert.Equal(t, "gemini-nano-banana-3", logs[0].ModelName)
			assert.Equal(t, tt.wantQuota, logs[0].Quota)
			assert.Equal(t, tt.isStream, logs[0].IsStream)
		})
	}
}
