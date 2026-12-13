package dto

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
)

const (
	HappyWanMaxDuration        = 45
	HappyWanRolldekMinDuration = 4
	HappyWanAliMinDuration     = 2
	HappyWanDefaultDuration    = 5

	HappyWanMaxImages     = 50
	HappyWanMaxVideos     = 10
	HappyWanMaxAudios     = 10
	HappyWanMaxTotalMedia = 50
)

type HappyWanTarget string

const (
	HappyWanTargetRolldek HappyWanTarget = "rolldek"
	HappyWanTargetAli     HappyWanTarget = "ali"
)

func IsHappyWanModel(name string) bool {
	return name == "happywan" || name == "happywan-prime"
}

type HappyWanRequest struct {
	Model          string
	Prompt         string
	NegativePrompt string
	Resolution     string // "480P" | "720P" | "1080P"
	Ratio          string // "21:9" | "16:9" | "4:3" | "1:1" | "3:4" | "9:16" | "adaptive"
	Duration       int    // -1 or 2..45 on Ali; 4..45 on RollDek
	PromptExtend   *bool
	Watermark      *bool
	Seed           *int64
	ShotType       string
	Audio          *bool
	Media          []WanMedia
}

type happyWanRawRefImage struct {
	ImageURL string `json:"image_url,omitempty"`
	URL      string `json:"url,omitempty"`
	Role     string `json:"role,omitempty"`
}

type happyWanRawRefVideo struct {
	VideoURL string `json:"video_url,omitempty"`
	URL      string `json:"url,omitempty"`
}

type happyWanRawRefAudio struct {
	AudioURL string `json:"audio_url,omitempty"`
	URL      string `json:"url,omitempty"`
}

type happyWanRawInput struct {
	Prompt         string     `json:"prompt,omitempty"`
	NegativePrompt string     `json:"negative_prompt,omitempty"`
	Media          []WanMedia `json:"media,omitempty"`
}

type happyWanRawParams struct {
	Resolution   string          `json:"resolution,omitempty"`
	Ratio        string          `json:"ratio,omitempty"`
	Duration     json.RawMessage `json:"duration,omitempty"`
	PromptExtend *bool           `json:"prompt_extend,omitempty"`
	Watermark    *bool           `json:"watermark,omitempty"`
	Seed         *int64          `json:"seed,omitempty"`
	ShotType     string          `json:"shot_type,omitempty"`
	Audio        *bool           `json:"audio,omitempty"`
}

type happyWanRawMetadata struct {
	Input      *happyWanRawInput  `json:"input,omitempty"`
	Parameters *happyWanRawParams `json:"parameters,omitempty"`
}

type happyWanRawPayload struct {
	Model           string                `json:"model,omitempty"`
	Prompt          string                `json:"prompt,omitempty"`
	NegativePrompt  string                `json:"negative_prompt,omitempty"`
	Size            string                `json:"size,omitempty"`
	Resolution      string                `json:"resolution,omitempty"`
	AspectRatio     string                `json:"aspect_ratio,omitempty"`
	Ratio           string                `json:"ratio,omitempty"`
	Seconds         json.RawMessage       `json:"seconds,omitempty"`
	Duration        json.RawMessage       `json:"duration,omitempty"`
	PromptExtend    *bool                 `json:"prompt_extend,omitempty"`
	Watermark       *bool                 `json:"watermark,omitempty"`
	Seed            *int64                `json:"seed,omitempty"`
	ShotType        string                `json:"shot_type,omitempty"`
	Audio           *bool                 `json:"audio,omitempty"`
	Image           string                `json:"image,omitempty"`
	Images          []string              `json:"images,omitempty"`
	InputReference  string                `json:"input_reference,omitempty"`
	FirstFrame      string                `json:"first_frame,omitempty"`
	LastFrame       string                `json:"last_frame,omitempty"`
	ReferenceImages []happyWanRawRefImage `json:"reference_images,omitempty"`
	ReferenceVideos []happyWanRawRefVideo `json:"reference_videos,omitempty"`
	ReferenceAudios []happyWanRawRefAudio `json:"reference_audios,omitempty"`
	Input           *happyWanRawInput     `json:"input,omitempty"`
	Parameters      *happyWanRawParams    `json:"parameters,omitempty"`
	Metadata        json.RawMessage       `json:"metadata,omitempty"`
}

func parseFlexibleInt(raw json.RawMessage) (int, bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false, nil
	}
	var intVal int
	if err := common.Unmarshal(raw, &intVal); err == nil {
		return intVal, true, nil
	}
	var strVal string
	if err := common.Unmarshal(raw, &strVal); err == nil {
		strVal = strings.TrimSpace(strVal)
		if strVal == "" {
			return 0, false, nil
		}
		v, err := strconv.Atoi(strVal)
		if err != nil {
			return 0, false, fmt.Errorf("invalid integer value: %q", strVal)
		}
		return v, true, nil
	}
	return 0, false, fmt.Errorf("duration/seconds must be an integer")
}

func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// ParseHappyWanRequest parses both OpenAI/KeliDesign /v1/videos payloads and
// DashScope video-synthesis payloads into a canonical HappyWanRequest.
func ParseHappyWanRequest(data []byte, isDashScope bool) (*HappyWanRequest, error) {
	var raw happyWanRawPayload
	if err := common.Unmarshal(data, &raw); err != nil {
		return nil, err
	}

	var meta happyWanRawMetadata
	if len(raw.Metadata) > 0 && string(raw.Metadata) != "null" {
		_ = common.Unmarshal(raw.Metadata, &meta)
	}

	input := raw.Input
	if input == nil && meta.Input != nil {
		input = meta.Input
	}
	params := raw.Parameters
	if params == nil && meta.Parameters != nil {
		params = meta.Parameters
	}

	req := &HappyWanRequest{
		Model: strings.TrimSpace(raw.Model),
	}

	// Prompt & negative prompt
	var inputPrompt, inputNegPrompt string
	if input != nil {
		inputPrompt = input.Prompt
		inputNegPrompt = input.NegativePrompt
	}
	req.Prompt = firstNonEmptyStr(raw.Prompt, inputPrompt)
	req.NegativePrompt = firstNonEmptyStr(raw.NegativePrompt, inputNegPrompt)

	// Optional controls
	req.PromptExtend = raw.PromptExtend
	if req.PromptExtend == nil && params != nil {
		req.PromptExtend = params.PromptExtend
	}
	req.Watermark = raw.Watermark
	if req.Watermark == nil && params != nil {
		req.Watermark = params.Watermark
	}
	req.Seed = raw.Seed
	if req.Seed == nil && params != nil {
		req.Seed = params.Seed
	}
	req.Audio = raw.Audio
	if req.Audio == nil && params != nil {
		req.Audio = params.Audio
	}
	var paramShotType string
	if params != nil {
		paramShotType = params.ShotType
	}
	req.ShotType = firstNonEmptyStr(raw.ShotType, paramShotType)

	// Resolution: resolution / size / parameters.resolution (default 720P)
	var paramRes string
	if params != nil {
		paramRes = params.Resolution
	}
	resStr := firstNonEmptyStr(raw.Resolution, raw.Size, paramRes)
	if resStr == "" {
		resStr = "720P"
	}
	req.Resolution = strings.ToUpper(resStr)

	// Ratio: aspect_ratio / ratio / parameters.ratio
	var paramRatio string
	if params != nil {
		paramRatio = params.Ratio
	}
	ratioStr := firstNonEmptyStr(raw.AspectRatio, raw.Ratio, paramRatio)
	if ratioStr == "" {
		if isDashScope {
			ratioStr = "adaptive"
		} else {
			ratioStr = "16:9"
		}
	}
	req.Ratio = ratioStr

	// Duration: seconds / duration / parameters.duration
	secVal, hasSec, err := parseFlexibleInt(raw.Seconds)
	if err != nil {
		return nil, fmt.Errorf("invalid seconds: %w", err)
	}
	durVal, hasDur, err := parseFlexibleInt(raw.Duration)
	if err != nil {
		return nil, fmt.Errorf("invalid duration: %w", err)
	}
	var paramDurVal int
	var hasParamDur bool
	if params != nil {
		paramDurVal, hasParamDur, err = parseFlexibleInt(params.Duration)
		if err != nil {
			return nil, fmt.Errorf("invalid parameters.duration: %w", err)
		}
	}
	if hasSec && hasDur && secVal != durVal {
		return nil, fmt.Errorf("conflicting seconds (%d) and duration (%d)", secVal, durVal)
	}
	switch {
	case hasDur:
		req.Duration = durVal
	case hasSec:
		req.Duration = secVal
	case hasParamDur:
		req.Duration = paramDurVal
	default:
		req.Duration = HappyWanDefaultDuration
	}

	// Media assembly: DashScope input.media, RollDek reference_* arrays, and top-level frame shortcuts.
	if input != nil {
		for _, m := range input.Media {
			req.Media = append(req.Media, WanMedia{
				Type: strings.TrimSpace(m.Type),
				URL:  strings.TrimSpace(m.URL),
			})
		}
	}
	for _, img := range raw.ReferenceImages {
		u := firstNonEmptyStr(img.ImageURL, img.URL)
		mediaType := "reference_image"
		switch strings.TrimSpace(img.Role) {
		case "", "reference_image":
			mediaType = "reference_image"
		case "first_frame":
			mediaType = "first_frame"
		case "last_frame":
			mediaType = "last_frame"
		default:
			return nil, fmt.Errorf("invalid reference_images role: %s", img.Role)
		}
		req.Media = append(req.Media, WanMedia{Type: mediaType, URL: u})
	}
	for _, vid := range raw.ReferenceVideos {
		req.Media = append(req.Media, WanMedia{Type: "reference_video", URL: firstNonEmptyStr(vid.VideoURL, vid.URL)})
	}
	for _, aud := range raw.ReferenceAudios {
		req.Media = append(req.Media, WanMedia{Type: "reference_audio", URL: firstNonEmptyStr(aud.AudioURL, aud.URL)})
	}

	hasFirstFrame := false
	hasLastFrame := false
	for _, m := range req.Media {
		if m.Type == "first_frame" {
			hasFirstFrame = true
		} else if m.Type == "last_frame" {
			hasLastFrame = true
		}
	}
	if ff := firstNonEmptyStr(raw.FirstFrame, raw.Image, raw.InputReference); ff != "" && !hasFirstFrame {
		req.Media = append(req.Media, WanMedia{Type: "first_frame", URL: ff})
		hasFirstFrame = true
	}
	if lf := strings.TrimSpace(raw.LastFrame); lf != "" && !hasLastFrame {
		req.Media = append(req.Media, WanMedia{Type: "last_frame", URL: lf})
	}
	for _, imgURL := range raw.Images {
		if trimmed := strings.TrimSpace(imgURL); trimmed != "" {
			req.Media = append(req.Media, WanMedia{Type: "reference_image", URL: trimmed})
		}
	}

	return req, nil
}

func (r *HappyWanRequest) NormalizeAndValidate(target HappyWanTarget) error {
	if !IsHappyWanModel(r.Model) {
		return fmt.Errorf("unsupported HappyWan model: %s", r.Model)
	}
	if strings.TrimSpace(r.Prompt) == "" && len(r.Media) == 0 {
		return fmt.Errorf("prompt or media is required")
	}
	if utf8.RuneCountInString(r.Prompt) > 20000 {
		r.Prompt = string([]rune(r.Prompt)[:20000])
	}

	r.Resolution = strings.ToUpper(strings.TrimSpace(r.Resolution))
	if r.Resolution == "" {
		r.Resolution = "720P"
	}
	if !slices.Contains([]string{"480P", "720P", "1080P"}, r.Resolution) {
		return fmt.Errorf("invalid resolution: %s (must be 480P, 720P, or 1080P)", r.Resolution)
	}

	if !slices.Contains([]string{"21:9", "16:9", "4:3", "1:1", "3:4", "9:16", "adaptive"}, r.Ratio) {
		return fmt.Errorf("invalid aspect_ratio/ratio: %s", r.Ratio)
	}
	if target == HappyWanTargetRolldek && r.Ratio == "adaptive" {
		r.Ratio = "16:9"
	}

	switch target {
	case HappyWanTargetRolldek:
		if r.Duration < HappyWanRolldekMinDuration || r.Duration > HappyWanMaxDuration {
			return fmt.Errorf("duration must be an integer between %d and %d seconds on this channel", HappyWanRolldekMinDuration, HappyWanMaxDuration)
		}
	case HappyWanTargetAli:
		if r.Duration != -1 && (r.Duration < HappyWanAliMinDuration || r.Duration > HappyWanMaxDuration) {
			return fmt.Errorf("duration must be -1 or an integer between %d and %d seconds", HappyWanAliMinDuration, HappyWanMaxDuration)
		}
	default:
		return fmt.Errorf("unsupported HappyWan target: %s", target)
	}

	if r.Seed != nil && (*r.Seed < -1 || *r.Seed > 2147483647) {
		return fmt.Errorf("invalid seed")
	}

	if len(r.Media) > HappyWanMaxTotalMedia {
		return fmt.Errorf("at most %d media inputs are supported", HappyWanMaxTotalMedia)
	}

	counts := map[string]int{}
	for _, m := range r.Media {
		switch m.Type {
		case "first_frame", "last_frame", "reference_image", "reference_video", "reference_audio", "driving_audio":
		default:
			return fmt.Errorf("invalid media type: %s", m.Type)
		}
		counts[m.Type]++

		u, err := url.Parse(m.URL)
		isImage := m.Type == "first_frame" || m.Type == "last_frame" || m.Type == "reference_image"
		isHTTP := err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
		isOSS := err == nil && u.Scheme == "oss" && u.Host != ""
		isDataImage := isImage && strings.HasPrefix(m.URL, "data:image/")

		if m.URL == "" {
			return fmt.Errorf("empty media URL for %s", m.Type)
		}
		switch {
		case m.Type == "reference_video":
			if !isHTTP {
				return fmt.Errorf("reference_video URL must be a valid HTTP(S) URL")
			}
		case target == HappyWanTargetRolldek:
			if !isHTTP && !isDataImage {
				return fmt.Errorf("invalid media URL for %s on RollDek channel", m.Type)
			}
		default: // Ali
			if !isHTTP && !isOSS && !isDataImage {
				return fmt.Errorf("invalid media URL for %s", m.Type)
			}
		}
	}

	if counts["first_frame"] > 1 {
		return fmt.Errorf("at most 1 first_frame is supported")
	}
	if counts["last_frame"] > 1 {
		return fmt.Errorf("at most 1 last_frame is supported")
	}
	if counts["last_frame"] > 0 && counts["first_frame"] == 0 {
		return fmt.Errorf("last_frame requires first_frame")
	}
	if counts["first_frame"]+counts["last_frame"]+counts["reference_image"] > HappyWanMaxImages {
		return fmt.Errorf("at most %d image inputs are supported", HappyWanMaxImages)
	}
	if counts["reference_video"] > HappyWanMaxVideos {
		return fmt.Errorf("at most %d reference_video inputs are supported", HappyWanMaxVideos)
	}
	if counts["reference_audio"]+counts["driving_audio"] > HappyWanMaxAudios {
		return fmt.Errorf("at most %d audio inputs are supported", HappyWanMaxAudios)
	}
	return nil
}

func (r *HappyWanRequest) ResolutionRatio() float64 {
	switch strings.ToUpper(r.Resolution) {
	case "480P":
		return 0.5
	case "1080P":
		return 2.0
	default:
		return 1.0
	}
}

func (r *HappyWanRequest) ReservedOutputSeconds() int {
	if r.Duration == -1 {
		return HappyWanMaxDuration
	}
	return r.Duration
}

func (r *HappyWanRequest) RolldekSize() string {
	return strings.ToLower(r.Resolution)
}

func (r *HappyWanRequest) RolldekReferenceArrays() (images []map[string]any, videos []map[string]any, audios []map[string]any) {
	for _, m := range r.Media {
		switch m.Type {
		case "first_frame", "last_frame":
			images = append(images, map[string]any{
				"image_url": m.URL,
				"role":      m.Type,
			})
		case "reference_image":
			images = append(images, map[string]any{
				"image_url": m.URL,
			})
		case "reference_video":
			videos = append(videos, map[string]any{
				"video_url": m.URL,
			})
		case "reference_audio", "driving_audio":
			audios = append(audios, map[string]any{
				"audio_url": m.URL,
			})
		}
	}
	return images, videos, audios
}
