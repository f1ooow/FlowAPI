package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestVideoProxyStreamsAliAndRolldekTaskContent(t *testing.T) {
	gin.SetMode(gin.TestMode)

	oldDB, oldRedis, oldCache := model.DB, common.RedisEnabled, common.MemoryCacheEnabled
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Task{}))
	model.DB, common.RedisEnabled, common.MemoryCacheEnabled = db, false, false
	t.Cleanup(func() {
		model.DB, common.RedisEnabled, common.MemoryCacheEnabled = oldDB, oldRedis, oldCache
	})

	fetchSetting := system_setting.GetFetchSetting()
	origFetch := *fetchSetting
	t.Cleanup(func() { *fetchSetting = origFetch })
	fetchSetting.EnableSSRFProtection = false
	service.InitHttpClient()

	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom")

	t.Run("Ali channel (type=17) streams result_url and task.Data fallback without Authorization header", func(t *testing.T) {
		var gotAuthHeader string
		var gotPath string
		ossServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuthHeader = r.Header.Get("Authorization")
			gotPath = r.URL.Path
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mp4Bytes)
		}))
		t.Cleanup(ossServer.Close)

		aliBase := "https://dashscope.aliyuncs.com"
		aliCh := &model.Channel{
			Type:    constant.ChannelTypeAli,
			Key:     "sk-ali-secret",
			Name:    "ali-happywan-proxy",
			Status:  1,
			Models:  "happywan,happywan-prime",
			Group:   "default",
			BaseURL: &aliBase,
		}
		require.NoError(t, model.DB.Create(aliCh).Error)

		for _, tc := range []struct {
			name      string
			resultURL string
			taskData  string
			wantPath  string
		}{
			{
				name:      "from PrivateData.ResultURL",
				resultURL: ossServer.URL + "/signed/video.mp4?Expires=999",
				wantPath:  "/signed/video.mp4",
			},
			{
				name:      "fallback to output.video_url in task.Data",
				resultURL: "",
				taskData:  `{"output":{"task_id":"ali-1","task_status":"SUCCEEDED","video_url":"` + ossServer.URL + `/signed/from-data.mp4"}}`,
				wantPath:  "/signed/from-data.mp4",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gotAuthHeader = ""
				gotPath = ""
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodGet, "/v1/videos/task_ali_1/content", nil)

				task := &model.Task{
					TaskID:    "task_ali_1",
					ChannelId: aliCh.Id,
					Status:    model.TaskStatusSuccess,
					PrivateData: model.TaskPrivateData{
						UpstreamTaskID: "ali-up-1",
						ResultURL:      tc.resultURL,
					},
					Data: json.RawMessage(tc.taskData),
				}

				proxyVideoTask(c, task)

				assert.Equal(t, http.StatusOK, rec.Code)
				assert.Equal(t, "video/mp4", rec.Header().Get("Content-Type"))
				assert.Equal(t, "private, no-store", rec.Header().Get("Cache-Control"))
				assert.Equal(t, mp4Bytes, rec.Body.Bytes())
				assert.Equal(t, tc.wantPath, gotPath)
				assert.Empty(t, gotAuthHeader, "Ali signed OSS URLs must not receive DashScope Authorization header")
			})
		}
	})

	t.Run("RollDek OpenAI channel proxies /v1/videos/{upstream_id}/content with channel Bearer key", func(t *testing.T) {
		var gotAuthHeader string
		var gotPath string
		rolldekServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuthHeader = r.Header.Get("Authorization")
			gotPath = r.URL.Path
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(mp4Bytes)
		}))
		t.Cleanup(rolldekServer.Close)

		rolldekBase := rolldekServer.URL
		rolldekCh := &model.Channel{
			Type:    constant.ChannelTypeOpenAI,
			Key:     "sk-rolldek-channel-key",
			Name:    "rolldek-happywan-proxy",
			Status:  1,
			Models:  "happywan,happywan-prime",
			Group:   "happywan",
			BaseURL: &rolldekBase,
		}
		require.NoError(t, model.DB.Create(rolldekCh).Error)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodGet, "/v1/videos/task_rd_pub/content", nil)

		task := &model.Task{
			TaskID:    "task_rd_pub",
			ChannelId: rolldekCh.Id,
			Status:    model.TaskStatusSuccess,
			PrivateData: model.TaskPrivateData{
				UpstreamTaskID: "task_rd_up",
				Key:            "sk-rolldek-task-key",
			},
		}

		proxyVideoTask(c, task)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "video/mp4", rec.Header().Get("Content-Type"))
		assert.Equal(t, mp4Bytes, rec.Body.Bytes())
		assert.Equal(t, "/v1/videos/task_rd_up/content", gotPath)
		assert.Equal(t, "Bearer sk-rolldek-task-key", gotAuthHeader)
	})
}
