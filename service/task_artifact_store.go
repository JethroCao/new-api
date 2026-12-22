package service

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gin-gonic/gin"
)

// StoredArtifactRef describes a persisted artifact object.
type StoredArtifactRef struct {
	Backend   string
	Bucket    string
	ObjectKey string
	MimeType  string
	Size      int64
}

// TaskArtifactStore is the persistence boundary for generated artifact bytes.
// types.TaskArtifact is re-exported by relay/channel as channel.TaskArtifact.
type TaskArtifactStore interface {
	Enabled() bool
	Resolve(task *model.Task, artifactKey string) (*StoredArtifactRef, error)
	Persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error)
	Serve(c *gin.Context, task *model.Task, ref *StoredArtifactRef) error
}

var ErrTaskArtifactStoreDisabled = errors.New("task artifact store is disabled")

type disabledArtifactStore struct{}

func (disabledArtifactStore) Enabled() bool {
	return false
}

func (disabledArtifactStore) Resolve(*model.Task, string) (*StoredArtifactRef, error) {
	return nil, nil
}

func (disabledArtifactStore) Persist(context.Context, *model.Task, types.TaskArtifact, io.Reader) (*StoredArtifactRef, error) {
	return nil, ErrTaskArtifactStoreDisabled
}

func (disabledArtifactStore) Serve(*gin.Context, *model.Task, *StoredArtifactRef) error {
	return ErrTaskArtifactStoreDisabled
}

type s3ArtifactStore struct {
	client *s3.Client
	bucket string
	prefix string
}

func (store *s3ArtifactStore) Enabled() bool {
	return store != nil && store.client != nil
}

func (store *s3ArtifactStore) Resolve(task *model.Task, artifactKey string) (*StoredArtifactRef, error) {
	if task == nil || strings.TrimSpace(artifactKey) == "" {
		return nil, nil
	}
	key := taskArtifactObjectKey(store.prefix, task.TaskID, artifactKey)
	output, err := store.client.HeadObject(context.Background(), &s3.HeadObjectInput{
		Bucket: aws.String(store.bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, err
	}
	return &StoredArtifactRef{
		Backend:   system_setting.TaskArtifactStoreModeS3,
		Bucket:    store.bucket,
		ObjectKey: key,
		MimeType:  aws.ToString(output.ContentType),
		Size:      aws.ToInt64(output.ContentLength),
	}, nil
}

func (store *s3ArtifactStore) Persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error) {
	if task == nil || strings.TrimSpace(task.TaskID) == "" || strings.TrimSpace(artifact.Key) == "" {
		return nil, errors.New("task artifact identity is required")
	}
	if content == nil {
		return nil, errors.New("task artifact content is required")
	}
	key := taskArtifactObjectKey(store.prefix, task.TaskID, artifact.Key)
	// The AWS SDK may rewind the request body while calculating its checksum.
	// Spool arbitrary readers to a private temporary file so streaming callers
	// do not need to provide an io.Seeker or hold the full artifact in memory.
	temporaryFile, err := os.CreateTemp("", "new-api-task-artifact-*")
	if err != nil {
		return nil, err
	}
	temporaryPath := temporaryFile.Name()
	defer os.Remove(temporaryPath)
	defer temporaryFile.Close()
	size, err := io.Copy(temporaryFile, content)
	if err != nil {
		return nil, err
	}
	if _, err := temporaryFile.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	input := &s3.PutObjectInput{
		Bucket:        aws.String(store.bucket),
		Key:           aws.String(key),
		Body:          temporaryFile,
		ContentLength: aws.Int64(size),
	}
	if artifact.MimeType != "" {
		input.ContentType = aws.String(artifact.MimeType)
	}
	if _, err := store.client.PutObject(ctx, input); err != nil {
		return nil, err
	}
	return &StoredArtifactRef{
		Backend:   system_setting.TaskArtifactStoreModeS3,
		Bucket:    store.bucket,
		ObjectKey: key,
		MimeType:  artifact.MimeType,
		Size:      size,
	}, nil
}

func (store *s3ArtifactStore) Serve(c *gin.Context, _ *model.Task, ref *StoredArtifactRef) error {
	if c == nil || ref == nil || ref.ObjectKey == "" {
		return errors.New("stored artifact reference is required")
	}
	rangeHeader := strings.TrimSpace(c.GetHeader("Range"))
	if c.Request.Method == http.MethodHead && rangeHeader == "" {
		output, err := store.client.HeadObject(c.Request.Context(), &s3.HeadObjectInput{
			Bucket: aws.String(store.bucket),
			Key:    aws.String(ref.ObjectKey),
		})
		if err != nil {
			return err
		}
		mimeType := ref.MimeType
		if mimeType == "" {
			mimeType = aws.ToString(output.ContentType)
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		setStoredArtifactResponseHeaders(c, mimeType, aws.ToInt64(output.ContentLength), "", aws.ToString(output.ETag), output.LastModified, aws.ToString(output.ContentDisposition))
		c.Status(http.StatusOK)
		return nil
	}
	input := &s3.GetObjectInput{
		Bucket: aws.String(store.bucket),
		Key:    aws.String(ref.ObjectKey),
	}
	if rangeHeader != "" {
		input.Range = aws.String(rangeHeader)
	}
	output, err := store.client.GetObject(c.Request.Context(), input)
	if err != nil {
		return err
	}
	defer output.Body.Close()
	mimeType := ref.MimeType
	if mimeType == "" {
		mimeType = aws.ToString(output.ContentType)
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	status := http.StatusOK
	contentRange := ""
	if output.ContentRange != nil {
		status = http.StatusPartialContent
		contentRange = aws.ToString(output.ContentRange)
	}
	contentLength := aws.ToInt64(output.ContentLength)
	setStoredArtifactResponseHeaders(c, mimeType, contentLength, contentRange, aws.ToString(output.ETag), output.LastModified, aws.ToString(output.ContentDisposition))
	if c.Request.Method == http.MethodHead {
		c.Status(status)
		return nil
	}
	c.DataFromReader(status, contentLength, mimeType, output.Body, nil)
	return nil
}

func setStoredArtifactResponseHeaders(c *gin.Context, mimeType string, contentLength int64, contentRange, etag string, lastModified *time.Time, contentDisposition string) {
	if etag != "" {
		c.Header("ETag", etag)
	}
	if lastModified != nil {
		c.Header("Last-Modified", lastModified.UTC().Format(http.TimeFormat))
	}
	if contentDisposition != "" {
		c.Header("Content-Disposition", contentDisposition)
	}
	c.Header("Cache-Control", "private, max-age=0, no-store")
	c.Header("Content-Security-Policy", "sandbox; default-src 'none'")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	if contentRange != "" {
		c.Header("Content-Range", contentRange)
	}
	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Type", mimeType)
	c.Header("Content-Length", strconv.FormatInt(contentLength, 10))
}

func taskArtifactObjectKey(prefix, taskID, artifactKey string) string {
	sanitize := func(value string) string {
		var builder strings.Builder
		for _, character := range value {
			if (character >= 'a' && character <= 'z') ||
				(character >= 'A' && character <= 'Z') ||
				(character >= '0' && character <= '9') || character == '-' || character == '_' || character == '.' {
				builder.WriteRune(character)
			} else {
				builder.WriteByte('_')
			}
		}
		return builder.String()
	}
	parts := []string{strings.TrimRight(prefix, "/"), "tasks", sanitize(taskID), sanitize(artifactKey)}
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			result = append(result, part)
		}
	}
	return strings.Join(result, "/")
}

func newS3ArtifactStore(configValue system_setting.TaskArtifactStoreConfig) (TaskArtifactStore, error) {
	if err := system_setting.ValidateTaskArtifactStoreConfig(configValue); err != nil {
		return nil, err
	}
	if configValue.Mode != system_setting.TaskArtifactStoreModeS3 {
		return &disabledArtifactStore{}, nil
	}
	baseEndpoint := configValue.S3Endpoint
	awsConfig := aws.Config{
		Region:      configValue.S3Region,
		Credentials: credentials.NewStaticCredentialsProvider(configValue.S3AccessKey, configValue.S3SecretKey, ""),
		HTTPClient:  http.DefaultClient,
	}
	client := s3.NewFromConfig(awsConfig, func(options *s3.Options) {
		options.BaseEndpoint = aws.String(baseEndpoint)
		options.UsePathStyle = true
	})
	return &s3ArtifactStore{client: client, bucket: configValue.S3Bucket, prefix: configValue.S3Prefix}, nil
}

var taskArtifactStore TaskArtifactStore = &disabledArtifactStore{}
var taskArtifactStoreOnce sync.Once

func initializeTaskArtifactStore() {
	configValue := system_setting.LoadTaskArtifactStoreConfig()
	if configValue.Mode == system_setting.TaskArtifactStoreModeS3 {
		store, err := newS3ArtifactStore(configValue)
		if err != nil {
			common.SysError(common.LogText("failed to initialize task artifact S3 storage: %s; using upstream proxying", err.Error()))
			return
		}
		taskArtifactStore = store
	}
}

// GetTaskArtifactStore returns the process-wide artifact storage backend.
// Configuration is loaded lazily after .env has been read by main.
func GetTaskArtifactStore() TaskArtifactStore {
	taskArtifactStoreOnce.Do(initializeTaskArtifactStore)
	return taskArtifactStore
}
