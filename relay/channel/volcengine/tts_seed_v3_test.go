package volcengine

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func convertSeedTTSV3PayloadMap(t *testing.T, request dto.AudioRequest) map[string]any {
	t.Helper()
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "doubao-tts-2.0"},
	}
	reader, err := convertSeedTTSV3AudioRequest(ctx, info, request)
	require.NoError(t, err)
	raw, err := io.ReadAll(reader)
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, common.Unmarshal(raw, &decoded))
	return decoded
}

func TestConvertSeedTTSV3AudioRequest_DefaultBackwardCompatible(t *testing.T) {
	t.Run("no optional params omits new fields", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:          "你好，世界",
			Voice:          "zh_female_zhixingnv_uranus_bigtts",
			ResponseFormat: "mp3",
		})

		reqParams, ok := payload["req_params"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "你好，世界", reqParams["text"])
		assert.Equal(t, "seed-tts-2.0-standard", reqParams["model"])
		assert.Equal(t, "zh_female_zhixingnv_uranus_bigtts", reqParams["speaker"])
		assert.NotContains(t, reqParams, "additions")

		audioParams, ok := reqParams["audio_params"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, map[string]any{
			"format":          "mp3",
			"sample_rate":     float64(24000),
			"enable_subtitle": false,
		}, audioParams)
	})

	t.Run("subtitle metadata only preserves minimal payload", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:          "字幕测试",
			Voice:          "zh_female_zhixingnv_uranus_bigtts",
			ResponseFormat: "mp3",
			Metadata:       json.RawMessage(`{"subtitle_enable":true,"subtitle_type":"sentence"}`),
		})

		reqParams, ok := payload["req_params"].(map[string]any)
		require.True(t, ok)
		assert.NotContains(t, reqParams, "additions")

		audioParams, ok := reqParams["audio_params"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, map[string]any{
			"format":          "mp3",
			"sample_rate":     float64(24000),
			"enable_subtitle": true,
		}, audioParams)
	})
}

func TestConvertSeedTTSV3AudioRequest_SpeedAndSpeechRate(t *testing.T) {
	floatPtr := func(v float64) *float64 { return &v }

	tests := []struct {
		name           string
		speed          *float64
		metadata       string
		wantPresent    bool
		wantSpeechRate int
	}{
		{
			name:           "speed 0.5x maps to -50",
			speed:          floatPtr(0.5),
			wantPresent:    true,
			wantSpeechRate: -50,
		},
		{
			name:           "speed 1.0x maps to explicit 0",
			speed:          floatPtr(1.0),
			wantPresent:    true,
			wantSpeechRate: 0,
		},
		{
			name:           "speed 1.08x maps to 8",
			speed:          floatPtr(1.08),
			wantPresent:    true,
			wantSpeechRate: 8,
		},
		{
			name:           "speed 2.0x maps to 100",
			speed:          floatPtr(2.0),
			wantPresent:    true,
			wantSpeechRate: 100,
		},
		{
			name:           "speed below 0.5x clamps to -50",
			speed:          floatPtr(0.2),
			wantPresent:    true,
			wantSpeechRate: -50,
		},
		{
			name:           "speed above 2.0x clamps to 100",
			speed:          floatPtr(3.5),
			wantPresent:    true,
			wantSpeechRate: 100,
		},
		{
			name:           "huge speed clamps safely without overflow",
			speed:          floatPtr(1e30),
			wantPresent:    true,
			wantSpeechRate: 100,
		},
		{
			name:        "speed zero is omitted",
			speed:       floatPtr(0),
			wantPresent: false,
		},
		{
			name:        "negative speed is omitted",
			speed:       floatPtr(-1.0),
			wantPresent: false,
		},
		{
			name:        "NaN speed is omitted",
			speed:       floatPtr(math.NaN()),
			wantPresent: false,
		},
		{
			name:        "positive Inf speed is omitted",
			speed:       floatPtr(math.Inf(1)),
			wantPresent: false,
		},
		{
			name:           "metadata speech_rate passes through directly",
			metadata:       `{"speech_rate":25}`,
			wantPresent:    true,
			wantSpeechRate: 25,
		},
		{
			name:           "metadata speech_rate clamps lower bound",
			metadata:       `{"speech_rate":-80}`,
			wantPresent:    true,
			wantSpeechRate: -50,
		},
		{
			name:           "metadata speech_rate clamps upper bound",
			metadata:       `{"speech_rate":180}`,
			wantPresent:    true,
			wantSpeechRate: 100,
		},
		{
			name:           "explicit metadata speech_rate 0 takes precedence over request speed",
			speed:          floatPtr(1.5),
			metadata:       `{"speech_rate":0}`,
			wantPresent:    true,
			wantSpeechRate: 0,
		},
		{
			name:           "metadata speech_rate takes precedence over request speed",
			speed:          floatPtr(1.08),
			metadata:       `{"speech_rate":-20}`,
			wantPresent:    true,
			wantSpeechRate: -20,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := dto.AudioRequest{
				Input:          "语速测试",
				Voice:          "zh_female_zhixingnv_uranus_bigtts",
				ResponseFormat: "mp3",
				Speed:          tc.speed,
			}
			if tc.metadata != "" {
				req.Metadata = json.RawMessage(tc.metadata)
			}

			payload := convertSeedTTSV3PayloadMap(t, req)
			audioParams, ok := payload["req_params"].(map[string]any)["audio_params"].(map[string]any)
			require.True(t, ok)

			if !tc.wantPresent {
				assert.NotContains(t, audioParams, "speech_rate")
				return
			}
			require.Contains(t, audioParams, "speech_rate")
			assert.Equal(t, float64(tc.wantSpeechRate), audioParams["speech_rate"])
		})
	}
}

func TestConvertSeedTTSV3AudioRequest_MetadataAudioParams(t *testing.T) {
	t.Run("valid contract audio params are preserved including explicit zero", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:          "情感与采样率测试",
			Voice:          "zh_female_zhixingnv_uranus_bigtts",
			ResponseFormat: "mp3",
			Metadata:       json.RawMessage(`{"loudness_rate":0,"emotion":"  neutral  ","emotion_scale":4,"sample_rate":48000}`),
		})

		audioParams, ok := payload["req_params"].(map[string]any)["audio_params"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, float64(48000), audioParams["sample_rate"])
		assert.Equal(t, float64(0), audioParams["loudness_rate"])
		assert.Equal(t, "neutral", audioParams["emotion"])
		assert.Equal(t, float64(4), audioParams["emotion_scale"])
	})

	t.Run("loudness_rate clamps to [-50, 100]", func(t *testing.T) {
		low := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:    "低音量",
			Voice:    "zh_female_zhixingnv_uranus_bigtts",
			Metadata: json.RawMessage(`{"loudness_rate":-99}`),
		})
		assert.Equal(t, float64(-50), low["req_params"].(map[string]any)["audio_params"].(map[string]any)["loudness_rate"])

		high := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:    "高音量",
			Voice:    "zh_female_zhixingnv_uranus_bigtts",
			Metadata: json.RawMessage(`{"loudness_rate":200}`),
		})
		assert.Equal(t, float64(100), high["req_params"].(map[string]any)["audio_params"].(map[string]any)["loudness_rate"])
	})

	t.Run("emotion_scale rounds and clamps positive values and omits non-positive", func(t *testing.T) {
		cases := []struct {
			name        string
			metadata    string
			wantPresent bool
			wantVal     int
		}{
			{name: "min bound 1", metadata: `{"emotion":"happy","emotion_scale":1}`, wantPresent: true, wantVal: 1},
			{name: "max bound 5", metadata: `{"emotion":"happy","emotion_scale":5}`, wantPresent: true, wantVal: 5},
			{name: "fractional rounds to int", metadata: `{"emotion":"happy","emotion_scale":3.6}`, wantPresent: true, wantVal: 4},
			{name: "positive below 1 clamps to 1", metadata: `{"emotion":"happy","emotion_scale":0.4}`, wantPresent: true, wantVal: 1},
			{name: "above 5 clamps to 5", metadata: `{"emotion":"happy","emotion_scale":9.9}`, wantPresent: true, wantVal: 5},
			{name: "zero omitted", metadata: `{"emotion":"happy","emotion_scale":0}`, wantPresent: false},
			{name: "negative omitted", metadata: `{"emotion":"happy","emotion_scale":-2}`, wantPresent: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
					Input:    "情绪强度",
					Voice:    "zh_female_zhixingnv_uranus_bigtts",
					Metadata: json.RawMessage(tc.metadata),
				})
				audioParams := payload["req_params"].(map[string]any)["audio_params"].(map[string]any)
				if !tc.wantPresent {
					assert.NotContains(t, audioParams, "emotion_scale")
					return
				}
				assert.Equal(t, float64(tc.wantVal), audioParams["emotion_scale"])
			})
		}
	})

	t.Run("whitespace emotion is omitted", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:    "空情绪",
			Voice:    "zh_female_zhixingnv_uranus_bigtts",
			Metadata: json.RawMessage(`{"emotion":"   "}`),
		})
		audioParams := payload["req_params"].(map[string]any)["audio_params"].(map[string]any)
		assert.NotContains(t, audioParams, "emotion")
	})

	t.Run("sample_rate accepts V3 allowlist and falls back to 24000 on invalid values", func(t *testing.T) {
		validRates := []int{8000, 16000, 22050, 24000, 32000, 44100, 48000}
		for _, sr := range validRates {
			payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
				Input:    "采样率测试",
				Voice:    "zh_female_zhixingnv_uranus_bigtts",
				Metadata: json.RawMessage(`{"sample_rate":` + strconv.Itoa(sr) + `}`),
			})
			assert.Equal(t, float64(sr), payload["req_params"].(map[string]any)["audio_params"].(map[string]any)["sample_rate"])
		}

		invalidRates := []int{-16000, 0, 12345, 96000}
		for _, sr := range invalidRates {
			payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
				Input:    "非法采样率",
				Voice:    "zh_female_zhixingnv_uranus_bigtts",
				Metadata: json.RawMessage(`{"sample_rate":` + strconv.Itoa(sr) + `}`),
			})
			assert.Equal(t, float64(24000), payload["req_params"].(map[string]any)["audio_params"].(map[string]any)["sample_rate"])
		}
	})
}

func TestConvertSeedTTSV3AudioRequest_AdditionsAndInstructions(t *testing.T) {
	t.Run("instructions serializes as JSON string additions with context_texts", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:        "古希腊雕塑的历史。",
			Voice:        "zh_female_zhixingnv_uranus_bigtts",
			Instructions: "  请用自然连贯的讲述语气表达，句间停顿自然紧凑  ",
		})

		reqParams := payload["req_params"].(map[string]any)
		additionsRaw, ok := reqParams["additions"].(string)
		require.True(t, ok, "req_params.additions must be a JSON string")

		var additions map[string]any
		require.NoError(t, common.Unmarshal([]byte(additionsRaw), &additions))
		assert.Equal(t, map[string]any{
			"context_texts": []any{"请用自然连贯的讲述语气表达，句间停顿自然紧凑"},
		}, additions)
	})

	t.Run("full additions metadata preserves explicit zero and false", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:        "完整参数测试。",
			Voice:        "zh_female_zhixingnv_uranus_bigtts",
			Instructions: "语气平稳自然",
			Metadata: json.RawMessage(`{
				"silence_duration": 0,
				"explicit_language": " zh-cn ",
				"disable_markdown_filter": false
			}`),
		})

		additionsRaw, ok := payload["req_params"].(map[string]any)["additions"].(string)
		require.True(t, ok)

		var additions map[string]any
		require.NoError(t, common.Unmarshal([]byte(additionsRaw), &additions))
		assert.Equal(t, map[string]any{
			"context_texts":           []any{"语气平稳自然"},
			"silence_duration":        float64(0),
			"explicit_language":       "zh-cn",
			"disable_markdown_filter": false,
		}, additions)
	})

	t.Run("silence_duration clamps to [0, 30000] and disable_markdown_filter true passes through", func(t *testing.T) {
		lowPayload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:    "静音下界",
			Voice:    "zh_female_zhixingnv_uranus_bigtts",
			Metadata: json.RawMessage(`{"silence_duration":-500,"disable_markdown_filter":true}`),
		})
		lowAdditionsRaw, ok := lowPayload["req_params"].(map[string]any)["additions"].(string)
		require.True(t, ok)
		var lowAdditions map[string]any
		require.NoError(t, common.Unmarshal([]byte(lowAdditionsRaw), &lowAdditions))
		assert.Equal(t, float64(0), lowAdditions["silence_duration"])
		assert.Equal(t, true, lowAdditions["disable_markdown_filter"])

		highPayload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:    "静音上界",
			Voice:    "zh_female_zhixingnv_uranus_bigtts",
			Metadata: json.RawMessage(`{"silence_duration":60000}`),
		})
		highAdditionsRaw, ok := highPayload["req_params"].(map[string]any)["additions"].(string)
		require.True(t, ok)
		var highAdditions map[string]any
		require.NoError(t, common.Unmarshal([]byte(highAdditionsRaw), &highAdditions))
		assert.Equal(t, float64(30000), highAdditions["silence_duration"])
	})

	t.Run("metadata context_texts takes precedence over request instructions", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:        "优先级测试",
			Voice:        "zh_female_zhixingnv_uranus_bigtts",
			Instructions: "来自 instructions 的指令",
			Metadata:     json.RawMessage(`{"context_texts":["  来自 metadata 的优先指令  ","  ","第二条补充"]}`),
		})

		additionsRaw, ok := payload["req_params"].(map[string]any)["additions"].(string)
		require.True(t, ok)

		var additions map[string]any
		require.NoError(t, common.Unmarshal([]byte(additionsRaw), &additions))
		assert.Equal(t, []any{"来自 metadata 的优先指令", "第二条补充"}, additions["context_texts"])
	})

	t.Run("blank metadata context_texts falls back to request instructions", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:        "回退测试",
			Voice:        "zh_female_zhixingnv_uranus_bigtts",
			Instructions: "回退使用 instructions",
			Metadata:     json.RawMessage(`{"context_texts":["","   "]}`),
		})

		additionsRaw, ok := payload["req_params"].(map[string]any)["additions"].(string)
		require.True(t, ok)

		var additions map[string]any
		require.NoError(t, common.Unmarshal([]byte(additionsRaw), &additions))
		assert.Equal(t, []any{"回退使用 instructions"}, additions["context_texts"])
	})

	t.Run("all empty or whitespace additions omits additions field", func(t *testing.T) {
		payload := convertSeedTTSV3PayloadMap(t, dto.AudioRequest{
			Input:        "无附加参数",
			Voice:        "zh_female_zhixingnv_uranus_bigtts",
			Instructions: "   ",
			Metadata:     json.RawMessage(`{"explicit_language":"  ","context_texts":["","  "]}`),
		})

		reqParams := payload["req_params"].(map[string]any)
		assert.NotContains(t, reqParams, "additions")
	})
}

func TestHandleSeedTTSV3Response_SubtitleSentencesAndWords(t *testing.T) {
	chunk1 := base64.StdEncoding.EncodeToString([]byte("abc"))
	chunk2 := base64.StdEncoding.EncodeToString([]byte("def"))

	t.Run("preserves sentences and emits deduplicated bounded words", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"code":0,"message":"","data":"` + chunk1 + `"}`,
			`{"code":0,"message":"","data":null,"sentence":{"text":"有一阵风。","words":[{"word":"有一阵","startTime":0.0,"endTime":0.42},{"word":"风。","startTime":0.42,"endTime":0.68}]}}`,
			// Duplicate sentence event should deduplicate both sentence and words.
			`{"code":0,"message":"","data":null,"sentence":{"text":"有一阵风。","words":[{"word":"有一阵","startTime":0.0,"endTime":0.42},{"word":"风。","startTime":0.42,"endTime":0.68}]}}`,
			`{"code":0,"message":"","data":"` + chunk2 + `"}`,
			// Second sentence includes repeated text at new timestamp plus invalid words that must be filtered.
			`{"code":0,"message":"","data":null,"sentence":{"text":"风又来了。","words":[` +
				`{"word":"风","startTime":1.005,"endTime":1.205},` +
				`{"word":"   ","startTime":1.205,"endTime":1.25},` +
				`{"word":"负起点","startTime":-0.1,"endTime":1.3},` +
				`{"word":"倒置","startTime":1.5,"endTime":1.4},` +
				`{"word":"零时长","startTime":1.5,"endTime":1.5},` +
				`{"word":"亚毫秒退化","startTime":1.5001,"endTime":1.5002},` +
				`{"word":"超上限","startTime":1.6,"endTime":3601.0},` +
				`{"word":"又","startTime":1.205,"endTime":1.405},` +
				`{"word":"风","startTime":1.405,"endTime":1.655}` +
				`]}}`,
			`{"code":20000000,"message":"ok","data":null}`,
		}, "\n")

		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set(contextKeySeedTTSV3SubtitleEnabled, true)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"X-Tt-Logid": []string{"trace-seed-v3-1"}},
			Body:       io.NopCloser(strings.NewReader(stream)),
		}
		info := &relaycommon.RelayInfo{}

		_, apiErr := handleSeedTTSV3Response(ctx, resp, info, "mp3")
		require.Nil(t, apiErr)
		assert.Equal(t, http.StatusOK, recorder.Code)

		type wireSubtitleItem struct {
			Text      string `json:"text"`
			StartTime int    `json:"start_time"`
			EndTime   int    `json:"end_time"`
		}
		var envelope struct {
			Audio    string `json:"audio"`
			TraceID  string `json:"trace_id"`
			Subtitle *struct {
				Sentences []wireSubtitleItem `json:"sentences"`
				Words     []wireSubtitleItem `json:"words"`
			} `json:"subtitle"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &envelope))
		assert.Equal(t, hex.EncodeToString([]byte("abcdef")), envelope.Audio)
		assert.Equal(t, "trace-seed-v3-1", envelope.TraceID)
		require.NotNil(t, envelope.Subtitle)
		assert.Equal(t, []wireSubtitleItem{
			{Text: "有一阵风。", StartTime: 0, EndTime: 680},
			{Text: "风又来了。", StartTime: 1005, EndTime: 1655},
		}, envelope.Subtitle.Sentences)
		assert.Equal(t, []wireSubtitleItem{
			{Text: "有一阵", StartTime: 0, EndTime: 420},
			{Text: "风。", StartTime: 420, EndTime: 680},
			{Text: "风", StartTime: 1005, EndTime: 1205},
			{Text: "又", StartTime: 1205, EndTime: 1405},
			{Text: "风", StartTime: 1405, EndTime: 1655},
		}, envelope.Subtitle.Words)
	})

	t.Run("omits subtitle words key when upstream has no valid word timestamps", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"code":0,"message":"","data":"` + chunk1 + `"}`,
			`{"code":0,"message":"","data":null,"sentence":{"text":"无词级时间","words":[]}}`,
			`{"code":20000000,"message":"ok","data":null}`,
		}, "\n")

		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set(contextKeySeedTTSV3SubtitleEnabled, true)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"X-Tt-Logid": []string{"trace-no-words"}},
			Body:       io.NopCloser(strings.NewReader(stream)),
		}

		_, apiErr := handleSeedTTSV3Response(ctx, resp, &relaycommon.RelayInfo{}, "mp3")
		require.Nil(t, apiErr)

		var raw map[string]any
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &raw))
		subtitle, ok := raw["subtitle"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, []any{}, subtitle["sentences"])
		assert.NotContains(t, subtitle, "words")
	})

	t.Run("non-subtitle mode returns binary audio unchanged", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"code":0,"message":"","data":"` + chunk1 + `"}`,
			`{"code":0,"message":"","data":"` + chunk2 + `"}`,
			`{"code":20000000,"message":"ok","data":null}`,
		}, "\n")

		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Set(contextKeySeedTTSV3SubtitleEnabled, false)

		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(stream)),
		}

		_, apiErr := handleSeedTTSV3Response(ctx, resp, &relaycommon.RelayInfo{}, "mp3")
		require.Nil(t, apiErr)
		assert.Equal(t, "audio/mpeg", recorder.Header().Get("Content-Type"))
		assert.Equal(t, "abcdef", recorder.Body.String())
	})
}
