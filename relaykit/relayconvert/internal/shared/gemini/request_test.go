package gemini

import (
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert/convmeta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeminiThinkingLevelForEffort(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string
		ok     bool
	}{
		{"gemini-4-argon", "minimal", "low", true},
		{"gemini-4-argon", "high", "high", true},
		{"gemini-4-argon", "xhigh", "high", true},
		{"gemini-4-argon", "max", "high", true},
		{"gemini-4-hydrogen", "minimal", "low", true},
		{"gemini-4-hydrogen", "xhigh", "xhigh", true},
		{"gemini-4-hydrogen", "max", "xhigh", true},
		{"gemini-4-neon", "max", "xhigh", true},
		{"gemini-4-carbon", "max", "high", true},
		{"gemini-3.8-flash", "HIGH", "high", true},
		{"gemini-3.8-flash", "minimal", "minimal", true},
		{"gemini-3.1-pro", "minimal", "low", true},
		{"gemini-3-pro", "medium", "high", true},
		{"gemini-2.5-pro", "high", "", false},
	}
	for _, tt := range tests {
		got, ok := GeminiThinkingLevelForEffort(tt.model, tt.effort)
		assert.Equal(t, tt.ok, ok, "%s/%s", tt.model, tt.effort)
		assert.Equal(t, tt.want, got, "%s/%s", tt.model, tt.effort)
	}
}

func TestApplyThinkingConfigMapsGemini4ReasoningEffort(t *testing.T) {
	req := &dto.GeminiChatRequest{}
	info := &convmeta.Values{
		UpstreamModelName:   "gemini-4-hydrogen",
		ChannelMetaAttached: true,
		Options: &convmeta.Options{
			Gemini: convmeta.GeminiOptions{ThinkingAdapterEnabled: true},
		},
	}
	ApplyThinkingConfig(req, info, dto.GeneralOpenAIRequest{ReasoningEffort: "max"})
	require.NotNil(t, req.GenerationConfig.ThinkingConfig)
	assert.Equal(t, "xhigh", req.GenerationConfig.ThinkingConfig.ThinkingLevel)
	assert.True(t, req.GenerationConfig.ThinkingConfig.IncludeThoughts)
	assert.Equal(t, "xhigh", info.ReasoningEffort)
}

func TestApplyThinkingConfigMapsExplicitEffortWhenAdapterDisabled(t *testing.T) {
	req := &dto.GeminiChatRequest{}
	info := &convmeta.Values{
		UpstreamModelName:   "gemini-4-argon",
		ChannelMetaAttached: true,
		Options: &convmeta.Options{
			Gemini: convmeta.GeminiOptions{ThinkingAdapterEnabled: false},
		},
	}
	ApplyThinkingConfig(req, info, dto.GeneralOpenAIRequest{ReasoningEffort: "minimal"})
	require.NotNil(t, req.GenerationConfig.ThinkingConfig)
	assert.Equal(t, "low", req.GenerationConfig.ThinkingConfig.ThinkingLevel)
	assert.Equal(t, "low", info.ReasoningEffort)

	req2 := &dto.GeminiChatRequest{
		GenerationConfig: dto.GeminiChatGenerationConfig{
			ThinkingConfig: &dto.GeminiThinkingConfig{ThinkingLevel: "HIGH"},
		},
	}
	info2 := &convmeta.Values{
		UpstreamModelName:   "gemini-3.8-flash",
		ChannelMetaAttached: true,
		Options: &convmeta.Options{
			Gemini: convmeta.GeminiOptions{ThinkingAdapterEnabled: false},
		},
	}
	ApplyThinkingConfig(req2, info2)
	assert.Equal(t, "high", info2.ReasoningEffort)
}
