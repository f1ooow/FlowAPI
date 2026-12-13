package dto

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAndValidateHappyWan2x2Contracts(t *testing.T) {
	t.Run("OpenAI /v1/videos parses all aliases and RollDek arrays", func(t *testing.T) {
		body := `{
			"model": "happywan",
			"prompt": "a cat running",
			"negative_prompt": "blurry",
			"seconds": "10",
			"size": "480p",
			"aspect_ratio": "adaptive",
			"prompt_extend": true,
			"watermark": false,
			"seed": 42,
			"shot_type": "multi",
			"audio": true,
			"reference_images": [
				{"image_url": "https://example.com/first.png", "role": "first_frame"},
				{"url": "https://example.com/last.png", "role": "last_frame"},
				{"url": "https://example.com/ref.png"}
			],
			"reference_videos": [
				{"video_url": "https://example.com/v1.mp4"},
				{"url": "https://example.com/v2.mp4"}
			],
			"reference_audios": [
				{"audio_url": "https://example.com/a1.mp3"},
				{"url": "https://example.com/a2.wav"}
			]
		}`

		reqRolldek, err := ParseHappyWanRequest([]byte(body), false)
		require.NoError(t, err)
		require.NoError(t, reqRolldek.NormalizeAndValidate(HappyWanTargetRolldek))
		assert.Equal(t, "happywan", reqRolldek.Model)
		assert.Equal(t, "480P", reqRolldek.Resolution)
		assert.Equal(t, "480p", reqRolldek.RolldekSize())
		assert.Equal(t, 0.5, reqRolldek.ResolutionRatio())
		assert.Equal(t, "16:9", reqRolldek.Ratio, "adaptive must degrade to 16:9 on RollDek")
		assert.Equal(t, 10, reqRolldek.Duration)
		assert.Equal(t, "blurry", reqRolldek.NegativePrompt)
		assert.Equal(t, "multi", reqRolldek.ShotType)
		assert.Len(t, reqRolldek.Media, 7)

		reqAli, err := ParseHappyWanRequest([]byte(body), false)
		require.NoError(t, err)
		require.NoError(t, reqAli.NormalizeAndValidate(HappyWanTargetAli))
		assert.Equal(t, "adaptive", reqAli.Ratio, "adaptive must be preserved on Ali")
	})

	t.Run("DashScope video-synthesis preserves smart duration -1 on Ali and rejects on RollDek", func(t *testing.T) {
		body := `{
			"model": "happywan-prime",
			"input": {
				"prompt": "cinematic sunset",
				"negative_prompt": "low quality",
				"media": [
					{"type": "first_frame", "url": "https://example.com/f1.png"},
					{"type": "driving_audio", "url": "https://example.com/a1.mp3"}
				]
			},
			"parameters": {
				"resolution": "1080p",
				"ratio": "21:9",
				"duration": -1,
				"shot_type": "single"
			}
		}`

		reqAli, err := ParseHappyWanRequest([]byte(body), true)
		require.NoError(t, err)
		require.NoError(t, reqAli.NormalizeAndValidate(HappyWanTargetAli))
		assert.Equal(t, "1080P", reqAli.Resolution)
		assert.Equal(t, 2.0, reqAli.ResolutionRatio())
		assert.Equal(t, "21:9", reqAli.Ratio)
		assert.Equal(t, -1, reqAli.Duration)
		assert.Equal(t, 45, reqAli.ReservedOutputSeconds())

		reqRolldek, err := ParseHappyWanRequest([]byte(body), true)
		require.NoError(t, err)
		require.Error(t, reqRolldek.NormalizeAndValidate(HappyWanTargetRolldek))
	})

	t.Run("top-level convenience frame fields", func(t *testing.T) {
		body := `{"model":"happywan","prompt":"morph","image":"https://example.com/a.png","last_frame":"https://example.com/b.png","duration":6,"resolution":"720p","ratio":"9:16"}`
		req, err := ParseHappyWanRequest([]byte(body), false)
		require.NoError(t, err)
		require.NoError(t, req.NormalizeAndValidate(HappyWanTargetRolldek))
		assert.Equal(t, "720P", req.Resolution)
		assert.Equal(t, 1.0, req.ResolutionRatio())
		assert.Equal(t, []WanMedia{
			{Type: "first_frame", URL: "https://example.com/a.png"},
			{Type: "last_frame", URL: "https://example.com/b.png"},
		}, req.Media)
	})

	t.Run("duration bounds differ cleanly between RollDek (4-45) and Ali (2-45 or -1)", func(t *testing.T) {
		for _, tc := range []struct {
			duration   int
			okRolldek  bool
			okAli      bool
		}{
			{-2, false, false},
			{-1, false, true},
			{0, false, false},
			{1, false, false},
			{2, false, true},
			{3, false, true},
			{4, true, true},
			{45, true, true},
			{46, false, false},
		} {
			raw := fmt.Sprintf(`{"model":"happywan","prompt":"test","duration":%d}`, tc.duration)
			r1, err := ParseHappyWanRequest([]byte(raw), false)
			require.NoError(t, err)
			if tc.okRolldek {
				assert.NoError(t, r1.NormalizeAndValidate(HappyWanTargetRolldek), "rolldek duration=%d", tc.duration)
			} else {
				assert.Error(t, r1.NormalizeAndValidate(HappyWanTargetRolldek), "rolldek duration=%d", tc.duration)
			}

			r2, err := ParseHappyWanRequest([]byte(raw), false)
			require.NoError(t, err)
			if tc.okAli {
				assert.NoError(t, r2.NormalizeAndValidate(HappyWanTargetAli), "ali duration=%d", tc.duration)
			} else {
				assert.Error(t, r2.NormalizeAndValidate(HappyWanTargetAli), "ali duration=%d", tc.duration)
			}
		}
	})

	t.Run("media limits allow up to 50 mixed items and enforce frame and count rules", func(t *testing.T) {
		req := &HappyWanRequest{
			Model:      "happywan",
			Prompt:     "mixed 50",
			Resolution: "720P",
			Ratio:      "16:9",
			Duration:   5,
			Media: []WanMedia{
				{Type: "first_frame", URL: "https://example.com/first.png"},
				{Type: "last_frame", URL: "https://example.com/last.png"},
			},
		}
		for i := range 38 {
			req.Media = append(req.Media, WanMedia{Type: "reference_image", URL: fmt.Sprintf("https://example.com/img-%d.png", i)})
		}
		for i := range 5 {
			req.Media = append(req.Media, WanMedia{Type: "reference_video", URL: fmt.Sprintf("https://example.com/vid-%d.mp4", i)})
			req.Media = append(req.Media, WanMedia{Type: "reference_audio", URL: fmt.Sprintf("https://example.com/aud-%d.mp3", i)})
		}
		require.Len(t, req.Media, 50)
		require.NoError(t, req.NormalizeAndValidate(HappyWanTargetAli))
		require.NoError(t, req.NormalizeAndValidate(HappyWanTargetRolldek))

		// 51 items must fail.
		req.Media = append(req.Media, WanMedia{Type: "reference_image", URL: "https://example.com/img-extra.png"})
		require.Error(t, req.NormalizeAndValidate(HappyWanTargetAli))

		// last_frame without first_frame must fail.
		noFirst := &HappyWanRequest{
			Model:      "happywan",
			Prompt:     "bad frames",
			Resolution: "720P",
			Ratio:      "16:9",
			Duration:   5,
			Media:      []WanMedia{{Type: "last_frame", URL: "https://example.com/last.png"}},
		}
		require.ErrorContains(t, noFirst.NormalizeAndValidate(HappyWanTargetAli), "last_frame requires first_frame")

		// 11 reference videos must fail.
		tooManyVideos := &HappyWanRequest{Model: "happywan", Prompt: "vids", Resolution: "720P", Ratio: "16:9", Duration: 5}
		for i := range 11 {
			tooManyVideos.Media = append(tooManyVideos.Media, WanMedia{Type: "reference_video", URL: fmt.Sprintf("https://example.com/v%d.mp4", i)})
		}
		require.Error(t, tooManyVideos.NormalizeAndValidate(HappyWanTargetAli))

		// 11 audios must fail.
		tooManyAudios := &HappyWanRequest{Model: "happywan", Prompt: "auds", Resolution: "720P", Ratio: "16:9", Duration: 5}
		for i := range 11 {
			tooManyAudios.Media = append(tooManyAudios.Media, WanMedia{Type: "reference_audio", URL: fmt.Sprintf("https://example.com/a%d.mp3", i)})
		}
		require.Error(t, tooManyAudios.NormalizeAndValidate(HappyWanTargetAli))
	})
}
