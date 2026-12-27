package controller

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	archive "github.com/QuantumNous/new-api/integrations/nexora_archive"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay"
	relaychannel "github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupGenericTaskTest(t *testing.T) *model.Task {
	t.Helper()
	originalDB := model.DB
	previousRedisEnabled := common.RedisEnabled
	common.RedisEnabled = false
	// The dialect harness lets the same fixture run against MySQL and
	// PostgreSQL when TEST_TASK_DB_DIALECT selects them; SQLite stays the default.
	database, _ := openTaskDialectDatabase(t, &model.Task{}, &model.Channel{}, &model.User{})
	model.DB = database
	t.Cleanup(func() {
		model.DB = originalDB
		common.RedisEnabled = previousRedisEnabled
	})

	require.NoError(t, database.Create(&model.User{
		Id: 7, Username: "artifact-owner", Status: common.UserStatusEnabled,
		Role: common.RoleCommonUser, Group: "default",
	}).Error)
	baseURL := "https://example.com"
	require.NoError(t, database.Create(&model.Channel{
		Id: 1, Name: "artifact", Key: "key", BaseURL: &baseURL, Status: common.ChannelStatusEnabled,
	}).Error)
	task := &model.Task{
		TaskID: "task_generic", Platform: "document", UserId: 7, ChannelId: 1,
		Status: model.TaskStatusSuccess, Progress: "100%", SubmitTime: 10, FinishTime: 20,
	}
	require.NoError(t, database.Create(task).Error)
	return task
}

func allowPrivateTaskMediaTest(t *testing.T) {
	t.Helper()
	originalFetchSetting := *system_setting.GetFetchSetting()
	system_setting.GetFetchSetting().EnableSSRFProtection = true
	system_setting.GetFetchSetting().AllowPrivateIp = true
	system_setting.GetFetchSetting().AllowedPorts = []string{"1-65535"}
	t.Cleanup(func() { *system_setting.GetFetchSetting() = originalFetchSetting })
	service.InitHttpClient()
}

func TestGetTaskDoesNotProjectArtifacts(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.FailReason = "https://stale-upstream.invalid/video.mp4"
	task.PrivateData = model.TaskPrivateData{
		ResultURL: "https://private-upstream.invalid/video.mp4",
		Execution: &model.TaskExecutionSnapshot{
			TaskPlugin: &model.TaskPluginSnapshot{Key: "missing-plugin", Name: "Missing"},
		},
	}
	require.NoError(t, model.DB.Save(task).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", 7)
	c.Params = gin.Params{{Key: "key", Value: task.TaskID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID, nil)

	GetTask(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, task.TaskID, response["task_id"])
	assert.NotContains(t, response, "artifacts")
	assert.NotContains(t, recorder.Body.String(), "upstream.invalid")
}

func TestGetTaskArtifactsReturnsEmptyForLegacyTask(t *testing.T) {
	task := setupGenericTaskTest(t)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", task.UserId)
	c.Params = gin.Params{{Key: "key", Value: task.TaskID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID+"/artifacts", nil)

	GetTaskArtifacts(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
	var response struct {
		TaskID    string                 `json:"task_id"`
		Artifacts []taskArtifactResponse `json:"artifacts"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.Equal(t, task.TaskID, response.TaskID)
	assert.Empty(t, response.Artifacts)
}

func TestTaskArtifactAuthorizationKeepsForeignTasksHidden(t *testing.T) {
	task := setupGenericTaskTest(t)

	commonUser, _ := gin.CreateTestContext(httptest.NewRecorder())
	commonUser.Set("id", 8)
	commonUser.Set("role", common.RoleCommonUser)
	_, exists, err := getTaskForArtifactRequest(commonUser, task.TaskID)
	require.NoError(t, err)
	assert.False(t, exists)

	admin, _ := gin.CreateTestContext(httptest.NewRecorder())
	admin.Set("id", 8)
	admin.Set("role", common.RoleAdminUser)
	found, exists, err := getTaskForArtifactRequest(admin, task.TaskID)
	require.NoError(t, err)
	require.True(t, exists)
	assert.Equal(t, task.TaskID, found.TaskID)

	apiToken, _ := gin.CreateTestContext(httptest.NewRecorder())
	apiToken.Set("id", 8)
	apiToken.Set("role", common.RoleRootUser)
	apiToken.Set("token_id", 99)
	_, exists, err = getTaskForArtifactRequest(apiToken, task.TaskID)
	require.NoError(t, err)
	assert.False(t, exists)
}

func TestDashboardTaskArtifactsReturnsLegacyCapabilityWithoutUpstreamURL(t *testing.T) {
	task := setupGenericTaskTest(t)
	previousSecret := common.CryptoSecret
	previousPublicAddress := system_setting.TaskPublicAddress
	common.CryptoSecret = "controller-task-artifact-access-secret"
	system_setting.TaskPublicAddress = "https://gateway.example/prefix"
	t.Cleanup(func() {
		common.CryptoSecret = previousSecret
		system_setting.TaskPublicAddress = previousPublicAddress
	})
	task.Action = constant.TaskActionTextToVideo
	task.FailReason = "https://upstream.invalid/private-video.mp4?signature=secret"
	require.NoError(t, model.DB.Save(task).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", task.UserId)
	c.Set("role", common.RoleCommonUser)
	c.Params = gin.Params{{Key: "task_id", Value: task.TaskID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/task/"+task.TaskID+"/artifacts", nil)

	GetDashboardTaskArtifacts(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Artifacts        []taskArtifactResponse `json:"artifacts"`
			LegacyContentURL string                 `json:"legacy_content_url"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Empty(t, response.Data.Artifacts)
	contentURL, err := url.Parse(response.Data.LegacyContentURL)
	require.NoError(t, err)
	assert.Equal(t, "/prefix/v1/tasks/"+task.TaskID+"/artifacts/video/content", contentURL.Path)
	assert.True(t, service.VerifyTaskArtifactAccess(
		contentURL.Query().Get(service.TaskArtifactAccessQueryParameter),
		task.TaskID,
		"video",
	))
	assert.NotContains(t, recorder.Body.String(), "upstream.invalid")
	assert.NotContains(t, recorder.Body.String(), "signature=secret")
}

// Task lists no longer carry the persisted snapshot, so the dashboard reads a
// legacy Suno task's playable clips from the artifacts endpoint instead.
func TestDashboardTaskArtifactsProjectsLegacySunoAudioClips(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.Platform = constant.TaskPlatformSuno
	task.Action = "MUSIC"
	task.Data = []byte(`[{"id":"clip-1","title":"Song","audio_url":"https://cdn.example/a.mp3","metadata":{"tags":"pop","duration":30},"lyric":"private"},{"id":"clip-2","title":"No audio"}]`)
	require.NoError(t, model.DB.Save(task).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set("id", task.UserId)
	c.Set("role", common.RoleCommonUser)
	c.Params = gin.Params{{Key: "task_id", Value: task.TaskID}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/task/"+task.TaskID+"/artifacts", nil)

	GetDashboardTaskArtifacts(c)

	assert.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Artifacts        []taskArtifactResponse `json:"artifacts"`
			LegacyAudioClips []map[string]any       `json:"legacy_audio_clips"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	assert.Empty(t, response.Data.Artifacts)
	require.Len(t, response.Data.LegacyAudioClips, 1)
	assert.Equal(t, "https://cdn.example/a.mp3", response.Data.LegacyAudioClips[0]["audio_url"])
	assert.Equal(t, "Song", response.Data.LegacyAudioClips[0]["title"])
	assert.NotContains(t, recorder.Body.String(), "private")
}

// Task lists omit the data column; the API DTO keeps the key as null so shape
// checks survive while the payload no longer travels with every row.
func TestTaskListsOmitPersistedSnapshot(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.Data = []byte(`{"data":[{"url":"https://cdn.example/a.png"}]}`)
	require.NoError(t, model.DB.Save(task).Error)

	userTasks := model.TaskGetAllUserTask(task.UserId, 0, 10, model.SyncTaskQueryParams{})
	require.Len(t, userTasks, 1)
	assert.Empty(t, userTasks[0].Data)
	adminTasks := model.TaskGetAllTasks(0, 10, model.SyncTaskQueryParams{})
	require.Len(t, adminTasks, 1)
	assert.Empty(t, adminTasks[0].Data)
	assert.Equal(t, task.TaskID, adminTasks[0].TaskID)

	encoded, err := common.Marshal(tasksToDto(adminTasks, false, common.RoleAdminUser)[0])
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"data":null`)
	assert.NotContains(t, string(encoded), `"result_discarded"`)

	adminTasks[0].PrivateData.ResultDiscarded = true
	encoded, err = common.Marshal(tasksToDto(adminTasks, false, common.RoleAdminUser)[0])
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"result_discarded":true`, "task lists tell the UI that an inline result was not retained")

	stored, exists, err := model.GetByTaskId(task.UserId, task.TaskID)
	require.NoError(t, err)
	require.True(t, exists)
	assert.JSONEq(t, string(task.Data), string(stored.Data), "single-task lookups keep the snapshot")
}

func TestTaskArtifactAccessRequiresActiveOwner(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.Action = constant.TaskActionTextToVideo
	task.FailReason = "https://upstream.invalid/private-video.mp4"
	require.NoError(t, model.DB.Save(task).Error)
	require.NoError(t, model.DB.Model(&model.User{}).
		Where("id = ?", task.UserId).
		Update("status", common.UserStatusDisabled).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(
		http.MethodGet,
		"/v1/tasks/"+task.TaskID+"/artifacts/video/content",
		nil,
	)

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
}

func TestTaskArtifactAccessRejectsAmbiguousHistoricalTaskID(t *testing.T) {
	task := setupGenericTaskTest(t)
	task.Action = constant.TaskActionTextToVideo
	task.FailReason = "https://first-upstream.invalid/video.mp4"
	require.NoError(t, model.DB.Save(task).Error)
	require.NoError(t, model.DB.Create(&model.User{
		Id: 8, Username: "other-artifact-owner", Status: common.UserStatusEnabled,
		Role: common.RoleCommonUser, Group: "default", AffCode: "artifact-owner-8",
	}).Error)
	require.NoError(t, model.DB.Create(&model.Task{
		TaskID: task.TaskID, Platform: task.Platform, UserId: 8, ChannelId: task.ChannelId,
		Action: constant.TaskActionTextToVideo, Status: model.TaskStatusSuccess,
		FailReason: "https://second-upstream.invalid/video.mp4",
	}).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(
		http.MethodGet,
		"/v1/tasks/"+task.TaskID+"/artifacts/video/content",
		nil,
	)

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusNotFound, recorder.Code)
	assert.NotContains(t, recorder.Body.String(), "upstream.invalid")
}

func TestLegacyVideoArtifactContentUsesGetResultURL(t *testing.T) {
	task := setupGenericTaskTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "bytes=0-3", r.Header.Get("Range"))
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/4")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("data"))
	}))
	defer upstream.Close()
	allowPrivateTaskMediaTest(t)

	task.Action = constant.TaskActionTextToVideo
	task.PrivateData.ResultURL = upstream.URL
	task.FailReason = "https://stale.invalid/legacy-fallback.mp4"
	require.NoError(t, model.DB.Save(task).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(
		http.MethodGet,
		"/v1/tasks/"+task.TaskID+"/artifacts/video/content",
		nil,
	)
	c.Request.Header.Set("Range", "bytes=0-3")

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusPartialContent, recorder.Code)
	assert.Equal(t, "data", recorder.Body.String())
	assert.Equal(t, "bytes 0-3/4", recorder.Header().Get("Content-Range"))
}

func TestDisabledArtifactStorePreservesPluginUpstreamContent(t *testing.T) {
	task := setupGenericTaskTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "provider-key", r.Header.Get("x-goog-api-key"))
		assert.Equal(t, "provider-key", r.Header.Get("X-API-Key"), "channel header overrides reach credentialed downloads")
		assert.NotEqual(t, "ignored.example", r.Host)
		assert.Equal(t, "bytes=0-13", r.Header.Get("Range"))
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-13/14")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("artifact-bytes"))
	}))
	defer upstream.Close()
	allowPrivateTaskMediaTest(t)
	previousMemoryCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = previousMemoryCache })

	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{
		"type":            constant.ChannelTypeGemini,
		"key":             "provider-key",
		"base_url":        upstream.URL,
		"header_override": `{"X-API-Key":"{api_key}","Host":"ignored.example"}`,
	}).Error)
	task.Platform = constant.TaskPlatform("google")
	task.PrivateData.Execution = &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{
		Key: "google", Name: "Google Veo (Gemini API)", Version: "1.0.0", APIVersion: 1,
	}}
	task.SetData(map[string]any{"response": map[string]any{
		"generateVideoResponse": map[string]any{
			"generatedSamples": []any{map[string]any{"video": map[string]any{"uri": upstream.URL}}},
		},
	}})
	require.NoError(t, model.DB.Save(task).Error)
	require.False(t, service.GetTaskArtifactStore().Enabled())

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Set(middleware.TaskArtifactAccessContextKey, true)
	c.Params = gin.Params{
		{Key: "key", Value: task.TaskID},
		{Key: "artifact_key", Value: "video"},
	}
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/"+task.TaskID+"/artifacts/video/content", nil)
	c.Request.Header.Set("Range", "bytes=0-13")

	TaskArtifactContent(c)

	assert.Equal(t, http.StatusPartialContent, recorder.Code)
	assert.Equal(t, "artifact-bytes", recorder.Body.String())
	assert.Equal(t, "video/mp4", recorder.Header().Get("Content-Type"))
	assert.Equal(t, "bytes 0-13/14", recorder.Header().Get("Content-Range"))
}

// hailuo looks the MiniMax download link up with utils.fetch; the signed OSS
// link then gets a plain GET without the channel key, even for HEAD clients.
func TestTaskArtifactContentFollowsHailuoRetrieveLink(t *testing.T) {
	task := setupGenericTaskTest(t)
	var mu sync.Mutex
	var ossRequests []string
	var upstream *httptest.Server
	upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files/retrieve":
			assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))
			if r.URL.Query().Get("file_id") == "login-fail" {
				_, _ = w.Write([]byte(`{"base_resp":{"status_code":1004,"status_msg":"login fail"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"file":{"download_url":"` + upstream.URL + `/oss/video.mp4?Expires=1&Signature=sig"},"base_resp":{"status_code":0}}`))
		case "/oss/video.mp4":
			mu.Lock()
			ossRequests = append(ossRequests, r.Method+" range="+r.Header.Get("Range")+" authorization="+r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "video/mp4")
			if r.Header.Get("Range") != "" {
				w.Header().Set("Content-Range", "bytes 0-3/10")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write([]byte("mp4!"))
				return
			}
			_, _ = w.Write([]byte("mp4!video!"))
		default:
			t.Errorf("unexpected upstream request %s", r.URL.Path)
		}
	}))
	defer upstream.Close()
	allowPrivateTaskMediaTest(t)
	previousMemoryCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = false
	t.Cleanup(func() { common.MemoryCacheEnabled = previousMemoryCache })

	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{
		"type":     constant.ChannelTypeMiniMax,
		"key":      "provider-key",
		"base_url": upstream.URL,
		// Neither utils.fetch nor the credentialless OSS link gets overrides.
		"header_override": `{"Authorization":"Bearer override"}`,
	}).Error)
	task.Platform = constant.TaskPlatform("hailuo")
	task.PrivateData.Execution = &model.TaskExecutionSnapshot{TaskPlugin: &model.TaskPluginSnapshot{
		Key: "hailuo", Name: "Hailuo", Version: "1.2.0", APIVersion: 1,
	}}
	request := func(method, fileID string) *httptest.ResponseRecorder {
		task.SetData(map[string]any{"file_id": fileID})
		require.NoError(t, model.DB.Save(task).Error)
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Set("id", 7)
		c.Params = gin.Params{{Key: "key", Value: task.TaskID}, {Key: "artifact_key", Value: "video"}}
		c.Request = httptest.NewRequest(method, "/v1/tasks/"+task.TaskID+"/artifacts/video/content", nil)
		if method == http.MethodGet {
			c.Request.Header.Set("Range", "bytes=0-3")
		}
		TaskArtifactContent(c)
		return recorder
	}

	ranged := request(http.MethodGet, "file-1")
	assert.Equal(t, http.StatusPartialContent, ranged.Code)
	assert.Equal(t, "mp4!", ranged.Body.String())
	assert.Equal(t, "bytes 0-3/10", ranged.Header().Get("Content-Range"))

	head := request(http.MethodHead, "file-1")
	assert.Equal(t, http.StatusOK, head.Code)
	assert.Empty(t, head.Body.String())
	assert.Equal(t, "video/mp4", head.Header().Get("Content-Type"))

	failed := request(http.MethodGet, "login-fail")
	assert.Equal(t, http.StatusInternalServerError, failed.Code)
	assert.Contains(t, failed.Body.String(), "artifact_plugin_error")

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"GET range=bytes=0-3 authorization=", "GET range= authorization="}, ossRequests)
}

func TestProjectedTaskArtifactValidationRejectsAmbiguousIdentity(t *testing.T) {
	validated, err := validateProjectedTaskArtifacts([]relaychannel.TaskArtifact{
		{Key: "video-main", Type: "video", MimeType: "video/mp4"},
		{Key: "cover.main", Type: "image", MimeType: "image/png"},
	})
	require.NoError(t, err)
	require.Len(t, validated, 2)
	assert.Equal(t, "video-main", validated[0].Key)

	for _, artifacts := range [][]relaychannel.TaskArtifact{
		{{Key: "../video", Type: "video"}},
		{{Key: "video/0", Type: "video"}},
		{{Key: "video-main", Type: "video"}, {Key: "video-main", Type: "image"}},
		{{Key: "video-main", Type: "unknown"}},
		{{Key: "video-main", Type: "video", MimeType: "video/mp4\r\nX-Test: injected"}},
	} {
		_, err := validateProjectedTaskArtifacts(artifacts)
		assert.ErrorIs(t, err, errTaskArtifactPlugin)
	}
}

func TestProxyTaskMediaForwardsRangeAndFiltersResponseHeaders(t *testing.T) {
	task := setupGenericTaskTest(t)
	var receivedRange, receivedAuthorization string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedRange = r.Header.Get("Range")
		receivedAuthorization = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Range", "bytes 0-3/10")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Set-Cookie", "provider=secret")
		w.Header().Set("WWW-Authenticate", "Bearer provider")
		w.Header().Set("X-Provider-Secret", "hidden")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("data"))
	}))
	defer upstream.Close()

	allowPrivateTaskMediaTest(t)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/tasks/task_generic/artifacts/video-main/content", nil)
	c.Request.Header.Set("Range", "bytes=0-3")

	err := proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
		URL:     upstream.URL,
		Method:  http.MethodGet,
		Headers: map[string]string{"Authorization": "Bearer provider-secret"},
	})

	require.NoError(t, err)
	assert.Equal(t, http.StatusPartialContent, recorder.Code)
	assert.Equal(t, "data", recorder.Body.String())
	assert.Equal(t, "bytes=0-3", receivedRange)
	assert.Equal(t, "Bearer provider-secret", receivedAuthorization)
	assert.Equal(t, "bytes 0-3/10", recorder.Header().Get("Content-Range"))
	assert.Equal(t, "bytes", recorder.Header().Get("Accept-Ranges"))
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
	assert.Equal(t, "sandbox; default-src 'none'", recorder.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "no-referrer", recorder.Header().Get("Referrer-Policy"))
	assert.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))
	assert.Empty(t, recorder.Header().Get("Set-Cookie"))
	assert.Empty(t, recorder.Header().Get("WWW-Authenticate"))
	assert.Empty(t, recorder.Header().Get("X-Provider-Secret"))
}

func TestProxyTaskMediaPassesThroughUnsatisfiedRange(t *testing.T) {
	task := setupGenericTaskTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Range", "bytes */10")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
	}))
	defer upstream.Close()

	allowPrivateTaskMediaTest(t)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)

	require.NoError(t, proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
		URL: upstream.URL, Method: http.MethodGet,
	}))
	assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, recorder.Code)
	assert.Equal(t, "bytes */10", recorder.Header().Get("Content-Range"))
	assert.Equal(t, "private, no-store", recorder.Header().Get("Cache-Control"))
}

func TestTaskMediaResponseHeaderTimeoutDoesNotTruncateBody(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(75 * time.Millisecond)
		_, _ = w.Write([]byte("complete-body"))
	}))
	defer upstream.Close()

	request, err := http.NewRequest(http.MethodGet, upstream.URL, nil)
	require.NoError(t, err)
	response, err := doTaskMediaRequest(upstream.Client(), request, 20*time.Millisecond)
	require.NoError(t, err)
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	assert.Equal(t, "complete-body", string(body))
}

func TestTaskMediaResponseHeaderTimeoutCancelsBeforeHeaders(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(75 * time.Millisecond)
		_, _ = w.Write([]byte("late"))
	}))
	defer upstream.Close()

	request, err := http.NewRequest(http.MethodGet, upstream.URL, nil)
	require.NoError(t, err)
	_, err = doTaskMediaRequest(upstream.Client(), request, 10*time.Millisecond)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// A descriptor with a content path reads the artifact out of a long-running
// operation the upstream returns again, as Vertex does for inline video.
func TestProxyTaskMediaReadsArtifactFromJSONContentPath(t *testing.T) {
	task := setupGenericTaskTest(t)
	previousLimit := constant.MaxFileDownloadMB
	constant.MaxFileDownloadMB = 1
	t.Cleanup(func() { constant.MaxFileDownloadMB = previousLimit })
	inline := base64.StdEncoding.EncodeToString([]byte("inline-video"))
	var replyStatus int
	var reply string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.JSONEq(t, `{"operationName":"op"}`, string(body))
		assert.Equal(t, "Bearer access-token", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("Range"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(replyStatus)
		_, _ = w.Write([]byte(reply))
	}))
	defer upstream.Close()
	allowPrivateTaskMediaTest(t)

	for _, testCase := range []struct {
		name, method, reply string
		replyStatus         int
		status              int
		code, body          string
	}{
		{name: "inline video", method: http.MethodGet, reply: `{"name":"op","done":true,"response":{"videos":[{"bytesBase64Encoded":"` + inline + `"}]}}`, status: http.StatusOK, body: "inline-video"},
		{name: "headers only", method: http.MethodHead, reply: `{"name":"op","done":true,"response":{"videos":[{"bytesBase64Encoded":"` + inline + `"}]}}`, status: http.StatusOK},
		{name: "URL-safe base64", method: http.MethodGet, reply: `{"done":true,"response":{"videos":[{"bytesBase64Encoded":"-_8="}]}}`, status: http.StatusOK, body: "\xfb\xff"},
		{name: "written to storage", method: http.MethodGet, reply: `{"done":true,"response":{"videos":[{"gcsUri":"gs://bucket/video.mp4"}]}}`, status: http.StatusGone, code: "artifact_gone"},
		{name: "operation failed", method: http.MethodGet, reply: `{"done":true,"error":{"code":3,"message":"bad request"}}`, status: http.StatusBadGateway, code: "artifact_upstream_error"},
		{name: "operation running", method: http.MethodGet, reply: `{"name":"op"}`, status: http.StatusConflict, code: "artifact_not_ready"},
		{name: "interaction completed", method: http.MethodGet, reply: `{"id":"int","status":"completed","response":{"videos":[{"bytesBase64Encoded":"` + inline + `"}]}}`, status: http.StatusOK, body: "inline-video"},
		{name: "interaction running", method: http.MethodGet, reply: `{"id":"int","status":"in_progress"}`, status: http.StatusConflict, code: "artifact_not_ready"},
		{name: "operation expired", method: http.MethodGet, replyStatus: http.StatusNotFound, reply: `{"error":{"code":404}}`, status: http.StatusGone, code: "artifact_gone"},
		{name: "reply too large", method: http.MethodGet, reply: `{"done":true,"response":{"videos":[{"bytesBase64Encoded":"` + strings.Repeat("A", 3<<20) + `"}]}}`, status: http.StatusBadGateway, code: "artifact_request_rejected"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			replyStatus, reply = http.StatusOK, testCase.reply
			if testCase.replyStatus != 0 {
				replyStatus = testCase.replyStatus
			}
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest(testCase.method, "/v1/tasks/task_generic/artifacts/video/content", nil)
			c.Request.Header.Set("Range", "bytes=0-3")

			err := proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
				URL: upstream.URL, Method: http.MethodPost, Body: []byte(`{"operationName":"op"}`),
				Headers:     map[string]string{"Authorization": "Bearer access-token"},
				ContentPath: []any{"response", "videos", int64(0), "bytesBase64Encoded"}, MimeType: "video/webm",
			})

			if testCase.code != "" {
				var proxyErr *taskMediaProxyError
				require.ErrorAs(t, err, &proxyErr)
				assert.Equal(t, testCase.status, proxyErr.status)
				assert.Equal(t, testCase.code, proxyErr.code)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, testCase.status, recorder.Code)
			assert.Equal(t, "video/webm", recorder.Header().Get("Content-Type"))
			assert.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))
			if testCase.method == http.MethodHead {
				assert.Equal(t, "12", recorder.Header().Get("Content-Length"))
				assert.Empty(t, recorder.Body.String())
				return
			}
			assert.Equal(t, testCase.body, recorder.Body.String())
		})
	}
}

func TestWriteVideoDataURLStreamsAndSupportsHead(t *testing.T) {
	const dataURL = "data:video/mp4;base64,Y29tcGxldGUtYm9keQ=="

	getRecorder := httptest.NewRecorder()
	getContext, _ := gin.CreateTestContext(getRecorder)
	getContext.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
	require.NoError(t, writeVideoDataURL(getContext, dataURL))
	assert.Equal(t, http.StatusOK, getRecorder.Code)
	assert.Equal(t, "complete-body", getRecorder.Body.String())
	assert.Equal(t, "13", getRecorder.Header().Get("Content-Length"))

	headRecorder := httptest.NewRecorder()
	headContext, _ := gin.CreateTestContext(headRecorder)
	headContext.Request = httptest.NewRequest(http.MethodHead, "/content", nil)
	require.NoError(t, writeVideoDataURL(headContext, dataURL))
	assert.Equal(t, http.StatusOK, headRecorder.Code)
	assert.Empty(t, headRecorder.Body.String())
	assert.Equal(t, "13", headRecorder.Header().Get("Content-Length"))
}

func TestWriteVideoDataURLRejectsOversizedPayloadBeforeDecode(t *testing.T) {
	previousLimit := taskMediaDataURLMaxEncodedBytes
	taskMediaDataURLMaxEncodedBytes = 32
	t.Cleanup(func() { taskMediaDataURLMaxEncodedBytes = previousLimit })

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)

	err := writeVideoDataURL(c, "data:video/mp4;base64,"+strings.Repeat("A", 64))

	assert.ErrorIs(t, err, errTaskMediaRequestRejected)
	assert.Empty(t, recorder.Header().Get("Content-Type"))
}

func TestProxyTaskMediaAllowsOnlyCredentiallessCrossOriginRedirect(t *testing.T) {
	task := setupGenericTaskTest(t)
	var destinationAuthorization, destinationRange string
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destinationAuthorization = r.Header.Get("Authorization")
		destinationRange = r.Header.Get("Range")
		_, _ = w.Write([]byte("redirected"))
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	defer source.Close()
	allowPrivateTaskMediaTest(t)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
	c.Request.Header.Set("Range", "bytes=0-3")

	err := proxyTaskMedia(c, task, &relaychannel.TaskContentRequest{
		URL: source.URL, Method: http.MethodGet, Credentialless: true,
	})
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, recorder.Code)
	assert.Equal(t, "redirected", recorder.Body.String())
	assert.Empty(t, destinationAuthorization)
	assert.Equal(t, "bytes=0-3", destinationRange)

	destinationRange = ""
	rejectedRecorder := httptest.NewRecorder()
	rejectedContext, _ := gin.CreateTestContext(rejectedRecorder)
	rejectedContext.Request = httptest.NewRequest(http.MethodGet, "/content", nil)
	err = proxyTaskMedia(rejectedContext, task, &relaychannel.TaskContentRequest{
		URL: source.URL, Method: http.MethodGet,
		Headers: map[string]string{"Authorization": "Bearer provider-secret"},
	})
	var proxyErr *taskMediaProxyError
	require.ErrorAs(t, err, &proxyErr)
	assert.Equal(t, "artifact_request_rejected", proxyErr.code)
	assert.Empty(t, destinationRange)
}

func TestTaskMediaRequestHeaderPolicy(t *testing.T) {
	header := http.Header{}
	require.NoError(t, applyTaskMediaRequestHeaders(header, map[string]string{
		"Authorization": "Bearer provider-secret",
		"X-Signature":   "signed",
	}))
	assert.Equal(t, "Bearer provider-secret", header.Get("Authorization"))
	assert.Equal(t, "signed", header.Get("X-Signature"))

	for _, name := range []string{"Host", "Content-Length", "Accept-Encoding", "Connection", "Proxy-Authorization", "Transfer-Encoding"} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, applyTaskMediaRequestHeaders(http.Header{}, map[string]string{name: "bad"}), errTaskMediaRequestRejected)
		})
	}
	assert.ErrorIs(t, applyTaskMediaRequestHeaders(http.Header{}, map[string]string{"X-Test": "bad\r\ninjected"}), errTaskMediaRequestRejected)
}

func TestCredentiallessTaskMediaDescriptorRejectsCredentialsAndBody(t *testing.T) {
	task := setupGenericTaskTest(t)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/content", nil)

	for _, descriptor := range []*relaychannel.TaskContentRequest{
		{URL: "https://example.com/video", Method: http.MethodPost, Credentialless: true},
		{URL: "https://example.com/video", Method: http.MethodGet, Body: []byte("secret"), Credentialless: true},
		{URL: "https://example.com/video", Method: http.MethodGet, Headers: map[string]string{"X-Key": "secret"}, Credentialless: true},
	} {
		err := proxyTaskMedia(c, task, descriptor)
		var proxyErr *taskMediaProxyError
		require.ErrorAs(t, err, &proxyErr)
		assert.Equal(t, "artifact_request_rejected", proxyErr.code)
	}
}

func TestSelfTaskMediaURLGuard(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodGet, "https://gateway.example/v1/videos/task-1/content", nil)
	c.Request.Host = "gateway.example"

	selfURL, err := url.Parse("https://gateway.example/v1/videos/task-1/content")
	require.NoError(t, err)
	assert.True(t, isSelfTaskMediaURL(c, selfURL))

	remoteURL, err := url.Parse("https://cdn.example/v1/videos/task-1/content")
	require.NoError(t, err)
	assert.False(t, isSelfTaskMediaURL(c, remoteURL))
	assert.True(t, isTaskMediaFallbackLoop(remoteURL.String(), "task-1"))
	assert.False(t, isTaskMediaFallbackLoop(remoteURL.String(), "task-2"))
	original := system_setting.TaskPublicAddress
	t.Cleanup(func() { system_setting.TaskPublicAddress = original })
	system_setting.TaskPublicAddress = "https://gateway.example/media"
	selfURL.Path = "/media/v1/tasks/task-1/artifacts/video/content"
	assert.True(t, isSelfTaskMediaURL(nil, selfURL))
	assert.False(t, isSelfTaskMediaURL(nil, remoteURL))
}

func TestArchiveTaskVideoDownloads(t *testing.T) {
	task := setupPrivateChannelMediaTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "archive-channel-key", r.Header.Get("x-goog-api-key"))
		assert.Empty(t, r.Header.Get("Range"))
		if r.URL.Path == "/first" {
			http.Redirect(w, r, "/one", http.StatusTemporaryRedirect)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	defer upstream.Close()
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Updates(map[string]any{
		"type": constant.ChannelTypeGemini, "base_url": upstream.URL, "key": "archive-channel-key",
	}).Error)
	task.SetData(map[string]any{"response": map[string]any{
		"generateVideoResponse": map[string]any{
			"generatedSamples": []any{
				map[string]any{"video": map[string]any{"uri": upstream.URL + "/first"}},
			},
		},
	}})
	var contents []string
	collect := func(artifact types.TaskArtifact, r io.Reader) error {
		assert.Equal(t, "video", artifact.Type)
		assert.Equal(t, "video/mp4", artifact.MimeType)
		raw, err := io.ReadAll(r)
		if err == nil {
			contents = append(contents, string(raw))
		}
		return err
	}
	require.NoError(t, archiveTaskVideos(t.Context(), task, 4, collect))
	assert.Equal(t, []string{"/one"}, contents)
	task.PrivateData.Execution = nil
	task.Action = constant.TaskActionTextToVideo
	task.PrivateData.ResultURL = "data:video/mp4;base64,Y2xpcA=="
	require.NoError(t, archiveTaskVideos(t.Context(), task, 4, collect))
	require.Error(t, archiveTaskVideos(t.Context(), task, 3, collect))
	task.PrivateData.ResultDiscarded = true
	require.Error(t, archiveTaskVideos(t.Context(), task, 4, collect))
	task.PrivateData.ResultDiscarded = false
	task.PrivateData.ResultURL = ""
	require.Error(t, archiveTaskVideos(t.Context(), task, 4, collect))
	assert.Equal(t, []string{"/one", "clip"}, contents)
}

type archiveVideoBatch struct{}

func (archiveVideoBatch) BuildContentRequest(_ context.Context, _ *model.Task, key string, _ relaychannel.TaskArtifactClientRequest) (*relaychannel.TaskContentRequest, error) {
	return &relaychannel.TaskContentRequest{URL: "data:video/mp4;base64," + base64.StdEncoding.EncodeToString([]byte(key))}, nil
}

func TestArchiveVideoArtifactsPreserveProviderOrder(t *testing.T) {
	artifacts := []types.TaskArtifact{
		{Type: "image", Key: "poster"}, {Type: "video", Key: "v2"},
		{Type: "file", Key: "notes", MimeType: "text/plain"}, {Type: "file", Key: "v3", MimeType: "video/mp4; codecs=avc1"},
		{Type: "video", Key: "v1"},
	}
	var videos []string
	collect := func(artifact types.TaskArtifact, r io.Reader) error {
		raw, err := io.ReadAll(r)
		assert.Equal(t, artifact.Key, string(raw))
		assert.Equal(t, "video", artifact.Type)
		videos = append(videos, string(raw))
		return err
	}
	task := &model.Task{Status: model.TaskStatusSuccess}
	require.NoError(t, archiveVideoArtifacts(t.Context(), task, artifacts, archiveVideoBatch{}, 16, collect))
	require.Error(t, archiveVideoArtifacts(t.Context(), task, artifacts[:1], archiveVideoBatch{}, 16, collect))
	assert.Equal(t, []string{"v2", "v3", "v1"}, videos)
}

func TestArchiveVideoRejectsIncompleteDownloads(t *testing.T) {
	task := setupPrivateChannelMediaTest(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		switch r.URL.Path {
		case "/range":
			w.WriteHeader(http.StatusPartialContent)
		case "/empty":
			return
		case "/truncated":
			w.Header().Set("Content-Length", "10")
		case "/oversized":
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, "0123456789")
		case "/error":
			w.Header().Set("Content-Type", "application/json")
		case "/inline":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"done":true,"videos":[{"bytes":"Y2xpcA=="}]}`)
			return
		}
		_, _ = io.WriteString(w, "too short")
	}))
	defer upstream.Close()
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", task.ChannelId).Update("base_url", upstream.URL).Error)
	artifact := types.TaskArtifact{Key: "video", Type: "video"}
	var saved []string
	collect := func(artifact types.TaskArtifact, reader io.Reader) error {
		raw, err := io.ReadAll(reader)
		if err == nil {
			saved = append(saved, string(raw))
		}
		return err
	}
	for _, path := range []string{"/range", "/empty", "/truncated", "/oversized", "/error"} {
		descriptor := &relaychannel.TaskContentRequest{URL: upstream.URL + path}
		require.Error(t, archiveVideo(t.Context(), task, artifact, descriptor, 10, collect), path)
	}
	assert.Empty(t, saved)
	descriptor := &relaychannel.TaskContentRequest{URL: upstream.URL + "/inline",
		ContentPath: []any{"videos", 0, "bytes"}, MimeType: "video/mp4"}
	require.NoError(t, archiveVideo(t.Context(), task, artifact, descriptor, 4, collect))
	assert.Equal(t, []string{"clip"}, saved)
}

func TestArchiveReferenceAlwaysBlocksPrivateHosts(t *testing.T) {
	original := *system_setting.GetFetchSetting()
	t.Cleanup(func() { *system_setting.GetFetchSetting() = original })
	*system_setting.GetFetchSetting() = system_setting.FetchSetting{EnableSSRFProtection: true, AllowPrivateIp: true}
	for _, rawURL := range []string{
		"file:///etc/hosts", "http://user:password@127.0.0.1/", "http://127.0.0.1/", "https://[::1]/",
		"http://[::ffff:10.0.0.1]/", "http://169.254.169.254/", "http://localhost/",
	} {
		err := archiveReference(t.Context(), rawURL, 100, func(string, io.Reader) error {
			t.Fatal("unexpected consumer call")
			return nil
		})
		assert.ErrorIs(t, err, errTaskMediaRequestRejected, rawURL)
	}
}

func TestArchiveReferencePublicHTTPS(t *testing.T) {
	// Inactive lists must not reject public media or permit internal origins.
	settings := system_setting.FetchSetting{AllowPrivateIp: true, DomainFilterMode: true, IpFilterMode: true}
	policy, err := newArchiveReferencePolicy(settings)
	require.NoError(t, err)
	for _, tc := range []struct {
		target string
		allow  bool
	}{
		{"https://media.example.org/asset?signature=abc", true},
		{"https://cdn.example.org:443/asset", true},
		{"https://media.example.org:8443/", false},
		{"http://media.example.org:443/", false},
		{"https://user@cdn.example.org/", false},
		{"https://cdn.example.org/#fragment", false},
		{"https://localhost/", false},
		{"https://media.LOCALHOST./", false},
		{"https://media.local/", false},
		{"https://169.254.169.254/", false},
		{"https://[::ffff:8.8.8.8]/", false},
		{"https://[2606:4700:4700::1111]/", false},
	} {
		target, err := url.Parse(tc.target)
		require.NoError(t, err)
		assert.Equal(t, tc.allow, policy.allowsURL(target), tc.target)
	}
	// Check the dial target independently of the submitted hostname.
	assert.True(t, policy.allowsAddress("8.8.8.8:443"))
	for _, address := range []string{
		"8.8.8.8:444", "127.0.0.1:443", "10.0.0.1:443", "100.100.100.200:443",
		"169.254.169.254:443", "[::1]:443", "[::ffff:8.8.8.8]:443", "[2002:808:808::1]:443",
	} {
		assert.False(t, policy.allowsAddress(address), address)
	}
}

func TestArchiveReferenceActiveFetchPolicy(t *testing.T) {
	source, err := url.Parse("https://media.example.org/image.jpg")
	require.NoError(t, err)
	settings := system_setting.FetchSetting{EnableSSRFProtection: true, AllowPrivateIp: true, DomainFilterMode: true, IpFilterMode: true}
	policy, err := newArchiveReferencePolicy(settings)
	require.NoError(t, err)
	assert.False(t, policy.allowsURL(source))
	assert.False(t, policy.allowsAddress("8.8.8.8:443"))

	settings.DomainList = []string{"media.example.org"}
	settings.IpList = []string{"8.8.8.0/24", "10.0.0.0/8"}
	policy, err = newArchiveReferencePolicy(settings)
	require.NoError(t, err)
	assert.True(t, policy.allowsURL(source))
	assert.True(t, policy.allowsAddress("8.8.8.8:443"))
	assert.False(t, policy.allowsAddress("10.0.0.1:443"))

	settings.DomainFilterMode, settings.IpFilterMode = false, false
	policy, err = newArchiveReferencePolicy(settings)
	require.NoError(t, err)
	assert.False(t, policy.allowsURL(source))
	assert.False(t, policy.allowsAddress("8.8.8.8:443"))
}

// Allow tests to simulate a concurrent writer without giving the archive
// client permission to delete or overwrite an object.
type localArchiveBucket struct {
	archive.Bucket
	replace func(t *testing.T, key string, body []byte, keepHash bool)
}

// Exercise the real OSS client against an isolated HTTP fixture.
func localArchiveStore(t *testing.T) *archive.Store {
	t.Helper()
	type stored struct {
		data              []byte
		mime, hash, owner string
	}
	objects := map[string]stored{}
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "OSS4-HMAC-SHA256 "))
		key := strings.TrimPrefix(r.URL.Path, "/nexora-test/")
		obj, found := objects[key]
		switch r.Method {
		case http.MethodPut:
			assert.Equal(t, "private", r.Header.Get("X-Oss-Object-Acl"))
			assert.Equal(t, "true", r.Header.Get("X-Oss-Forbid-Overwrite"))
			if found {
				w.WriteHeader(409)
				_, _ = io.WriteString(w, "<Error><Code>FileAlreadyExists</Code><Message>Conflict</Message></Error>")
				return
			}
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			objects[key] = stored{body, r.Header.Get("Content-Type"), r.Header.Get("X-Oss-Meta-Sha256"), r.Header.Get("X-Oss-Meta-Archive-Owner")}
			w.WriteHeader(200)
		case http.MethodGet, http.MethodHead:
			if !found {
				w.WriteHeader(404)
				if r.Method == http.MethodGet {
					_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code><Message>missing</Message></Error>")
				}
				return
			}
			w.Header().Set("X-Oss-Meta-Sha256", obj.hash)
			w.Header().Set("X-Oss-Meta-Archive-Owner", obj.owner)
			w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256(obj.data)))
			w.Header().Set("Content-Type", obj.mime)
			w.Header().Set("Content-Length", fmt.Sprint(len(obj.data)))
			if r.Method == http.MethodGet {
				_, _ = w.Write(obj.data)
			}
		default:
			t.Errorf("unexpected archive request %s", r.Method)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := oss.New(server.URL, "local-id", "local-secret", oss.Region("cn-hangzhou"), oss.AuthVersion(oss.AuthV4), oss.UseCname(true), oss.HTTPClient(server.Client()))
	require.NoError(t, err)
	bucket, err := cli.Bucket("nexora-test")
	require.NoError(t, err)
	fixture := &localArchiveBucket{Bucket: bucket}
	fixture.replace = func(t *testing.T, key string, body []byte, keepHash bool) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		obj, ok := objects[key]
		require.True(t, ok, key)
		if body == nil {
			delete(objects, key)
			return
		}
		obj.data = body
		if !keepHash {
			obj.hash = fmt.Sprintf("%x", sha256.Sum256(body))
		}
		objects[key] = obj
	}
	return &archive.Store{Bucket: fixture, Name: "nexora-test", Region: "cn-hangzhou", Prefix: "prod/videos", TempDir: t.TempDir()}
}

func TestNexoraArchiveSubmissionThroughExport(t *testing.T) {
	for _, tc := range []struct {
		name, path, action, platform, body string
	}{
		{"standard", "/v1/videos", constant.TaskActionImageToVideo, "video-test",
			`{"model":"plugin-model","prompt":"a landscape","seconds":8,"ratio":"16:9","images":["data:image/png;base64,aW1hZ2U="],"api_key":"never-persist-this"}`},
		{"native", "/api/v1/services/aigc/video-generation/video-synthesis", constant.TaskActionImageToVideo, "alibaba",
			`{"model":"happywan-prime","input":{"prompt":"a landscape","media":[{"type":"first_frame","url":"data:image/png;base64,aW1hZ2U="}]},"parameters":{"duration":8,"ratio":"16:9"},"api_key":"never-persist-this"}`},
		{"new_route", "/future/render", "video_extension", "future-video",
			`{"prompt":"a landscape","ratio":"16:9","first_frame_image":"data:image/png;base64,aW1hZ2U="}`},
		{"artifact_only", "/future/jobs", "generate", "google",
			`{"instances":[{"prompt":"a landscape","image":{"bytesBase64Encoded":"aW1hZ2U=","mimeType":"image/png"}}],"parameters":{"aspectRatio":"16:9"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testArchiveSubmission(t, tc.path, tc.action, tc.platform, tc.body)
		})
	}
}

func testArchiveSubmission(t *testing.T, path, action, platform, body string) {
	t.Helper()
	oldDB, oldArchive, oldLogs := model.DB, nexoraArchive, common.LogConsumeEnabled
	t.Cleanup(func() { model.DB, nexoraArchive, common.LogConsumeEnabled = oldDB, oldArchive, oldLogs })
	model.DB, _ = openTaskDialectDatabase(t, &model.Task{}, &model.NexoraArchive{}, &model.User{}, &model.Channel{})
	common.LogConsumeEnabled = false
	dir := filepath.Join(t.TempDir(), "local")
	key := bytes.Repeat([]byte{7}, 32)
	spool, err := archive.OpenSpool(dir, key, 1<<20)
	require.NoError(t, err)
	a := &videoArchive{store: localArchiveStore(t), groups: archiveScope("internal"), spool: spool, handoffs: make(chan struct{}, 1), candidates: make(chan struct{}, 1)}
	nexoraArchive = a
	c := taskSubmissionTestContext()
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Request.Header.Set("Authorization", "Bearer secret")
	var events []string
	info := taskSubmissionRelayInfo(&taskSubmissionTestBilling{events: &events})
	assert.Nil(t, beginVideoArchive(c, info))
	info.UsingGroup = "internal"
	if platform == "future-video" {
		info.TokenGroup, info.UsingGroup = "auto", "auto"
	}
	outcome, taskErr := executeTaskSubmissionWith(c, info, func(c *gin.Context, info *relaycommon.RelayInfo) (*relay.TaskSubmitResult, *dto.TaskError) {
		body, readErr := io.ReadAll(c.Request.Body)
		require.NoError(t, readErr)
		assert.Contains(t, string(body), "a landscape")
		info.UsingGroup = "internal"
		info.Action = action
		if platform == "alibaba" || platform == "google" {
			plugin, ok := pluginruntime.DefaultRegistry.Get(platform)
			require.True(t, ok)
			c.Set(pluginruntime.ContextKeyPinnedPlugin, pluginruntime.PinnedPlugin{Plugin: plugin})
		}
		return &relay.TaskSubmitResult{UpstreamTaskID: "provider-only", Platform: constant.TaskPlatform(platform)}, nil
	})
	require.Nil(t, taskErr)
	require.NotNil(t, outcome)
	common.CleanupBodyStorage(c)
	task := outcome.Task
	complete := func() {
		task.Status = model.TaskStatusSuccess
		task.FinishTime = 123
		if taskHasPluginExecution(task) {
			allowPrivateTaskMediaTest(t)
			previousCache := common.MemoryCacheEnabled
			common.MemoryCacheEnabled = false
			t.Cleanup(func() { common.MemoryCacheEnabled = previousCache })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "video/mp4")
				_, _ = io.WriteString(w, "video")
			}))
			t.Cleanup(server.Close)
			channelType := constant.ChannelTypeAli
			if platform == "google" {
				channelType = constant.ChannelTypeGemini
				task.SetData(map[string]any{"response": map[string]any{"generateVideoResponse": map[string]any{
					"generatedSamples": []any{map[string]any{"video": map[string]any{"uri": server.URL}}},
				}}})
			} else {
				task.SetData(map[string]any{"output": map[string]any{"task_status": "SUCCEEDED", "video_url": server.URL}})
			}
			require.NoError(t, model.DB.Create(&model.Channel{Id: task.ChannelId, Name: platform, Key: "fixture", BaseURL: &server.URL, Type: channelType, Status: common.ChannelStatusEnabled}).Error)
		} else {
			task.PrivateData.ResultURL = "data:video/mp4;base64,dmlkZW8="
		}
		require.NoError(t, model.DB.Save(task).Error)
	}
	// Restart between acceptance and material upload, using only the local spool.
	recovered, err := archive.OpenSpool(dir, key, 1<<20)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	first := true
	recovered.Run(ctx, func(_ context.Context, captured archive.Capture) error {
		first = false
		defer cancel()
		if platform == "google" {
			require.ErrorIs(t, a.upload(t.Context(), captured), archive.ErrAwaitingResult)
			items, err := model.PendingNexoraArchives(t.Context(), time.Now().Unix(), 10)
			require.NoError(t, err)
			require.Empty(t, items)
			complete()
		}
		require.NoError(t, a.upload(t.Context(), captured))
		require.NoError(t, a.upload(t.Context(), captured))
		return nil
	})
	require.False(t, first)
	items, err := model.PendingNexoraArchives(t.Context(), time.Now().Unix(), 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	if task.Status != model.TaskStatusSuccess {
		complete()
	}
	require.NoError(t, a.process(t.Context(), items[0]))
	var entry model.NexoraArchive
	require.NoError(t, model.DB.First(&entry, items[0].ID).Error)
	require.Equal(t, model.NexoraArchiveComplete, entry.Status, entry.LastError)
	dest := filepath.Join(t.TempDir(), "task.zip")
	day := time.Unix(task.SubmitTime, 0).UTC().Format("2006/01/02")
	root := "prod/videos/" + day + "/" + task.TaskID + "/"
	for _, file := range []string{"inputs/001.png", "inputs/index.json", "outputs/001.mp4", "manifest.json"} {
		_, err := a.store.Inspect(t.Context(), root+file)
		require.NoError(t, err, file)
	}
	require.NoError(t, a.store.Export(t.Context(), task.UserId, []string{task.TaskID}, dest, archive.ExportOptions{Day: day}))
	z, err := zip.OpenReader(dest)
	require.NoError(t, err)
	defer z.Close()
	files := map[string]string{}
	for _, file := range z.File {
		reader, openErr := file.Open()
		require.NoError(t, openErr)
		data, readErr := io.ReadAll(reader)
		require.NoError(t, readErr)
		require.NoError(t, reader.Close())
		files[filepath.Base(file.Name)] = string(data)
	}
	assert.Equal(t, "image", files["图片1.png"])
	assert.Equal(t, "video", files["成片.mp4"])
	assert.Equal(t, "a landscape", files["提示词.txt"])
	assert.NotContains(t, files["信息.json"], "never-persist-this")
	assert.NotContains(t, files["信息.json"], "provider-only")
	assert.Contains(t, files["信息.json"], "16:9")
	require.Error(t, a.store.Export(t.Context(), task.UserId+1, []string{task.TaskID}, dest+".zip", archive.ExportOptions{Day: day}))
}

func TestNexoraArchiveNonVideoTasks(t *testing.T) {
	oldArchive := nexoraArchive
	t.Cleanup(func() { nexoraArchive = oldArchive })
	dir := filepath.Join(t.TempDir(), "queue")
	spool, err := archive.OpenSpool(dir, make([]byte, 32), 1<<20)
	require.NoError(t, err)
	a := &videoArchive{store: localArchiveStore(t), groups: archiveScope("internal"), spool: spool, handoffs: make(chan struct{}, 1), candidates: make(chan struct{}, 1)}
	nexoraArchive = a
	info := &relaycommon.RelayInfo{UsingGroup: "internal"}
	for _, path := range []string{"/v1/images/generations", "/pg/images/edits", "/v1/audio/speech", "/v1/responses", "/v1/chat/completions"} {
		c := taskSubmissionTestContext()
		c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"prompt":"private"}`))
		require.Nil(t, beginVideoArchive(c, info))
	}
	task := setupPrivateChannelMediaTest(t)
	task.Group = "internal"
	task.SubmitTime = time.Now().Unix()
	for _, action := range []string{"t2i", "i2i", "video_to_image", "text_to_audio", "audio_to_text"} {
		c := taskSubmissionTestContext()
		c.Request = httptest.NewRequest(http.MethodPost, "/custom/generate", strings.NewReader(`{"prompt":"private"}`))
		request := beginVideoArchive(c, info)
		require.NotNil(t, request)
		task.Action = action
		request.commit(task)
		require.NoError(t, request.reader.Close())
		common.CleanupBodyStorage(c)
	}
	c := taskSubmissionTestContext()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(`{"prompt":"private"}`))
	info.TokenGroup = "auto"
	request := beginVideoArchive(c, info)
	require.NotNil(t, request)
	task.Action, task.Group = constant.TaskActionTextToVideo, "outside"
	request.commit(task)
	require.NoError(t, request.reader.Close())
	common.CleanupBodyStorage(c)
	task.Group = "internal"
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, files)

	// Unknown actions with no video artifact never touch object storage or
	// the archive status table, even when resuming a capture after a restart.
	task.Action = "generate"
	task.SetData(map[string]any{"response": map[string]any{}})
	require.NoError(t, model.DB.Save(task).Error)
	a.store = nil
	capture := archive.Capture{ID: task.ID, UserID: task.UserId, ChannelID: task.ChannelId, TaskID: task.TaskID, Group: task.Group, WaitForVideo: true, Replay: true}
	require.NoError(t, a.upload(t.Context(), capture))
	task.Status = model.TaskStatusFailure
	require.NoError(t, model.DB.Save(task).Error)
	require.NoError(t, a.upload(t.Context(), capture))
}

func TestNexoraArchiveInputRecovery(t *testing.T) {
	store := localArchiveStore(t)
	old := model.DB
	t.Cleanup(func() { model.DB = old })
	model.DB, _ = openTaskDialectDatabase(t, &model.Task{}, &model.NexoraArchive{})
	a := &videoArchive{store: store, groups: archiveScope("internal")}
	const day = "2026/12/20"
	created := time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC).Unix()
	for _, scenario := range []string{"missing", "replaced", "copied_metadata", "interrupted", "partial_url", "lost_index_ack", "foreign_input"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			task := &model.Task{TaskID: "task_recovery_" + scenario, UserId: 7, ChannelId: 3, Platform: "dreamina-cli", Group: "internal", Status: model.TaskStatusInProgress, SubmitTime: created + 2}
			task.SetData(map[string]any{"created_at": created})
			require.NoError(t, model.DB.Create(task).Error)
			c := archive.Capture{Day: day, ID: task.ID, UserID: task.UserId, ChannelID: task.ChannelId, TaskID: task.TaskID, Model: "seedance_2.5", Group: task.Group, Submitted: task.SubmitTime, ContentType: "application/json", Body: []byte(`{"images":["data:image/png;base64,aW1hZ2U=","data:image/png;base64,YmJi"]}`)}
			root, err := store.Root(day, task.TaskID)
			require.NoError(t, err)
			video, err := store.Save(ctx, root+"outputs/001.mp4", "video/mp4", strings.NewReader("video"), 16)
			require.NoError(t, err)

			switch scenario {
			case "interrupted", "partial_url", "lost_index_ack", "foreign_input":
				testInterruptedArchive(t, a, task, c, root, scenario)
			default:
				testChangedReference(t, a, task, c, root, scenario, created)
			}
			retained, err := store.Inspect(ctx, video.Key)
			require.NoError(t, err)
			assert.Equal(t, video, retained)
		})
	}
	due, err := model.PendingNexoraArchives(t.Context(), 1<<62, 100)
	require.NoError(t, err)
	assert.Empty(t, due)
}

func testInterruptedArchive(t *testing.T, a *videoArchive, task *model.Task, c archive.Capture, root, scenario string) {
	t.Helper()
	ctx, store := t.Context(), a.store
	first, second := root+"inputs/001.png", root+"inputs/002.png"
	indexed := scenario == "lost_index_ack" || scenario == "foreign_input"
	fail := &archiveUploadFault{Bucket: store.Bucket, stop: second}
	if indexed {
		fail.stop = root + "inputs/index.json"
	}
	store.Bucket = fail
	defer func() { store.Bucket = fail.Bucket }()
	if scenario == "partial_url" {
		// The source expired, and its extension never matched the stored type.
		c.Body = []byte(`{"images":["https://example.invalid/expired.jpg","data:image/png;base64,YmJi"]}`)
		_, err := store.SaveReference(ctx, c, 1, "image/png", strings.NewReader("image"), 16)
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, a.upload(ctx, c), io.ErrUnexpectedEOF)
	}
	fail.stop = ""
	original, err := store.Inspect(ctx, first)
	require.NoError(t, err)
	task.Status = model.TaskStatusFailure
	task.SetData(map[string]any{"status": "failed"})
	require.NoError(t, model.DB.Save(task).Error)
	c.Replay = true
	if scenario == "foreign_input" {
		fail.Bucket.(*localArchiveBucket).replace(t, second, []byte("unrelated"), false)
	}
	if !indexed {
		_, err = store.Save(ctx, second, "image/png", strings.NewReader("unrelated"), 16)
		require.NoError(t, err)
	}
	other, err := store.Inspect(ctx, second)
	require.NoError(t, err)
	require.NoError(t, a.upload(ctx, c))
	require.NoError(t, a.upload(ctx, c))
	var item model.NexoraArchive
	require.NoError(t, model.DB.Where("task_row_id = ?", task.ID).First(&item).Error)
	assert.Equal(t, model.NexoraArchiveCleanupPending, item.Status)
	assert.Equal(t, "upload_interrupted", item.LastError)
	assert.Equal(t, root+"inputs/index.json", item.InputKey)
	assert.Zero(t, item.NextAttempt)
	remaining, err := store.Inspect(ctx, second)
	require.NoError(t, err)
	assert.Equal(t, other, remaining)
	remaining, err = store.Inspect(ctx, first)
	require.NoError(t, err)
	assert.Equal(t, original, remaining)
	_, err = store.LoadInput(ctx, task.UserId, task.TaskID, c.Day)
	if indexed {
		require.NoError(t, err)
	} else {
		require.Error(t, err)
	}
}

func testChangedReference(t *testing.T, a *videoArchive, task *model.Task, c archive.Capture, root, scenario string, created int64) {
	t.Helper()
	store, ctx := a.store, t.Context()
	first, marker := root+"inputs/001.png", root+"inputs/verified.json"
	require.NoError(t, a.upload(ctx, c))
	fixture := store.Bucket.(*localArchiveBucket)
	if scenario == "missing" {
		fixture.replace(t, first, nil, false)
	} else {
		fixture.replace(t, first, []byte("other"), scenario == "copied_metadata")
	}
	task.Status = model.TaskStatusSuccess
	task.FinishTime = created + 60
	task.SetData(map[string]any{"created_at": created, "storage": "oss", "video_count": 1})
	require.NoError(t, model.DB.Save(task).Error)
	var item model.NexoraArchive
	require.NoError(t, model.DB.Where("task_row_id = ?", task.ID).First(&item).Error)
	require.NoError(t, a.process(ctx, item))
	require.NoError(t, model.DB.First(&item, item.ID).Error)
	assert.Equal(t, model.NexoraArchivePending, item.Status)
	assert.Equal(t, "verify_reference", item.LastError)
	assert.Positive(t, item.NextAttempt)
	_, err := store.Inspect(ctx, marker)
	require.Error(t, err)
	_, err = store.Load(ctx, task.UserId, task.TaskID, c.Day)
	require.Error(t, err)
	if scenario != "missing" {
		fixture.replace(t, first, nil, false)
	}
	_, err = store.SaveReference(ctx, c, 1, "image/png", strings.NewReader("image"), 16)
	require.NoError(t, err)
	require.NoError(t, a.process(ctx, item))
	require.NoError(t, model.DB.First(&item, item.ID).Error)
	assert.Equal(t, model.NexoraArchiveComplete, item.Status)
	_, err = store.Inspect(ctx, marker)
	require.NoError(t, err)
}

type archiveUploadFault struct {
	archive.Bucket
	stop string
}

func (b *archiveUploadFault) PutObject(key string, body io.Reader, opts ...oss.Option) error {
	if key != b.stop {
		return b.Bucket.PutObject(key, body, opts...)
	}
	if strings.HasSuffix(key, "/index.json") {
		if err := b.Bucket.PutObject(key, body, opts...); err != nil {
			return err
		}
	}
	return io.ErrUnexpectedEOF
}

func TestNexoraArchiveTerminalStates(t *testing.T) {
	old := model.DB
	t.Cleanup(func() { model.DB = old })
	model.DB, _ = openTaskDialectDatabase(t, &model.Task{}, &model.NexoraArchive{}, &model.Channel{})
	a := &videoArchive{store: localArchiveStore(t), groups: archiveScope("internal")}
	ctx := t.Context()
	for _, tc := range []struct {
		name, source, status, reason string
	}{
		{"retry", "data:image/png;base64,aW1hZ2U=", model.NexoraArchiveComplete, ""},
		{"replay", "http://127.0.0.1/expired", model.NexoraArchiveComplete, ""},
		{"failed", "data:image/png;base64,aW1hZ2U=", model.NexoraArchiveCleanupPending, "not_generated"},
		{"replaced_index", "data:image/png;base64,aW1hZ2U=", model.NexoraArchiveCleanupPending, "not_generated"},
		{"discarded", "data:image/png;base64,aW1hZ2U=", model.NexoraArchiveCleanupPending, "result_discarded"},
		{"restricted", "http://127.0.0.1/input.png", model.NexoraArchiveFailed, "incomplete_references"},
		{"private", "asset://privateImage", model.NexoraArchiveFailed, "incomplete_references"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const day = "2026/12/20"
			created := time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC).Unix()
			task := &model.Task{TaskID: "task_" + tc.name, UserId: 7, ChannelId: 3, Platform: "dreamina-cli", Group: "internal", Status: model.TaskStatusInProgress, SubmitTime: created + 2}
			task.SetData(map[string]any{"created_at": created})
			require.NoError(t, model.DB.Create(task).Error)
			c := archive.Capture{ID: task.ID, UserID: task.UserId, ChannelID: task.ChannelId, TaskID: task.TaskID, Model: "seedance_2.5", Group: task.Group, Submitted: time.Now().Unix(), ContentType: "application/json", Body: []byte(fmt.Sprintf(`{"images":[%q],"prompt":"a scene"}`, tc.source))}
			if tc.name == "replay" {
				c.Replay = true
				root, err := a.store.Root(day, task.TaskID)
				require.NoError(t, err)
				_, err = a.store.Save(ctx, root+"inputs/001.png", "image/png", strings.NewReader("image"), 10)
				require.NoError(t, err)
			}
			require.NoError(t, a.upload(ctx, c))
			var item model.NexoraArchive
			require.NoError(t, model.DB.Where("task_row_id = ?", task.ID).First(&item).Error)
			marker := a.store.Prefix + "/" + day + "/" + task.TaskID + "/inputs/verified.json"
			_, err := a.store.Inspect(ctx, marker)
			require.Error(t, err)
			m, err := a.store.LoadInput(ctx, task.UserId, task.TaskID, day)
			require.NoError(t, err)
			require.Len(t, m.Materials, 1)
			switch tc.name {
			case "failed", "replaced_index":
				task.Status = model.TaskStatusFailure
				if tc.name == "replaced_index" {
					a.store.Bucket.(*localArchiveBucket).replace(t, item.InputKey, []byte("another upload"), false)
				}
			case "discarded":
				task.PrivateData.ResultDiscarded = true
			default:
				task.Status = model.TaskStatusSuccess
			}
			require.NoError(t, model.DB.Save(task).Error)
			if tc.name == "retry" {
				require.NoError(t, a.process(ctx, item))
				require.NoError(t, model.DB.First(&item, item.ID).Error)
				require.Equal(t, model.NexoraArchivePending, item.Status)
				assert.Equal(t, 1, item.Attempts)
				assert.Positive(t, item.NextAttempt)
				assert.Equal(t, "video_transfer", item.LastError)
				_, err = a.store.Inspect(ctx, marker)
				require.Error(t, err)
			}
			key := "prod/videos/2026/12/20/" + task.TaskID + "/outputs/001.mp4"
			if task.Status == model.TaskStatusSuccess {
				require.NoError(t, a.store.Bucket.PutObject(key, strings.NewReader("video"), oss.ObjectACL(oss.ACLPrivate), oss.ForbidOverWrite(true), oss.ContentType("video/mp4"), oss.Meta("sha256", fmt.Sprintf("%x", sha256.Sum256([]byte("video"))))))
				urls := []string{"https://nexora-test.oss-cn-hangzhou.aliyuncs.com/" + key + "?signature=sensitive"}
				if tc.name == "retry" {
					task.SetData(map[string]any{"created_at": created, "video_count": 2, "video_urls": urls})
					_, reason, incomplete := a.finish(ctx, task, item.InputKey)
					require.ErrorIs(t, incomplete, errArchiveMedia)
					assert.Equal(t, "incomplete_videos", reason)
					_, err = a.store.Inspect(ctx, marker)
					require.Error(t, err)
					_, err = a.store.Load(ctx, task.UserId, task.TaskID, day)
					require.Error(t, err)
				}
				task.SetData(map[string]any{"created_at": created, "video_count": 1, "video_urls": urls})
				require.NoError(t, model.DB.Save(task).Error)
			}
			require.NoError(t, a.process(ctx, item))
			require.NoError(t, model.DB.First(&item, item.ID).Error)
			require.Equal(t, tc.status, item.Status, item.LastError)
			assert.Equal(t, tc.reason, item.LastError)
			_, err = a.store.Inspect(ctx, marker)
			if tc.status != model.NexoraArchiveComplete {
				require.Error(t, err)
				require.Error(t, a.store.Export(ctx, task.UserId, []string{task.TaskID}, filepath.Join(t.TempDir(), "incomplete.zip"), archive.ExportOptions{Day: day}))
				if tc.status == model.NexoraArchiveCleanupPending {
					// A late spool replay must not reopen the task or change its reason.
					c.Day, c.Replay = day, true
					require.NoError(t, a.upload(ctx, c))
					require.NoError(t, model.DB.First(&item, item.ID).Error)
					require.Equal(t, tc.status, item.Status)
					assert.Equal(t, tc.reason, item.LastError)
					assert.Zero(t, item.NextAttempt)
					assert.Zero(t, item.Attempts)
					obj, err := a.store.Inspect(ctx, m.Materials[0].Object.Key)
					require.NoError(t, err)
					assert.Equal(t, m.Materials[0].Object, obj)
					if tc.name == "replaced_index" {
						index, err := a.store.Inspect(ctx, item.InputKey)
						require.NoError(t, err)
						assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("another upload"))), index.SHA256)
					} else {
						retained, err := a.store.LoadInput(ctx, task.UserId, task.TaskID, day)
						require.NoError(t, err)
						assert.Equal(t, m, retained)
					}
				}
				return
			}
			require.NoError(t, err)
			final, err := a.store.Load(ctx, task.UserId, task.TaskID, day)
			require.NoError(t, err)
			require.Len(t, final.Videos, 1)
			assert.Equal(t, key, final.Videos[0].Key)
			r, err := a.store.Bucket.GetObject(marker)
			require.NoError(t, err)
			defer r.Close()
			data, err := io.ReadAll(r)
			require.NoError(t, err)
			ref := m.Materials[0].Object
			assert.JSONEq(t, fmt.Sprintf(`{"task_id":%q,"sha256":[%q],"files":[{"name":"001.png","size":5,"etag":"\"%s\""}]}`, task.TaskID, ref.SHA256, ref.SHA256), string(data))
		})
	}
}

// Real OSS SDK requests against the local server. The historical object is
// already in place. Its signed URL has expired, and the gateway recorded
// the job on the UTC day after it was admitted by the bridge.
func TestNexoraArchiveLegacyExport(t *testing.T) {
	s := localArchiveStore(t)
	ctx := t.Context()
	const bridgeID = "7ad51284-4c4f-40cb-84c4-aeaad2f99e96"
	const prefix = "prod/videos/2026/11/12/"
	const host = "https://nexora-test.oss-cn-hangzhou.aliyuncs.com/"
	created := time.Date(2026, 11, 12, 23, 59, 59, 0, time.UTC).Unix()
	task := &model.Task{
		ID: 51, UserId: 8, ChannelId: 3, Platform: "dreamina-cli", TaskID: "task_legacy", Status: model.TaskStatusSuccess,
		SubmitTime: created + 2, FinishTime: created + 123,
		Properties:  model.Properties{OriginModelName: "seedance_2.5", Input: "do not guess the missing prompt"},
		PrivateData: model.TaskPrivateData{UpstreamTaskID: bridgeID},
	}
	opts := archive.ExportOptions{Lookup: func(context.Context, int, string) (*model.Task, error) { return task, nil }}
	put := func(key, mt, data string) {
		t.Helper()
		require.NoError(t, s.Bucket.PutObject(key, strings.NewReader(data), oss.ObjectACL(oss.ACLPrivate), oss.ForbidOverWrite(true), oss.ContentType(mt), oss.Meta("sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(data))))))
	}
	root := prefix + task.TaskID + "/"
	first := root + "outputs/001.mp4"
	second := root + "outputs/002.mp4"
	put(first, "video/mp4", "first")
	put(second, "video/mp4", "second")
	urls := []string{host + first + "?Expires=1&Signature=expired", host + second + "?Expires=1&Signature=expired"}
	receipt := map[string]any{"object": "video", "status": "completed", "storage": "oss", "created_at": created, "id": bridgeID, "video_count": 2, "video_urls": urls}
	task.SetData(receipt)
	dest := filepath.Join(t.TempDir(), "videos.zip")
	ids := []string{task.TaskID}
	require.NoError(t, s.Export(ctx, 8, ids, dest, opts))
	z, err := zip.OpenReader(dest)
	require.NoError(t, err)
	files := map[string]string{}
	for _, file := range z.File {
		r, err := file.Open()
		require.NoError(t, err)
		b, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		files[file.Name] = string(b)
	}
	require.NoError(t, z.Close())
	require.Len(t, files, 3)
	assert.Equal(t, "first", files["51_seedance_2.5/成片.mp4"])
	assert.Equal(t, "second", files["51_seedance_2.5/成片2.mp4"])
	var info map[string]any
	require.NoError(t, common.UnmarshalJsonStr(files["51_seedance_2.5/信息.json"], &info))
	assert.Equal(t, "video_only", info["archive_mode"])
	assert.NotContains(t, info, "prompt")
	assert.NotContains(t, info, "materials")
	assert.NotContains(t, files["51_seedance_2.5/信息.json"], "Signature")
	_, err = s.Inspect(ctx, root+"manifest.json")
	require.Error(t, err, "historical export must not write a new manifest")
	reject := func(user int, options archive.ExportOptions) {
		t.Helper()
		p := filepath.Join(t.TempDir(), "invalid.zip")
		require.Error(t, s.Export(ctx, user, ids, p, options))
		require.NoFileExists(t, p)
	}
	reject(9, opts)
	reject(8, archive.ExportOptions{Day: "2026/11/12"})
	receipt["video_url"] = host + second
	task.SetData(receipt)
	reject(8, opts)
	receipt["video_url"] = host + first + "?Expires=42"
	task.SetData(receipt)
	require.NoError(t, s.Export(ctx, 8, ids, filepath.Join(t.TempDir(), "resigned.zip"), opts))
	delete(receipt, "video_url")
	receipt["video_urls"] = []string{host + prefix + "task_different/outputs/001.mp4", urls[1]}
	task.SetData(receipt)
	reject(8, opts)
	receipt["video_urls"] = urls[:1]
	task.SetData(receipt)
	reject(8, opts)
	oldKey := prefix + bridgeID + "/outputs/001.mp4"
	put(oldKey, "video/mp4", "older")
	delete(receipt, "video_urls")
	receipt["video_count"] = 1
	receipt["video_url"] = host + oldKey + "?Expires=1"
	task.SetData(receipt)
	require.NoError(t, s.Export(ctx, 8, ids, filepath.Join(t.TempDir(), "uuid.zip"), opts))
	task.PrivateData.UpstreamTaskID = "another"
	reject(8, opts)
	task.PrivateData.UpstreamTaskID = bridgeID
	receipt["video_url"] = urls[0]
	task.SetData(receipt)
	put(root+"inputs/index.json", "application/json", "{}")
	reject(8, opts)
	put(root+"manifest.json", "application/json", "broken")
	reject(8, opts)
}
