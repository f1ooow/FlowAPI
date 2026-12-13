package dto

import (
	"testing"

	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeminiChatGenerationConfigPreservesExplicitZeroValuesCamelCase(t *testing.T) {
	raw := []byte(`{
		"contents":[{"role":"user","parts":[{"text":"hello"}]}],
		"generationConfig":{
			"topP":0,
			"topK":0,
			"maxOutputTokens":0,
			"candidateCount":0,
			"seed":0,
			"responseLogprobs":false
		}
	}`)

	var req GeminiChatRequest
	require.NoError(t, kitutil.Unmarshal(raw, &req))

	encoded, err := kitutil.Marshal(req)
	require.NoError(t, err)

	var out map[string]any
	require.NoError(t, kitutil.Unmarshal(encoded, &out))

	generationConfig, ok := out["generationConfig"].(map[string]any)
	require.True(t, ok)

	assert.Contains(t, generationConfig, "topP")
	assert.Contains(t, generationConfig, "topK")
	assert.Contains(t, generationConfig, "maxOutputTokens")
	assert.Contains(t, generationConfig, "candidateCount")
	assert.Contains(t, generationConfig, "seed")
	assert.Contains(t, generationConfig, "responseLogprobs")

	assert.Equal(t, float64(0), generationConfig["topP"])
	assert.Equal(t, float64(0), generationConfig["topK"])
	assert.Equal(t, float64(0), generationConfig["maxOutputTokens"])
	assert.Equal(t, float64(0), generationConfig["candidateCount"])
	assert.Equal(t, float64(0), generationConfig["seed"])
	assert.Equal(t, false, generationConfig["responseLogprobs"])
}

func TestGeminiChatGenerationConfigPreservesExplicitZeroValuesSnakeCase(t *testing.T) {
	raw := []byte(`{
		"contents":[{"role":"user","parts":[{"text":"hello"}]}],
		"generationConfig":{
			"top_p":0,
			"top_k":0,
			"max_output_tokens":0,
			"candidate_count":0,
			"seed":0,
			"response_logprobs":false
		}
	}`)

	var req GeminiChatRequest
	require.NoError(t, kitutil.Unmarshal(raw, &req))

	encoded, err := kitutil.Marshal(req)
	require.NoError(t, err)

	var out map[string]any
	require.NoError(t, kitutil.Unmarshal(encoded, &out))

	generationConfig, ok := out["generationConfig"].(map[string]any)
	require.True(t, ok)

	assert.Contains(t, generationConfig, "topP")
	assert.Contains(t, generationConfig, "topK")
	assert.Contains(t, generationConfig, "maxOutputTokens")
	assert.Contains(t, generationConfig, "candidateCount")
	assert.Contains(t, generationConfig, "seed")
	assert.Contains(t, generationConfig, "responseLogprobs")

	assert.Equal(t, float64(0), generationConfig["topP"])
	assert.Equal(t, float64(0), generationConfig["topK"])
	assert.Equal(t, float64(0), generationConfig["maxOutputTokens"])
	assert.Equal(t, float64(0), generationConfig["candidateCount"])
	assert.Equal(t, float64(0), generationConfig["seed"])
	assert.Equal(t, false, generationConfig["responseLogprobs"])
}

func TestGeminiChatGenerationConfigPreservesImageConfigAndResponseFormat(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "camelCase 8K SVG_LAYERING imageOutputOptions and responseFormat",
			raw: `{
				"contents":[{"role":"user","parts":[{"text":"draw layered icon"}]}],
				"generationConfig":{
					"imageConfig":{
						"imageSize":"8K",
						"aspectRatio":"1:8",
						"task":"SVG_LAYERING",
						"imageOutputOptions":{"mimeType":"image/webp"}
					},
					"responseFormat":{"image":{"delivery":"URI"}}
				}
			}`,
		},
		{
			name: "snake_case image_config and response_format",
			raw: `{
				"contents":[{"role":"user","parts":[{"text":"draw wide banner"}]}],
				"generationConfig":{
					"image_config":{
						"imageSize":"8K",
						"aspectRatio":"8:1",
						"task":"SVG_LAYERING",
						"imageOutputOptions":{"mimeType":"image/png"}
					},
					"response_format":{"image":{"delivery":"URI"}}
				}
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req GeminiChatRequest
			require.NoError(t, kitutil.Unmarshal([]byte(tt.raw), &req))
			require.NotEmpty(t, req.GenerationConfig.ImageConfig)
			require.NotEmpty(t, req.GenerationConfig.ResponseFormat)

			encoded, err := kitutil.Marshal(req)
			require.NoError(t, err)

			var out map[string]any
			require.NoError(t, kitutil.Unmarshal(encoded, &out))
			gc := out["generationConfig"].(map[string]any)
			imgCfg := gc["imageConfig"].(map[string]any)
			assert.Equal(t, "8K", imgCfg["imageSize"])
			assert.Equal(t, "SVG_LAYERING", imgCfg["task"])
			assert.Contains(t, []string{"1:8", "8:1"}, imgCfg["aspectRatio"])
			outOpts := imgCfg["imageOutputOptions"].(map[string]any)
			assert.Contains(t, []string{"image/webp", "image/png"}, outOpts["mimeType"])

			respFmt := gc["responseFormat"].(map[string]any)
			imgDelivery := respFmt["image"].(map[string]any)
			assert.Equal(t, "URI", imgDelivery["delivery"])
		})
	}
}

func TestGeminiPartUnmarshalFileDataCamelAndSnakeCase(t *testing.T) {
	var camel GeminiPart
	require.NoError(t, kitutil.Unmarshal([]byte(`{"fileData":{"mimeType":"image/png","fileUri":"https://cdn.example/a.png"}}`), &camel))
	require.NotNil(t, camel.FileData)
	assert.Equal(t, "image/png", camel.FileData.MimeType)
	assert.Equal(t, "https://cdn.example/a.png", camel.FileData.FileUri)

	var snake GeminiPart
	require.NoError(t, kitutil.Unmarshal([]byte(`{"file_data":{"mime_type":"image/webp","file_uri":"https://cdn.example/b.webp"}}`), &snake))
	require.NotNil(t, snake.FileData)
	assert.Equal(t, "image/webp", snake.FileData.MimeType)
	assert.Equal(t, "https://cdn.example/b.webp", snake.FileData.FileUri)
}
