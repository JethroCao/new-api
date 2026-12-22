package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestVolcenginePrivateAssetClientUsesArkHMACAndParsesResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		require.Equal(t, http.MethodPost, request.Method)
		require.Equal(t, "/", request.URL.Path)
		require.Equal(t, "2024-01-01", request.URL.Query().Get("Version"))
		require.NotEmpty(t, request.Header.Get("X-Date"))
		require.NotEmpty(t, request.Header.Get("X-Content-Sha256"))
		require.Contains(t, request.Header.Get("Authorization"), "Credential=access-key/")
		require.Contains(t, request.Header.Get("Authorization"), "SignedHeaders=content-type;host;x-content-sha256;x-date")
		body, err := io.ReadAll(request.Body)
		require.NoError(t, err)

		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Query().Get("Action") {
		case "CreateAsset":
			assert.Contains(t, string(body), `"GroupId":"group-1"`)
			assert.Contains(t, string(body), `"AssetType":"Video"`)
			_, _ = writer.Write([]byte(`{"ResponseMetadata":{},"Result":{"Id":"asset-1"}}`))
		case "GetAsset":
			_, _ = writer.Write([]byte(`{"ResponseMetadata":{},"Result":{"Id":"asset-1","AssetType":"Video","Status":"Active","Name":"demo"}}`))
		case "DeleteAsset":
			_, _ = writer.Write([]byte(`{"ResponseMetadata":{},"Result":{}}`))
		default:
			writer.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()

	client, err := NewVolcenginePrivateAssetClient(system_setting.VolcengineAssetConfig{
		AccessKey:   "access-key",
		SecretKey:   "secret-key",
		Endpoint:    server.URL,
		Region:      "cn-beijing",
		Service:     "ark",
		ProjectName: "default",
		GroupID:     "group-1",
	}, server.Client())
	require.NoError(t, err)
	client.now = func() time.Time {
		return time.Date(2026, 12, 22, 12, 34, 56, 0, time.UTC)
	}

	assetID, err := client.Create(context.Background(), VolcenginePrivateAssetCreateRequest{
		URL:       "https://cdn.example.com/demo.mp4",
		AssetType: "Video",
		Name:      "demo",
	})
	require.NoError(t, err)
	assert.Equal(t, "asset-1", assetID)

	info, err := client.Get(context.Background(), assetID)
	require.NoError(t, err)
	assert.Equal(t, "asset-1", info.ID)
	assert.Equal(t, "Active", info.Status)
	assert.Equal(t, "demo", info.Name)

	require.NoError(t, client.Delete(context.Background(), assetID))
}

func TestNormalizeVolcenginePrivateAssetCreateRequest(t *testing.T) {
	normalized, err := normalizeVolcenginePrivateAssetCreateRequest(VolcenginePrivateAssetCreateRequest{
		URL:       " https://cdn.example.com/video.mp4 ",
		AssetType: " video ",
		Name:      " demo ",
	})
	require.NoError(t, err)
	assert.Equal(t, "https://cdn.example.com/video.mp4", normalized.URL)
	assert.Equal(t, "Video", normalized.AssetType)
	assert.Equal(t, "demo", normalized.Name)

	for _, request := range []VolcenginePrivateAssetCreateRequest{
		{URL: "file:///tmp/video.mp4", AssetType: "video"},
		{URL: "https://cdn.example.com/video.mp4", AssetType: "document"},
		{URL: "https://cdn.example.com/video.mp4", AssetType: "video", Name: strings.Repeat("a", 65)},
	} {
		assert.Error(t, func() error {
			_, err := normalizeVolcenginePrivateAssetCreateRequest(request)
			return err
		}())
	}
}

func TestNormalizeVolcenginePrivateAssetSourceModes(t *testing.T) {
	for _, mode := range []model.VolcenginePrivateAssetSourceMode{
		model.VolcenginePrivateAssetSourceModeURL,
		model.VolcenginePrivateAssetSourceModeTOS,
		model.VolcenginePrivateAssetSourceModeS3,
	} {
		source, err := normalizeVolcenginePrivateAssetSource(VolcenginePrivateAssetSource{
			Mode: mode,
			URL:  " https://cdn.example.com/video.mp4 ",
		})
		require.NoError(t, err)
		assert.Equal(t, mode, source.Mode)
		assert.Equal(t, "https://cdn.example.com/video.mp4", source.URL)
		assert.Equal(t, source.URL, source.Reference)
	}

	_, err := normalizeVolcenginePrivateAssetSource(VolcenginePrivateAssetSource{
		Mode: model.VolcenginePrivateAssetSourceMode("oss"),
		URL:  "https://cdn.example.com/video.mp4",
	})
	assert.ErrorContains(t, err, "url, tos, or s3")

	_, err = normalizeVolcenginePrivateAssetSource(VolcenginePrivateAssetSource{
		Mode:      model.VolcenginePrivateAssetSourceModeTOS,
		Reference: "tos://bucket/video.mp4",
	})
	assert.ErrorContains(t, err, "source url is required")
}

func TestVolcenginePrivateAssetSchemaCompatibility(t *testing.T) {
	dialect := os.Getenv("TEST_TASK_DB_DIALECT")
	var dialector gorm.Dialector
	switch dialect {
	case "", "sqlite":
		dialect = "sqlite"
		dialector = sqlite.Open(":memory:")
	case "mysql":
		require.NotEmpty(t, os.Getenv("TEST_MYSQL_DSN"))
		dialector = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
	case "postgres":
		require.NotEmpty(t, os.Getenv("TEST_POSTGRES_DSN"))
		dialector = postgres.New(postgres.Config{DSN: os.Getenv("TEST_POSTGRES_DSN"), PreferSimpleProtocol: true})
	default:
		t.Fatalf("unsupported test dialect %q", dialect)
	}
	db, err := gorm.Open(dialector, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("asset_test_%d_", time.Now().UnixNano())}})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	if dialect == "sqlite" {
		sqlDB.SetMaxOpenConns(1)
	}
	t.Cleanup(func() {
		_ = db.Migrator().DropTable(&model.VolcenginePrivateAsset{})
		_ = sqlDB.Close()
	})

	require.NoError(t, db.AutoMigrate(&model.VolcenginePrivateAsset{}))
	require.NoError(t, db.AutoMigrate(&model.VolcenginePrivateAsset{}))
	created := &model.VolcenginePrivateAsset{
		ChannelID:   1,
		AssetID:     "asset-schema-test",
		AssetType:   "Video",
		SourceMode:  model.VolcenginePrivateAssetSourceModeTOS,
		SourceRef:   "tos://bucket/video.mp4",
		ProjectName: "default",
		GroupID:     "group-1",
		Status:      model.VolcenginePrivateAssetStatusProcessing,
		SourceURL:   "https://cdn.example.com/video.mp4",
		CreatedAt:   1,
		UpdatedAt:   1,
	}
	require.NoError(t, db.Create(created).Error)
	var loaded model.VolcenginePrivateAsset
	require.NoError(t, db.First(&loaded, "asset_id = ?", created.AssetID).Error)
	assert.Equal(t, created.SourceURL, loaded.SourceURL)
	assert.Equal(t, created.SourceMode, loaded.SourceMode)
	assert.Equal(t, created.SourceRef, loaded.SourceRef)
	assert.Equal(t, created.Status, loaded.Status)
}
