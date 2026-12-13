package ali

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func aliTestMP4(millis uint32) []byte {
	box := func(name string, data []byte) []byte {
		b := make([]byte, 8)
		binary.BigEndian.PutUint32(b, uint32(8+len(data)))
		copy(b[4:], name)
		return append(b, data...)
	}
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], 1000)
	binary.BigEndian.PutUint32(mdhd[16:], millis)
	hdlr := make([]byte, 25)
	copy(hdlr[8:], "vide")
	return box("moov", box("trak", box("mdia", append(box("mdhd", mdhd), box("hdlr", hdlr)...))))
}

func TestHappyWanAliDualInboundBaseURLAndSmartDuration(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name            string
		baseURL         string
		wantSubmitURL   string
		wantFetchURL    string
		path            string
		asyncHeader     string
		body            string
		wantModel       string
		wantResolution  string
		wantRatio       string
		wantDuration    int
		wantReservedSec float64
		wantResRatio    float64
		wantDashScope   bool
	}{
		{
			name:            "happywan via /v1/videos routes to standard dashscope URL with adaptive and duration -1",
			baseURL:         "https://dashscope.aliyuncs.com",
			wantSubmitURL:   "https://dashscope.aliyuncs.com/api/v1/services/aigc/video-generation/video-synthesis",
			wantFetchURL:    "https://dashscope.aliyuncs.com/api/v1/tasks/ali_task_1",
			path:            "/v1/videos",
			body:            `{"model":"happywan","prompt":"smart clip","duration":-1,"size":"480p","aspect_ratio":"adaptive","shot_type":"multi","reference_images":[{"image_url":"https://example.com/f.png","role":"first_frame"}]}`,
			wantModel:       "happywan",
			wantResolution:  "480P",
			wantRatio:       "adaptive",
			wantDuration:    -1,
			wantReservedSec: 45,
			wantResRatio:    0.5,
			wantDashScope:   false,
		},
		{
			name:            "happywan-prime via DashScope video-synthesis routes to Bailian workspace maas URL",
			baseURL:         "https://ws-abc123.cn-beijing.maas.aliyuncs.com/",
			wantSubmitURL:   "https://ws-abc123.cn-beijing.maas.aliyuncs.com/api/v1/services/aigc/video-generation/video-synthesis",
			wantFetchURL:    "https://ws-abc123.cn-beijing.maas.aliyuncs.com/api/v1/tasks/ali_task_1",
			path:            dto.WanCreatePath,
			asyncHeader:     "enable",
			body:            `{"model":"happywan-prime","input":{"prompt":"short clip","negative_prompt":"flicker","media":[{"type":"first_frame","url":"https://example.com/a.png"},{"type":"last_frame","url":"https://example.com/b.png"}]},"parameters":{"resolution":"1080P","ratio":"adaptive","duration":2,"prompt_extend":true,"watermark":false,"seed":9,"audio":true}}`,
			wantModel:       "happywan-prime",
			wantResolution:  "1080P",
			wantRatio:       "adaptive",
			wantDuration:    2,
			wantReservedSec: 2,
			wantResRatio:    2.0,
			wantDashScope:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, tt.path, bytes.NewBufferString(tt.body))
			c.Request.Header.Set("Content-Type", "application/json")
			if tt.asyncHeader != "" {
				c.Request.Header.Set("X-DashScope-Async", tt.asyncHeader)
			}

			info := &relaycommon.RelayInfo{
				OriginModelName: tt.wantModel,
				TaskRelayInfo:   &relaycommon.TaskRelayInfo{PublicTaskID: "task_pub_ali"},
				ChannelMeta:     &relaycommon.ChannelMeta{ChannelBaseUrl: tt.baseURL, ApiKey: "ali-key"},
			}
			a := &TaskAdaptor{}
			a.Init(info)

			submitURL, err := a.BuildRequestURL(info)
			require.NoError(t, err)
			assert.Equal(t, tt.wantSubmitURL, submitURL)

			fetchURL, err := a.buildFetchURL(tt.baseURL, "ali_task_1")
			require.NoError(t, err)
			assert.Equal(t, tt.wantFetchURL, fetchURL)

			require.Nil(t, a.ValidateRequestAndSetAction(c, info))
			ratios := a.EstimateBilling(c, info)
			assert.Equal(t, map[string]float64{"seconds": tt.wantReservedSec, "resolution": tt.wantResRatio}, ratios)

			reader, err := a.BuildRequestBody(c, info)
			require.NoError(t, err)
			bodyBytes, err := io.ReadAll(reader)
			require.NoError(t, err)

			var aliReq AliVideoRequest
			require.NoError(t, common.Unmarshal(bodyBytes, &aliReq))
			assert.Equal(t, tt.wantModel, aliReq.Model)
			assert.Equal(t, tt.wantResolution, aliReq.Parameters.Resolution)
			require.NotNil(t, aliReq.Parameters.Ratio)
			assert.Equal(t, tt.wantRatio, *aliReq.Parameters.Ratio)
			assert.Equal(t, tt.wantDuration, aliReq.Parameters.Duration)
			require.NotNil(t, aliReq.Parameters.Watermark)
			assert.False(t, *aliReq.Parameters.Watermark)

			upstreamResp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(`{"request_id":"req-1","output":{"task_id":"ali_task_1","task_status":"PENDING"}}`)),
			}
			upstreamID, _, taskErr := a.DoResponse(c, upstreamResp, info)
			require.Nil(t, taskErr)
			assert.Equal(t, "ali_task_1", upstreamID)

			var clientResp map[string]any
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &clientResp))
			if tt.wantDashScope {
				out := clientResp["output"].(map[string]any)
				assert.Equal(t, "task_pub_ali", out["task_id"])
				assert.Equal(t, "PENDING", out["task_status"])
			} else {
				assert.Equal(t, "task_pub_ali", clientResp["id"])
				assert.Equal(t, "task_pub_ali", clientResp["task_id"])
				assert.Equal(t, "queued", clientResp["status"])
			}
		})
	}
}

func TestHappyWanAliSupports50MediaAndParsesUsageDuration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fetchSetting := system_setting.GetFetchSetting()
	original := *fetchSetting
	t.Cleanup(func() { *fetchSetting = original })
	fetchSetting.EnableSSRFProtection = false

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(aliTestMP4(6100)) // ceil(6.1) = 7s
	}))
	t.Cleanup(server.Close)

	// Build 50 mixed media items: first_frame + last_frame + 46 reference_image + 2 identical reference_video
	media := []dto.WanMedia{
		{Type: "first_frame", URL: "https://example.com/first.png"},
		{Type: "last_frame", URL: "https://example.com/last.png"},
		{Type: "reference_video", URL: server.URL + "/clip.mp4"},
		{Type: "reference_video", URL: server.URL + "/clip.mp4"},
	}
	for i := range 46 {
		media = append(media, dto.WanMedia{Type: "reference_image", URL: fmt.Sprintf("https://example.com/ref-%d.png", i)})
	}
	payload, err := common.Marshal(map[string]any{
		"model":      "happywan",
		"input":      map[string]any{"prompt": "50 items", "media": media},
		"parameters": map[string]any{"resolution": "720P", "duration": -1},
	})
	require.NoError(t, err)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, dto.WanCreatePath, bytes.NewReader(payload))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("X-DashScope-Async", "enable")

	info := &relaycommon.RelayInfo{
		OriginModelName: "happywan",
		TaskRelayInfo:   &relaycommon.TaskRelayInfo{},
		ChannelMeta:     &relaycommon.ChannelMeta{ChannelBaseUrl: "https://dashscope.aliyuncs.com"},
	}
	a := &TaskAdaptor{}
	a.Init(info)
	require.Nil(t, a.ValidateRequestAndSetAction(c, info))
	assert.Equal(t, 7.0, c.GetFloat64(relaycommon.TaskInputVideoSecondsKey))
	// smart duration -1 reserves 45s output + 7s deduped ref video = 52s at 720P (1.0x)
	assert.Equal(t, map[string]float64{"seconds": 52, "resolution": 1.0}, a.EstimateBilling(c, info))

	// ParseTaskResult extracts output_video_duration or duration from Bailian usage.
	res1, err := a.ParseTaskResult([]byte(`{"output":{"task_id":"t1","task_status":"SUCCEEDED","video_url":"https://dashscope-result.oss.aliyuncs.com/out.mp4?sig=1"},"usage":{"output_video_duration":12,"video_count":1}}`))
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSuccess, res1.Status)
	assert.Equal(t, 12.0, res1.OutputVideoDuration)
	assert.Equal(t, "https://dashscope-result.oss.aliyuncs.com/out.mp4?sig=1", res1.Url)

	res2, err := a.ParseTaskResult([]byte(`{"output":{"task_id":"t2","task_status":"SUCCEEDED","video_url":"https://dashscope-result.oss.aliyuncs.com/out2.mp4"},"usage":{"duration":9,"video_count":1}}`))
	require.NoError(t, err)
	assert.Equal(t, 9.0, res2.OutputVideoDuration)
}
