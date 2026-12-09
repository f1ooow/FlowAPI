package claude

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctionParametersToInputSchema_FlattensTopLevelUnions(t *testing.T) {
	t.Run("oneOf merges properties and intersects required", func(t *testing.T) {
		params := map[string]any{
			"description":          "update automation",
			"additionalProperties": false,
			"oneOf": []any{
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":   map[string]any{"type": "string"},
						"mode": map[string]any{"type": "string", "enum": []any{"pause"}},
					},
					"required": []any{"id", "mode"},
				},
				map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":       map[string]any{"type": "string"},
						"mode":     map[string]any{"type": "string", "enum": []any{"resume"}},
						"schedule": map[string]any{"type": "string"},
					},
					"required": []any{"id", "schedule"},
				},
			},
		}

		got := FunctionParametersToInputSchema(params)
		assert.Equal(t, "object", got["type"])
		assert.Equal(t, "update automation", got["description"])
		assert.Equal(t, false, got["additionalProperties"])
		assert.NotContains(t, got, "oneOf")
		assert.Equal(t, []string{"id"}, got["required"])

		props, ok := got["properties"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, map[string]any{"type": "string"}, props["id"])
		assert.Equal(t, map[string]any{"type": "string"}, props["schedule"])
		modeProp, ok := props["mode"].(map[string]any)
		require.True(t, ok)
		assert.Len(t, modeProp["anyOf"], 2)
	})

	t.Run("allOf unions required fields", func(t *testing.T) {
		params := map[string]any{
			"allOf": []any{
				map[string]any{
					"properties": map[string]any{"a": map[string]any{"type": "string"}},
					"required":   []any{"a"},
				},
				map[string]any{
					"properties": map[string]any{"b": map[string]any{"type": "integer"}},
					"required":   []any{"b"},
				},
			},
		}

		got := FunctionParametersToInputSchema(params)
		assert.Equal(t, "object", got["type"])
		assert.NotContains(t, got, "allOf")
		assert.Equal(t, []string{"a", "b"}, got["required"])
	})
}
