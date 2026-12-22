package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDisabledTaskArtifactStoreHasNoStorageBehavior(t *testing.T) {
	store := GetTaskArtifactStore()
	require.NotNil(t, store)
	assert.False(t, store.Enabled())

	task := &model.Task{TaskID: "task-disabled-store"}
	ref, err := store.Resolve(task, "video")
	require.NoError(t, err)
	assert.Nil(t, ref)

	ref, err = store.Persist(t.Context(), task, types.TaskArtifact{Key: "video", Type: "video"}, strings.NewReader("content"))
	assert.Nil(t, ref)
	assert.ErrorIs(t, err, ErrTaskArtifactStoreDisabled)
	assert.ErrorIs(t, store.Serve(&gin.Context{}, task, &StoredArtifactRef{Backend: "s3"}), ErrTaskArtifactStoreDisabled)
	assert.Same(t, store, GetTaskArtifactStore())
}

var _ TaskArtifactStore = disabledArtifactStore{}

func TestS3ArtifactStoreConfigurationCreatesEnabledStore(t *testing.T) {
	store, err := newS3ArtifactStore(system_setting.TaskArtifactStoreConfig{
		Mode:                system_setting.TaskArtifactStoreModeS3,
		S3Endpoint:          "http://127.0.0.1:9000",
		S3Bucket:            "task-artifacts",
		S3Region:            "cn-beijing",
		S3AccessKey:         "access-key",
		S3SecretKey:         "secret-key",
		S3Prefix:            "gateway",
		S3PresignTTLSeconds: 900,
	})
	require.NoError(t, err)
	assert.True(t, store.Enabled())
	assert.Equal(t, "gateway/tasks/task-1/video", taskArtifactObjectKey("gateway", "task-1", "video"))
}

func TestS3ArtifactStorePersistsResolvesAndServesRanges(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodPut:
			_, _ = io.Copy(io.Discard, request.Body)
			writer.WriteHeader(http.StatusOK)
		case http.MethodHead:
			writer.Header().Set("Content-Type", "video/mp4")
			writer.Header().Set("Content-Length", "5")
			writer.WriteHeader(http.StatusOK)
		case http.MethodGet:
			writer.Header().Set("Content-Type", "video/mp4")
			if request.Header.Get("Range") == "bytes=1-3" {
				writer.Header().Set("Content-Range", "bytes 1-3/5")
				writer.Header().Set("Content-Length", "3")
				writer.WriteHeader(http.StatusPartialContent)
				_, _ = writer.Write([]byte("ell"))
				return
			}
			writer.Header().Set("Content-Length", "5")
			_, _ = writer.Write([]byte("hello"))
		default:
			writer.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	store, err := newS3ArtifactStore(system_setting.TaskArtifactStoreConfig{
		Mode:                system_setting.TaskArtifactStoreModeS3,
		S3Endpoint:          server.URL,
		S3Bucket:            "task-artifacts",
		S3Region:            "cn-beijing",
		S3AccessKey:         "access-key",
		S3SecretKey:         "secret-key",
		S3Prefix:            "gateway",
		S3PresignTTLSeconds: 900,
	})
	require.NoError(t, err)
	task := &model.Task{TaskID: "task-range"}
	ref, err := store.Persist(t.Context(), task, types.TaskArtifact{Key: "video", Type: "video", MimeType: "video/mp4"}, strings.NewReader("hello"))
	require.NoError(t, err)
	assert.Equal(t, int64(5), ref.Size)
	resolved, err := store.Resolve(task, "video")
	require.NoError(t, err)
	assert.Equal(t, "video/mp4", resolved.MimeType)

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	context.Request.Header.Set("Range", "bytes=1-3")
	require.NoError(t, store.Serve(context, task, resolved))
	assert.Equal(t, http.StatusPartialContent, recorder.Code)
	assert.Equal(t, "ell", recorder.Body.String())
	assert.Equal(t, "bytes 1-3/5", recorder.Header().Get("Content-Range"))
	assert.Equal(t, "sandbox; default-src 'none'", recorder.Header().Get("Content-Security-Policy"))
	assert.Equal(t, "no-referrer", recorder.Header().Get("Referrer-Policy"))
	assert.Equal(t, "nosniff", recorder.Header().Get("X-Content-Type-Options"))

	headRecorder := httptest.NewRecorder()
	headContext, _ := gin.CreateTestContext(headRecorder)
	headContext.Request = httptest.NewRequest(http.MethodHead, "/", nil)
	require.NoError(t, store.Serve(headContext, task, resolved))
	assert.Equal(t, http.StatusOK, headRecorder.Code)
	assert.Equal(t, "5", headRecorder.Header().Get("Content-Length"))
	assert.Empty(t, headRecorder.Body.String())
}
