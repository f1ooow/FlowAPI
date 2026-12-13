package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestHappyWanCrossProtocolTaskFetch(t *testing.T) {
	gin.SetMode(gin.TestMode)

	origDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Task{}, &model.Channel{}))
	model.DB = db
	t.Cleanup(func() { model.DB = origDB })

	const userID = 777
	tasks := []struct {
		name     string
		task     *model.Task
		wantURL  string
		wantMode string
	}{
		{
			name: "RollDek task fetched via both /api/v1/tasks/:id and /v1/videos/:id",
			task: &model.Task{
				TaskID:     "task_hw_rolldek_1",
				UserId:     userID,
				Platform:   constant.TaskPlatform("1"),
				Status:     model.TaskStatusSuccess,
				Progress:   "100%",
				Properties: model.Properties{OriginModelName: "happywan", UpstreamModelName: "happywan"},
				PrivateData: model.TaskPrivateData{
					ResultURL: "https://routek.ai/v1/tasks/up1/artifacts/video/content?access=tok",
					BillingContext: &model.TaskBillingContext{
						OutputVideoDuration: 5,
						InputVideoDuration:  3,
					},
				},
				Data: json.RawMessage(`{"id":"up1","task_id":"up1","object":"video","model":"happywan","status":"completed","progress":100,"url":"https://routek.ai/v1/tasks/up1/artifacts/video/content?access=tok","result_url":"https://routek.ai/v1/tasks/up1/artifacts/video/content?access=tok","metadata":{"url":"https://routek.ai/v1/tasks/up1/artifacts/video/content?access=tok","video_url":"https://routek.ai/v1/tasks/up1/artifacts/video/content?access=tok"}}`),
			},
			wantURL: "https://routek.ai/v1/tasks/up1/artifacts/video/content?access=tok",
		},
		{
			name: "Ali task fetched via both /api/v1/tasks/:id and /v1/videos/:id",
			task: &model.Task{
				TaskID:     "task_hw_ali_1",
				UserId:     userID,
				Platform:   constant.TaskPlatform("17"),
				Status:     model.TaskStatusSuccess,
				Progress:   "100%",
				Properties: model.Properties{OriginModelName: "happywan-prime", UpstreamModelName: "happywan-prime"},
				PrivateData: model.TaskPrivateData{
					ResultURL: "https://dashscope-result.oss.aliyuncs.com/prime.mp4?sig=xyz",
					BillingContext: &model.TaskBillingContext{
						OutputVideoDuration: 12,
						InputVideoDuration:  4,
					},
				},
				Data: json.RawMessage(`{"output":{"task_id":"ali_up1","task_status":"SUCCEEDED","video_url":"https://dashscope-result.oss.aliyuncs.com/prime.mp4?sig=xyz"},"usage":{"output_video_duration":12,"video_count":1}}`),
			},
			wantURL: "https://dashscope-result.oss.aliyuncs.com/prime.mp4?sig=xyz",
		},
	}

	for _, tt := range tasks {
		require.NoError(t, tt.task.Insert())
		t.Run(tt.name, func(t *testing.T) {
			// 1. DashScope GET /api/v1/tasks/:task_id
			cDash, _ := gin.CreateTestContext(httptest.NewRecorder())
			cDash.Request = httptest.NewRequest(http.MethodGet, "/api/v1/tasks/"+tt.task.TaskID, nil)
			cDash.Params = gin.Params{{Key: "task_id", Value: tt.task.TaskID}}
			cDash.Set("id", userID)

			dashBody, taskErr := videoFetchByIDRespBodyBuilder(cDash)
			require.Nil(t, taskErr)
			var dashResp dto.WanResponse
			require.NoError(t, common.Unmarshal(dashBody, &dashResp))
			assert.Equal(t, tt.task.TaskID, dashResp.Output.TaskID)
			assert.Equal(t, "SUCCEEDED", dashResp.Output.TaskStatus)
			assert.Equal(t, tt.wantURL, dashResp.Output.VideoURL)
			require.NotNil(t, dashResp.Usage)
			assert.Equal(t, tt.task.PrivateData.BillingContext.OutputVideoDuration, dashResp.Usage.OutputVideoDuration)
			assert.Equal(t, tt.task.PrivateData.BillingContext.InputVideoDuration, dashResp.Usage.InputVideoDuration)

			// 2. OpenAI GET /v1/videos/:task_id
			cOAI, _ := gin.CreateTestContext(httptest.NewRecorder())
			cOAI.Request = httptest.NewRequest(http.MethodGet, "/v1/videos/"+tt.task.TaskID, nil)
			cOAI.Params = gin.Params{{Key: "task_id", Value: tt.task.TaskID}}
			cOAI.Set("id", userID)

			oaiBody, taskErr := videoFetchByIDRespBodyBuilder(cOAI)
			require.Nil(t, taskErr)
			var oaiResp map[string]any
			require.NoError(t, common.Unmarshal(oaiBody, &oaiResp))
			assert.Equal(t, tt.task.TaskID, oaiResp["id"])
			assert.Equal(t, tt.task.TaskID, oaiResp["task_id"])
			assert.Equal(t, tt.task.Properties.OriginModelName, oaiResp["model"])
			assert.Equal(t, "completed", oaiResp["status"])
			meta := oaiResp["metadata"].(map[string]any)
			assert.Equal(t, tt.wantURL, meta["url"])
			assert.Equal(t, tt.wantURL, meta["video_url"])
		})
	}
}
