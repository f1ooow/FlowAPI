package dto

import (
	"testing"

	kitutil "github.com/QuantumNous/new-api/relaykit/relayconvert/kitutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestImageRequestGIFParamsMarshalUnmarshal(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantJSON  string
		wantKeys  map[string]int64
		wantExtra []string
		absent    []string
	}{
		{
			name:      "preserves frame_count and frame_duration_ms and drops unknown extras",
			input:     `{"model":"gpt-image-2.6","prompt":"a waving cat","output_format":"gif","frame_count":6,"frame_duration_ms":200,"unknown_param":"drop-me"}`,
			wantJSON:  `{"frame_count":6,"frame_duration_ms":200,"model":"gpt-image-2.6","output_format":"gif","prompt":"a waving cat"}`,
			wantKeys:  map[string]int64{"frame_count": 6, "frame_duration_ms": 200},
			wantExtra: []string{"unknown_param"},
			absent:    []string{"unknown_param"},
		},
		{
			name:     "preserves explicit zero values for GIF params",
			input:    `{"model":"gpt-image-2.6","prompt":"a waving cat","frame_count":0,"frame_duration_ms":0}`,
			wantJSON: `{"frame_count":0,"frame_duration_ms":0,"model":"gpt-image-2.6","prompt":"a waving cat"}`,
			wantKeys: map[string]int64{"frame_count": 0, "frame_duration_ms": 0},
		},
		{
			name:     "omits GIF params when absent with exact byte output",
			input:    `{"model":"gpt-image-2.6","prompt":"a waving cat","output_format":"png"}`,
			wantJSON: `{"model":"gpt-image-2.6","output_format":"png","prompt":"a waving cat"}`,
			absent:   []string{"frame_count", "frame_duration_ms"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req ImageRequest
			require.NoError(t, kitutil.Unmarshal([]byte(tt.input), &req))

			encoded, err := kitutil.Marshal(req)
			require.NoError(t, err)

			assert.Equal(t, tt.wantJSON, string(encoded))
			for key, want := range tt.wantKeys {
				val := gjson.GetBytes(encoded, key)
				assert.True(t, val.Exists(), key)
				assert.Equal(t, want, val.Int(), key)
				_, inExtra := req.Extra[key]
				assert.False(t, inExtra, "known field %s must not land in Extra", key)
			}
			for _, key := range tt.wantExtra {
				assert.Contains(t, req.Extra, key)
			}
			for _, key := range tt.absent {
				assert.False(t, gjson.GetBytes(encoded, key).Exists(), key)
			}
		})
	}
}
