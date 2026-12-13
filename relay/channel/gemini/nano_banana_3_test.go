package gemini

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeminiDeliveredImageCountSyncNativeAndChat(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantCount int
	}{
		{
			name:      "1K single inline jpeg",
			body:      `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/jpeg","data":"abc123"}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1290,"totalTokenCount":1300}}`,
			wantCount: 1,
		},
		{
			name:      "SVG_LAYERING returns svg plus png plus text as 2 parts",
			body:      `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"PHN2Zz48Zz48L2c+PGc+PC9nPjwvc3ZnPg=="}},{"inlineData":{"mimeType":"image/png","data":"iVBORw0KGgo="}},{"text":"layered svg"}]}}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":2000,"totalTokenCount":2020}}`,
			wantCount: 2,
		},
		{
			name:      "3-layer bitmap excludes thought image part",
			body:      `{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"thoughtPreview"}},{"inlineData":{"mimeType":"image/jpeg","data":"bgLayer"}},{"inlineData":{"mimeType":"image/png","data":"fgLayer1"}},{"inlineData":{"mimeType":"image/png","data":"fgLayer2"}}]}}]}`,
			wantCount: 3,
		},
		{
			name:      "URI delivery fileData camelCase snake_case and omitted mimeType",
			body:      `{"candidates":[{"content":{"role":"model","parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://cdn.example/1.png"}},{"file_data":{"mime_type":"IMAGE/WEBP","file_uri":"https://cdn.example/2.webp"}},{"fileData":{"fileUri":"https://cdn.example/3.png"}},{"fileData":{"mimeType":"audio/mpeg","fileUri":"https://cdn.example/audio.mp3"}},{"thought":true,"fileData":{"mimeType":"image/png","fileUri":"https://cdn.example/thought.png"}}]}}]}`,
			wantCount: 3,
		},
		{
			name:      "part with both inlineData and fileData is counted once",
			body:      `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"imgData"},"fileData":{"mimeType":"image/png","fileUri":"https://cdn.example/dup.png"}}]}}]}`,
			wantCount: 1,
		},
		{
			name:      "text-only refusal delivers 0 images",
			body:      `{"candidates":[{"content":{"role":"model","parts":[{"text":"cannot generate this"}]}}],"usageMetadata":{"promptTokenCount":50,"candidatesTokenCount":10,"totalTokenCount":60}}`,
			wantCount: 0,
		},
		{
			name:      "empty candidates blocked response delivers 0 images",
			body:      `{"candidates":[],"promptFeedback":{"blockReason":"SAFETY"}}`,
			wantCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, handlerName := range []string{"native", "chat"} {
				t.Run(handlerName, func(t *testing.T) {
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:generateContent", nil)

					info := &relaycommon.RelayInfo{
						RelayFormat:     types.RelayFormatGemini,
						OriginModelName: "gemini-nano-banana-3",
						ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
					}
					resp := &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(strings.NewReader(tt.body)),
					}

					var newAPIError *types.NewAPIError
					if handlerName == "native" {
						_, newAPIError = GeminiTextGenerationHandler(c, info, resp)
					} else {
						_, newAPIError = GeminiChatHandler(c, info, resp)
					}
					require.Nil(t, newAPIError)
					assert.True(t, info.HasDeliveredImageCount)
					assert.Equal(t, tt.wantCount, info.DeliveredImageCount)
				})
			}
		})
	}
}

func TestGeminiStreamDeliveredImageCountMultiFrameAndDedup(t *testing.T) {
	oldStreamingTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 300
	t.Cleanup(func() { constant.StreamingTimeout = oldStreamingTimeout })

	tests := []struct {
		name      string
		frames    []string
		wantCount int
	}{
		{
			name: "multi-frame incremental SVG plus PNG plus thought excluded",
			frames: []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"inlineData":{"mimeType":"image/png","data":"thought1"}}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/svg+xml","data":"svgPayload"}}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"pngPayload"}}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"done"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":50,"totalTokenCount":60}}`,
			},
			wantCount: 2,
		},
		{
			name: "cumulative replay does not double count earlier frame",
			frames: []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/jpeg","data":"layer0"}}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/jpeg","data":"layer0"}},{"inlineData":{"mimeType":"image/png","data":"layer1"}}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/jpeg","data":"layer0"}},{"inlineData":{"mimeType":"image/png","data":"layer1"}},{"inlineData":{"mimeType":"image/png","data":"layer2"}}]},"finishReason":"STOP"}]}`,
			},
			wantCount: 3,
		},
		{
			name: "URI delivery across frames deduplicates repeated fileUri",
			frames: []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://cdn.example/layer1.png"}}]}}]}`,
				`{"candidates":[{"content":{"role":"model","parts":[{"fileData":{"mimeType":"image/png","fileUri":"https://cdn.example/layer1.png"}},{"file_data":{"mime_type":"image/png","file_uri":"https://cdn.example/layer2.png"}}]},"finishReason":"STOP"}]}`,
			},
			wantCount: 2,
		},
		{
			name: "stream with zero images records count 0",
			frames: []string{
				`{"candidates":[{"content":{"role":"model","parts":[{"text":"refused"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":5,"totalTokenCount":15}}`,
			},
			wantCount: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:streamGenerateContent?alt=sse", nil)

			info := &relaycommon.RelayInfo{
				RelayFormat:     types.RelayFormatGemini,
				IsStream:        true,
				OriginModelName: "gemini-nano-banana-3",
				ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
			}

			var sb strings.Builder
			for _, frame := range tt.frames {
				sb.WriteString("data: " + frame + "\n\n")
			}
			resp := &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(sb.String())),
			}

			_, newAPIError := GeminiTextGenerationStreamHandler(c, info, resp)
			require.Nil(t, newAPIError)
			assert.True(t, info.HasDeliveredImageCount)
			assert.Equal(t, tt.wantCount, info.DeliveredImageCount)
		})
	}
}

func TestGeminiLarge64MBPayloadSyncAndStream(t *testing.T) {
	oldStreamingTimeout := constant.StreamingTimeout
	oldMaxBufferMB := constant.StreamScannerMaxBufferMB
	constant.StreamingTimeout = 300
	constant.StreamScannerMaxBufferMB = 0 // verify DefaultMaxScannerBufferSize >= 64MB
	t.Cleanup(func() {
		constant.StreamingTimeout = oldStreamingTimeout
		constant.StreamScannerMaxBufferMB = oldMaxBufferMB
	})

	const payloadBytes = 64 << 20 // 64 MiB base64 payload
	largeB64 := strings.Repeat("A", payloadBytes)
	jsonFrame := `{"candidates":[{"content":{"role":"model","parts":[{"inlineData":{"mimeType":"image/png","data":"` + largeB64 + `"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":100,"totalTokenCount":110}}`

	t.Run("sync generateContent handles 64MB response", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:generateContent", nil)

		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatGemini,
			OriginModelName: "gemini-nano-banana-3",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
		}
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(bytes.NewBufferString(jsonFrame)),
		}

		usage, apiErr := GeminiTextGenerationHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 1, info.DeliveredImageCount)
		assert.GreaterOrEqual(t, rec.Body.Len(), payloadBytes)
	})

	t.Run("streamGenerateContent handles 64MB SSE line without scanner overflow", func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1beta/models/gemini-nano-banana-3:streamGenerateContent?alt=sse", nil)

		info := &relaycommon.RelayInfo{
			RelayFormat:     types.RelayFormatGemini,
			IsStream:        true,
			OriginModelName: "gemini-nano-banana-3",
			ChannelMeta:     &relaycommon.ChannelMeta{UpstreamModelName: "gemini-nano-banana-3"},
		}
		var sseBuf bytes.Buffer
		sseBuf.Grow(len(jsonFrame) + 16)
		sseBuf.WriteString("data: ")
		sseBuf.WriteString(jsonFrame)
		sseBuf.WriteString("\n\n")

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(&sseBuf),
		}

		usage, apiErr := GeminiTextGenerationStreamHandler(c, info, resp)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.Equal(t, 1, info.DeliveredImageCount)
		assert.True(t, info.StreamStatus.IsNormalEnd())
		assert.GreaterOrEqual(t, rec.Body.Len(), payloadBytes)
	})
}
