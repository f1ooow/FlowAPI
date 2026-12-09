package geminichat

import (
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGeminiChatToOpenAIJoinsTextPartsVerbatim(t *testing.T) {
	parts := []dto.GeminiPart{
		{Text: `{"key":`},
		{Text: `"val`},
		{Text: ""},
		{Text: `ue"}`},
		{Text: "\n"},
		{Text: "line2"},
	}

	nonStream := ResponseGeminiChat2OpenAI("chatcmpl-1", 100, &dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Index:   0,
			Content: dto.GeminiChatContent{Role: "model", Parts: parts},
		}},
	})
	require.Len(t, nonStream.Choices, 1)
	assert.Equal(t, "{\"key\":\"value\"}\nline2", nonStream.Choices[0].Message.StringContent())

	stream, _ := StreamResponseGeminiChat2OpenAI(&dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Index:   0,
			Content: dto.GeminiChatContent{Role: "model", Parts: parts},
		}},
	})
	require.Len(t, stream.Choices, 1)
	assert.Equal(t, "{\"key\":\"value\"}\nline2", stream.Choices[0].Delta.GetContentString())
}

func TestGeminiChatToOpenAIMapsContinuationToLength(t *testing.T) {
	reason := "CONTINUATION"
	resp := &dto.GeminiChatResponse{
		Candidates: []dto.GeminiChatCandidate{{
			Index:        0,
			FinishReason: &reason,
			Content:      dto.GeminiChatContent{Role: "model", Parts: []dto.GeminiPart{{Text: "part"}}},
		}},
	}
	nonStream := ResponseGeminiChat2OpenAI("chatcmpl-cont", 100, resp)
	require.Len(t, nonStream.Choices, 1)
	assert.Equal(t, "length", nonStream.Choices[0].FinishReason)

	stream, _ := StreamResponseGeminiChat2OpenAI(resp)
	require.Len(t, stream.Choices, 1)
	require.NotNil(t, stream.Choices[0].FinishReason)
	assert.Equal(t, "length", *stream.Choices[0].FinishReason)
}
