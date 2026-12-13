package sora

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaykitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHappyWanRolldekDualInboundAndWireFormat(t *testing.T) {
	gin.SetMode(gin.TestMode)

	tests := []struct {
		name            string
		model           string
		path            string
		asyncHeader     string
		body            string
		wantSize        string
		wantAspectRatio string
		wantSeconds     string
		wantResRatio    float64
		wantDashScope   bool
	}{
		{
			name:            "happywan via /v1/videos keeps model name without suffix and degrades adaptive",
			model:           "happywan",
			path:            "/v1/videos",
			body:            `{"model":"happywan","prompt":"a sunset","seconds":"6","size":"720P","aspect_ratio":"adaptive","reference_images":[{"image_url":"https://example.com/f.png","role":"first_frame"},{"url":"https://example.com/r.png"}],"reference_audios":[{"audio_url":"https://example.com/a.mp3"}]}`,
			wantSize:        "720p",
			wantAspectRatio: "16:9",
			wantSeconds:     "6",
			wantResRatio:    1.0,
			wantDashScope:   false,
		},
		{
			name:            "happywan-prime via DashScope video-synthesis converts to RollDek /v1/videos",
			model:           "happywan-prime",
			path:            dto.WanCreatePath,
			asyncHeader:     "enable",
			body:            `{"model":"happywan-prime","input":{"prompt":"ocean waves","negative_prompt":"noise","media":[{"type":"first_frame","url":"https://example.com/f1.png"},{"type":"last_frame","url":"https://example.com/f2.png"}]},"parameters":{"resolution":"1080P","ratio":"21:9","duration":12,"shot_type":"multi","seed":7}}`,
			wantSize:        "1080p",
			wantAspectRatio: "21:9",
			wantSeconds:     "12",
			wantResRatio:    2.0,
			wantDashScope:   true,
		},
		{
			name:            "happywan 480p defaults seconds to 5 and ratio to 16:9",
			model:           "happywan",
			path:            "/v1/videos",
			body:            `{"model":"happywan","prompt":"forest","resolution":"480p"}`,
			wantSize:        "480p",
			wantAspectRatio: "16:9",
			wantSeconds:     "5",
			wantResRatio:    0.5,
			wantDashScope:   false,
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
				OriginModelName: tt.model,
				TaskRelayInfo:   &relaycommon.TaskRelayInfo{PublicTaskID: "task_pub_123"},
				ChannelMeta: &relaycommon.ChannelMeta{
					ChannelBaseUrl:       "https://rolldek.example",
					ChannelOtherSettings: relaykitdto.ChannelOtherSettings{VideoProtocol: dto.WanProtocolRolldek},
				},
			}
			a := &TaskAdaptor{}
			a.Init(info)

			require.Nil(t, a.ValidateRequestAndSetAction(c, info))
			ratios := a.EstimateBilling(c, info)
			assert.Equal(t, tt.wantResRatio, ratios["resolution"])

			reader, err := a.BuildRequestBody(c, info)
			require.NoError(t, err)
			outBytes, err := io.ReadAll(reader)
			require.NoError(t, err)

			var wire map[string]any
			require.NoError(t, common.Unmarshal(outBytes, &wire))
			assert.Equal(t, tt.model, wire["model"], "HappyWan must never append -720p suffix on RollDek")
			assert.Equal(t, tt.wantSize, wire["size"])
			assert.Equal(t, tt.wantAspectRatio, wire["aspect_ratio"])
			assert.Equal(t, tt.wantSeconds, wire["seconds"])
			assert.Equal(t, false, wire["watermark"])

			upstreamResp := &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(bytes.NewBufferString(`{"id":"up_task_99","object":"video","model":"` + tt.model + `","status":"queued","progress":0,"created_at":1797171334}`)),
			}
			upstreamID, _, taskErr := a.DoResponse(c, upstreamResp, info)
			require.Nil(t, taskErr)
			assert.Equal(t, "up_task_99", upstreamID)

			var clientResp map[string]any
			require.NoError(t, common.Unmarshal(rec.Body.Bytes(), &clientResp))
			if tt.wantDashScope {
				out := clientResp["output"].(map[string]any)
				assert.Equal(t, "task_pub_123", out["task_id"])
				assert.Equal(t, "PENDING", out["task_status"])
			} else {
				assert.Equal(t, "task_pub_123", clientResp["id"])
				assert.Equal(t, "task_pub_123", clientResp["task_id"])
				assert.Equal(t, "video", clientResp["object"])
				assert.Equal(t, tt.model, clientResp["model"])
				assert.Equal(t, "queued", clientResp["status"])
			}
		})
	}
}

func TestHappyWanRolldekRejectsOutOfRangeDurationBeforeUpstream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, body := range []string{
		`{"model":"happywan","prompt":"too short","seconds":"2"}`,
		`{"model":"happywan","prompt":"smart duration","duration":-1}`,
		`{"model":"happywan-prime","prompt":"too long","duration":46}`,
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewBufferString(body))
		c.Request.Header.Set("Content-Type", "application/json")
		info := &relaycommon.RelayInfo{
			OriginModelName: "happywan",
			TaskRelayInfo:   &relaycommon.TaskRelayInfo{},
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelOtherSettings: relaykitdto.ChannelOtherSettings{VideoProtocol: dto.WanProtocolRolldek},
			},
		}
		a := &TaskAdaptor{}
		a.Init(info)
		taskErr := a.ValidateRequestAndSetAction(c, info)
		require.NotNil(t, taskErr, "body=%s", body)
		assert.Equal(t, http.StatusBadRequest, taskErr.StatusCode)
	}
}

func TestHappyWanRolldekDedupesReferenceVideosAndParsesTerminalPayload(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fetchSetting := system_setting.GetFetchSetting()
	original := *fetchSetting
	t.Cleanup(func() { *fetchSetting = original })
	fetchSetting.EnableSSRFProtection = false

	var hits sync.Map
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counter, _ := hits.LoadOrStore(r.URL.Path, new(atomic.Int32))
		counter.(*atomic.Int32).Add(1)
		millis := map[string]uint32{"/v1.mp4": 4200, "/v2.mp4": 3001}[r.URL.Path]
		_, _ = w.Write(wanTestMP4(millis))
	}))
	t.Cleanup(server.Close)

	body := `{
		"model":"happywan-prime",
		"prompt":"mix clips",
		"seconds":"5",
		"size":"1080p",
		"reference_images":[{"image_url":"https://example.com/img.png"}],
		"reference_videos":[
			{"video_url":"` + server.URL + `/v1.mp4"},
			{"video_url":"` + server.URL + `/v1.mp4"},
			{"video_url":"` + server.URL + `/v2.mp4"}
		],
		"reference_audios":[{"audio_url":"https://example.com/a.mp3"}]
	}`
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	info := &relaycommon.RelayInfo{
		OriginModelName: "happywan-prime",
		TaskRelayInfo:   &relaycommon.TaskRelayInfo{},
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelOtherSettings: relaykitdto.ChannelOtherSettings{VideoProtocol: dto.WanProtocolRolldek},
		},
	}
	a := &TaskAdaptor{}
	a.Init(info)
	require.Nil(t, a.ValidateRequestAndSetAction(c, info))

	// ceil(4.2)=5 + ceil(3.001)=4 => 9s ref video; 5s output + 9s ref = 14s total; 1080p => 2.0x
	assert.Equal(t, 9.0, c.GetFloat64(relaycommon.TaskInputVideoSecondsKey))
	assert.Equal(t, map[string]float64{"seconds": 14, "resolution": 2.0}, a.EstimateBilling(c, info))
	v1Hits, _ := hits.Load("/v1.mp4")
	v2Hits, _ := hits.Load("/v2.mp4")
	assert.Equal(t, int32(1), v1Hits.(*atomic.Int32).Load(), "identical URL must be probed once")
	assert.Equal(t, int32(1), v2Hits.(*atomic.Int32).Load())

	// Parse real RollDek terminal response shape with url, result_url, metadata.url, metadata.video_url.
	terminal := []byte(`{
		"id":"task_up_1",
		"task_id":"task_up_1",
		"object":"video",
		"model":"happywan-prime",
		"status":"completed",
		"progress":100,
		"created_at":1797171334,
		"completed_at":1797171544,
		"url":"https://routek.ai/v1/tasks/task_up_1/artifacts/video/content?access=tok",
		"result_url":"https://routek.ai/v1/tasks/task_up_1/artifacts/video/content?access=tok",
		"metadata":{
			"url":"https://routek.ai/v1/tasks/task_up_1/artifacts/video/content?access=tok",
			"video_url":"https://routek.ai/v1/tasks/task_up_1/artifacts/video/content?access=tok"
		}
	}`)
	parsed, err := a.ParseTaskResult(terminal)
	require.NoError(t, err)
	assert.Equal(t, model.TaskStatusSuccess, parsed.Status)
	assert.Equal(t, "https://routek.ai/v1/tasks/task_up_1/artifacts/video/content?access=tok", parsed.Url)

	converted, err := a.ConvertToOpenAIVideo(&model.Task{
		TaskID:     "task_pub_1",
		Properties: model.Properties{OriginModelName: "happywan-prime"},
		Data:       terminal,
	})
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, common.Unmarshal(converted, &out))
	assert.Equal(t, "task_pub_1", out["id"])
	assert.Equal(t, "task_pub_1", out["task_id"])
	assert.Equal(t, "happywan-prime", out["model"])
	assert.Equal(t, "https://routek.ai/v1/tasks/task_up_1/artifacts/video/content?access=tok", out["url"])
}
