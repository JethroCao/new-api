package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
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

type volcengineRoundTripFunc func(*http.Request) (*http.Response, error)

func (fn volcengineRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return fn(request)
}

func volcengineJSONResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func setupVolcenginePrivateAssetTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.VolcenginePrivateAsset{}))

	previousDB := model.DB
	model.DB = db
	t.Cleanup(func() {
		model.DB = previousDB
		_ = sqlDB.Close()
	})
	return db
}

func setVolcengineAssetTestEnv(t *testing.T, projectName string) {
	t.Helper()
	t.Setenv(system_setting.VolcengineAssetAccessKeyEnv, "access-key")
	t.Setenv(system_setting.VolcengineAssetSecretKeyEnv, "secret-key")
	t.Setenv(system_setting.VolcengineAssetEndpointEnv, "https://ark.cn-beijing.volcengineapi.com")
	t.Setenv(system_setting.VolcengineAssetRegionEnv, "cn-beijing")
	t.Setenv(system_setting.VolcengineAssetProjectEnv, projectName)
	t.Setenv(system_setting.VolcengineAssetGroupEnv, "group-1")
}

func TestValidateVolcengineAssetConfig(t *testing.T) {
	valid := system_setting.VolcengineAssetConfig{
		AccessKey:   "access-key",
		SecretKey:   "secret-key",
		Endpoint:    system_setting.DefaultVolcengineAssetEndpoint,
		Region:      system_setting.DefaultVolcengineAssetRegion,
		Service:     system_setting.DefaultVolcengineAssetService,
		ProjectName: system_setting.DefaultVolcengineAssetProject,
		GroupID:     "group-1",
	}
	require.NoError(t, system_setting.ValidateVolcengineAssetConfig(valid))

	tests := []struct {
		name   string
		mutate func(*system_setting.VolcengineAssetConfig)
		match  string
	}{
		{name: "missing access key", mutate: func(config *system_setting.VolcengineAssetConfig) { config.AccessKey = "" }, match: "Access Key"},
		{name: "missing group", mutate: func(config *system_setting.VolcengineAssetConfig) { config.GroupID = "" }, match: "group ID"},
		{name: "endpoint query", mutate: func(config *system_setting.VolcengineAssetConfig) { config.Endpoint += "?token=secret" }, match: "query"},
		{name: "endpoint whitespace", mutate: func(config *system_setting.VolcengineAssetConfig) { config.Endpoint = " " + config.Endpoint }, match: "whitespace"},
		{name: "credential control", mutate: func(config *system_setting.VolcengineAssetConfig) { config.SecretKey = "secret\nkey" }, match: "secret key"},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			config := valid
			testCase.mutate(&config)
			assert.ErrorContains(t, system_setting.ValidateVolcengineAssetConfig(config), testCase.match)
		})
	}
}

func TestVolcenginePrivateAssetClientUsesArkHMACAndParsesResponses(t *testing.T) {
	fixedTime := time.Date(2026, 12, 22, 12, 34, 56, 0, time.UTC)
	expectedBody := `{"GroupId":"group-1","URL":"https://cdn.example.com/demo.mp4","Name":"demo","AssetType":"Video","ProjectName":"default"}`
	payloadSum := sha256.Sum256([]byte(expectedBody))
	expectedPayloadHash := hex.EncodeToString(payloadSum[:])
	canonicalRequest := strings.Join([]string{
		http.MethodPost,
		"/",
		"Action=CreateAsset&Version=2024-01-01",
		"content-type:application/json\nhost:ark.cn-beijing.volcengineapi.com\nx-content-sha256:" + expectedPayloadHash + "\nx-date:20261222T123456Z\n",
		"content-type;host;x-content-sha256;x-date",
		expectedPayloadHash,
	}, "\n")
	canonicalSum := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := "HMAC-SHA256\n20261222T123456Z\n20261222/cn-beijing/ark/request\n" + hex.EncodeToString(canonicalSum[:])
	hmacStep := func(key []byte, value string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(value))
		return h.Sum(nil)
	}
	signingKey := hmacStep(hmacStep(hmacStep(hmacStep([]byte("secret-key"), "20261222"), "cn-beijing"), "ark"), "request")
	expectedAuth := fmt.Sprintf(
		"HMAC-SHA256 Credential=access-key/20261222/cn-beijing/ark/request, SignedHeaders=content-type;host;x-content-sha256;x-date, Signature=%s",
		hex.EncodeToString(hmacStep(signingKey, stringToSign)),
	)

	var seenRequests int
	httpClient := &http.Client{
		Transport: volcengineRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			seenRequests++
			require.Equal(t, http.MethodPost, request.Method)
			require.Equal(t, "ark.cn-beijing.volcengineapi.com", request.Host)
			require.Equal(t, "2024-01-01", request.URL.Query().Get("Version"))
			require.Equal(t, "20261222T123456Z", request.Header.Get("X-Date"))
			body, err := io.ReadAll(request.Body)
			require.NoError(t, err)

			switch request.URL.Query().Get("Action") {
			case "CreateAsset":
				assert.Equal(t, expectedBody, string(body))
				assert.Equal(t, expectedPayloadHash, request.Header.Get("X-Content-Sha256"))
				assert.Equal(t, expectedAuth, request.Header.Get("Authorization"))
				return volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{"RequestId":"req-create"},"Result":{"Id":"asset-1"}}`), nil
			case "GetAsset":
				assert.Contains(t, string(body), `"ProjectName":"project-alpha"`)
				return volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{"RequestId":"req-get"},"Result":{"Id":"asset-1","AssetType":"Video","Status":"Active","Name":"demo"}}`), nil
			case "DeleteAsset":
				assert.Contains(t, string(body), `"ProjectName":"project-alpha"`)
				return volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{"RequestId":"req-delete"},"Result":{}}`), nil
			default:
				return volcengineJSONResponse(http.StatusBadRequest, `{}`), nil
			}
		}),
	}

	client, err := NewVolcenginePrivateAssetClient(system_setting.VolcengineAssetConfig{
		AccessKey:   "access-key",
		SecretKey:   "secret-key",
		Endpoint:    "https://ark.cn-beijing.volcengineapi.com",
		Region:      "cn-beijing",
		Service:     "ark",
		ProjectName: "default",
		GroupID:     "group-1",
	}, httpClient)
	require.NoError(t, err)
	client.now = func() time.Time { return fixedTime }

	assetID, err := client.Create(context.Background(), VolcenginePrivateAssetCreateRequest{
		URL:       "https://cdn.example.com/demo.mp4",
		AssetType: "Video",
		Name:      "demo",
	})
	require.NoError(t, err)
	assert.Equal(t, "asset-1", assetID)

	info, err := client.Get(context.Background(), assetID, "project-alpha")
	require.NoError(t, err)
	assert.Equal(t, "asset-1", info.ID)
	assert.Equal(t, "Active", info.Status)
	assert.Equal(t, "demo", info.Name)

	require.NoError(t, client.Delete(context.Background(), assetID, "project-alpha"))
	assert.Equal(t, 3, seenRequests)
}

func TestVolcenginePrivateAssetClientErrorParsingAndNoRedirects(t *testing.T) {
	tests := []struct {
		name         string
		response     *http.Response
		wantContains string
		wantNotFound bool
	}{
		{
			name:         "response metadata error on HTTP 200",
			response:     volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{"RequestId":"req-1","Error":{"Code":"InvalidParameter","Message":"bad url"}}}`),
			wantContains: "InvalidParameter: bad url",
		},
		{
			name:         "top-level ResourceNotFound error on HTTP 404",
			response:     volcengineJSONResponse(http.StatusNotFound, `{"ResponseMetadata":{"RequestId":"req-2"},"Error":{"Code":"ResourceNotFound","Message":"asset missing"}}`),
			wantContains: "HTTP 404: ResourceNotFound: asset missing",
			wantNotFound: true,
		},
		{
			name:         "dotted NotFound code on HTTP 400",
			response:     volcengineJSONResponse(http.StatusBadRequest, `{"ResponseMetadata":{"RequestId":"req-3","Error":{"Code":"InvalidAsset.NotFound","Message":"not found"}}}`),
			wantContains: "InvalidAsset.NotFound: not found",
			wantNotFound: true,
		},
		{
			name: "redirect is not followed",
			response: &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://evil.example.com/steal"}},
				Body:       io.NopCloser(bytes.NewBufferString("redirect")),
			},
			wantContains: "HTTP 302",
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			calls := 0
			client, err := NewVolcenginePrivateAssetClient(system_setting.VolcengineAssetConfig{
				AccessKey:   "access-key",
				SecretKey:   "secret-key",
				Endpoint:    "https://ark.cn-beijing.volcengineapi.com",
				Region:      "cn-beijing",
				Service:     "ark",
				ProjectName: "default",
				GroupID:     "group-1",
			}, &http.Client{
				Transport: volcengineRoundTripFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return testCase.response, nil
				}),
			})
			require.NoError(t, err)

			err = client.Delete(context.Background(), "asset-missing", "default")
			require.Error(t, err)
			assert.ErrorContains(t, err, testCase.wantContains)
			assert.Equal(t, testCase.wantNotFound, isVolcengineAssetNotFoundError(err))
			assert.Equal(t, 1, calls)
		})
	}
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
		{URL: "https:opaque-path", AssetType: "video"},
		{URL: "https://cdn.example.com/video.mp4\x7f", AssetType: "video"},
		{URL: "https://cdn.example.com/video.mp4", AssetType: "document"},
		{URL: "https://cdn.example.com/video.mp4", AssetType: "video", Name: strings.Repeat("a", 65)},
		{URL: "https://cdn.example.com/video.mp4", AssetType: "video", Name: "bad\x7fname"},
	} {
		_, err := normalizeVolcenginePrivateAssetCreateRequest(request)
		assert.Error(t, err)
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

	_, err = normalizeVolcenginePrivateAssetSource(VolcenginePrivateAssetSource{
		Mode:      model.VolcenginePrivateAssetSourceModeTOS,
		Reference: "tos://bucket/video.mp4",
		URL:       "https://cdn.example.com/video.mp4\x7f",
	})
	assert.ErrorContains(t, err, "control characters")
}

func TestVolcenginePrivateAssetLifecycleAndConcurrency(t *testing.T) {
	db := setupVolcenginePrivateAssetTestDB(t)
	setVolcengineAssetTestEnv(t, "proj-initial")

	var handler func(action string, body string) (*http.Response, error)
	previousFactory := newVolcenginePrivateAssetClient
	newVolcenginePrivateAssetClient = func(_ context.Context, _ int, config system_setting.VolcengineAssetConfig) (*volcenginePrivateAssetClient, error) {
		return NewVolcenginePrivateAssetClient(config, &http.Client{
			Transport: volcengineRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				bodyBytes, err := io.ReadAll(request.Body)
				require.NoError(t, err)
				return handler(request.URL.Query().Get("Action"), string(bodyBytes))
			}),
		})
	}
	t.Cleanup(func() { newVolcenginePrivateAssetClient = previousFactory })

	t.Run("create strips query secrets, get skips noop writes, honors stored project name, and supports asset URI lookup", func(t *testing.T) {
		longAssetID := "asset-" + strings.Repeat("x", 185) // total 191 bytes
		var createURLSeen, getProjectSeen, deleteProjectSeen string
		getStatus := "Active"
		getCalls := 0
		deleteCalls := 0

		handler = func(action, body string) (*http.Response, error) {
			switch action {
			case "CreateAsset":
				var payload map[string]string
				require.NoError(t, common.Unmarshal([]byte(body), &payload))
				createURLSeen = payload["URL"]
				return volcengineJSONResponse(http.StatusOK, fmt.Sprintf(`{"ResponseMetadata":{},"Result":{"Id":%q}}`, longAssetID)), nil
			case "GetAsset":
				getCalls++
				var payload map[string]string
				require.NoError(t, common.Unmarshal([]byte(body), &payload))
				getProjectSeen = payload["ProjectName"]
				return volcengineJSONResponse(http.StatusOK, fmt.Sprintf(`{"ResponseMetadata":{},"Result":{"Id":%q,"AssetType":"Video","Status":%q,"Name":"demo"}}`, longAssetID, getStatus)), nil
			case "DeleteAsset":
				deleteCalls++
				var payload map[string]string
				require.NoError(t, common.Unmarshal([]byte(body), &payload))
				deleteProjectSeen = payload["ProjectName"]
				return volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{},"Result":{}}`), nil
			default:
				return volcengineJSONResponse(http.StatusBadRequest, `{}`), nil
			}
		}

		created, err := CreateVolcenginePrivateAsset(context.Background(), 10, VolcenginePrivateAssetCreateRequest{
			URL:       "https://cdn.example.com/private/video.mp4?X-Tos-Signature=secret-token",
			AssetType: "video",
			Name:      "demo",
		})
		require.NoError(t, err)
		assert.Equal(t, "https://cdn.example.com/private/video.mp4?X-Tos-Signature=secret-token", createURLSeen)
		assert.Equal(t, "asset://"+longAssetID, created.AssetURI)
		assert.Equal(t, model.VolcenginePrivateAssetStatusProcessing, created.Status)

		var stored model.VolcenginePrivateAsset
		require.NoError(t, db.First(&stored, created.ID).Error)
		assert.Equal(t, "https://cdn.example.com/private/video.mp4", stored.SourceURL)
		assert.Equal(t, "https://cdn.example.com/private/video.mp4", stored.SourceRef)
		assert.NotContains(t, stored.SourceURL, "secret-token")

		// Change env ProjectName after creation; Get and Delete must still send stored ProjectName.
		t.Setenv(system_setting.VolcengineAssetProjectEnv, "proj-changed")

		// Query using asset:// prefix on a 191-byte asset_id.
		fetched, err := GetVolcenginePrivateAsset(context.Background(), 10, "asset://"+longAssetID)
		require.NoError(t, err)
		assert.Equal(t, model.VolcenginePrivateAssetStatusActive, fetched.Status)
		assert.Equal(t, "proj-initial", getProjectSeen)

		// Pin updated_at to verify unchanged poll does not perform a redundant DB write.
		require.NoError(t, db.Model(&model.VolcenginePrivateAsset{}).Where("id = ?", created.ID).Update("updated_at", 12345).Error)
		fetchedAgain, err := GetVolcenginePrivateAsset(context.Background(), 10, fmt.Sprintf("%d", created.ID))
		require.NoError(t, err)
		assert.Equal(t, int64(12345), fetchedAgain.UpdatedAt)
		assert.Equal(t, 2, getCalls)

		// Cross-channel isolation.
		_, err = GetVolcenginePrivateAsset(context.Background(), 99, longAssetID)
		require.Error(t, err)
		assert.Equal(t, "Volcengine asset does not exist", err.Error())

		// Delete succeeds and clears source URLs; repeat delete is idempotent without upstream call.
		deleted, err := DeleteVolcenginePrivateAsset(context.Background(), 10, longAssetID)
		require.NoError(t, err)
		assert.Equal(t, model.VolcenginePrivateAssetStatusDeleted, deleted.Status)
		assert.Greater(t, deleted.DeletedAt, int64(0))
		assert.Equal(t, "proj-initial", deleteProjectSeen)
		assert.Equal(t, 1, deleteCalls)

		require.NoError(t, db.First(&stored, created.ID).Error)
		assert.Empty(t, stored.SourceURL)
		assert.Empty(t, stored.SourceRef)

		deletedAgain, err := DeleteVolcenginePrivateAsset(context.Background(), 10, longAssetID)
		require.NoError(t, err)
		assert.Equal(t, model.VolcenginePrivateAssetStatusDeleted, deletedAgain.Status)
		assert.Equal(t, 1, deleteCalls)
	})

	t.Run("delete race protection, not-found idempotency, error sanitization, and get cannot resurrect deleted", func(t *testing.T) {
		setVolcengineAssetTestEnv(t, "proj-race")
		now := common.GetTimestamp()
		row := &model.VolcenginePrivateAsset{
			ChannelID:    20,
			AssetID:      "asset-race-1",
			AssetType:    "Video",
			ProjectName:  "proj-race",
			GroupID:      "group-1",
			Status:       model.VolcenginePrivateAssetStatusFailed,
			ErrorCode:    "OldProcessingError",
			ErrorMessage: "old failure",
			SourceURL:    "https://cdn.example.com/a.mp4",
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		require.NoError(t, db.Create(row).Error)

		// 1. Delete fails with network error -> delete_failed, stale ErrorCode cleared, network error sanitized.
		handler = func(action, _ string) (*http.Response, error) {
			require.Equal(t, "DeleteAsset", action)
			return nil, errors.New(`Post "https://10.0.0.5:443/?Action=DeleteAsset": dial tcp 10.0.0.5:443: i/o timeout`)
		}
		_, err := DeleteVolcenginePrivateAsset(context.Background(), 20, row.AssetID)
		require.Error(t, err)
		var stored model.VolcenginePrivateAsset
		require.NoError(t, db.First(&stored, row.ID).Error)
		assert.Equal(t, model.VolcenginePrivateAssetStatusDeleteFailed, stored.Status)
		assert.Empty(t, stored.ErrorCode)
		assert.Equal(t, "Network connection failed or server not responding", stored.ErrorMessage)

		// 2. Concurrent delete while freshly deleting is rejected without calling upstream.
		upstreamCalled := false
		require.NoError(t, db.Model(&model.VolcenginePrivateAsset{}).Where("id = ?", row.ID).Updates(map[string]any{
			"status":     model.VolcenginePrivateAssetStatusDeleting,
			"updated_at": common.GetTimestamp(),
		}).Error)
		handler = func(string, string) (*http.Response, error) {
			upstreamCalled = true
			return volcengineJSONResponse(http.StatusOK, `{}`), nil
		}
		_, err = DeleteVolcenginePrivateAsset(context.Background(), 20, row.AssetID)
		require.Error(t, err)
		assert.Equal(t, "Volcengine asset deletion is already in progress", err.Error())
		assert.False(t, upstreamCalled)

		// 3. Get during deleting does not hit upstream or overwrite deleting status.
		deletingView, err := GetVolcenginePrivateAsset(context.Background(), 20, row.AssetID)
		require.NoError(t, err)
		assert.Equal(t, model.VolcenginePrivateAssetStatusDeleting, deletingView.Status)
		assert.False(t, upstreamCalled)

		// 4. Stale deleting lease can retry and upstream ResourceNotFound converges cleanly to deleted.
		require.NoError(t, db.Model(&model.VolcenginePrivateAsset{}).Where("id = ?", row.ID).Update("updated_at", common.GetTimestamp()-120).Error)
		handler = func(action, _ string) (*http.Response, error) {
			require.Equal(t, "DeleteAsset", action)
			return volcengineJSONResponse(http.StatusNotFound, `{"ResponseMetadata":{"RequestId":"req-nf"},"Error":{"Code":"ResourceNotFound","Message":"already deleted"}}`), nil
		}
		converged, err := DeleteVolcenginePrivateAsset(context.Background(), 20, row.AssetID)
		require.NoError(t, err)
		assert.Equal(t, model.VolcenginePrivateAssetStatusDeleted, converged.Status)

		// 5. In-flight Get that finishes after a concurrent Delete must never resurrect a deleted row.
		raceRow := &model.VolcenginePrivateAsset{
			ChannelID:   20,
			AssetID:     "asset-race-2",
			AssetType:   "Image",
			ProjectName: "proj-race",
			GroupID:     "group-1",
			Status:      model.VolcenginePrivateAssetStatusProcessing,
			SourceURL:   "https://cdn.example.com/b.png",
			CreatedAt:   now,
			UpdatedAt:   now,
		}
		require.NoError(t, db.Create(raceRow).Error)
		handler = func(action, _ string) (*http.Response, error) {
			require.Equal(t, "GetAsset", action)
			// Simulate concurrent Delete finishing while GetAsset was in flight.
			require.NoError(t, db.Model(&model.VolcenginePrivateAsset{}).Where("id = ?", raceRow.ID).Updates(map[string]any{
				"status":     model.VolcenginePrivateAssetStatusDeleted,
				"deleted_at": common.GetTimestamp(),
			}).Error)
			return volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{},"Result":{"Id":"asset-race-2","AssetType":"Image","Status":"Active"}}`), nil
		}
		viewAfterRace, err := GetVolcenginePrivateAsset(context.Background(), 20, raceRow.AssetID)
		require.NoError(t, err)
		assert.Equal(t, model.VolcenginePrivateAssetStatusDeleted, viewAfterRace.Status)
		var storedRace model.VolcenginePrivateAsset
		require.NoError(t, db.First(&storedRace, raceRow.ID).Error)
		assert.Equal(t, model.VolcenginePrivateAssetStatusDeleted, storedRace.Status)
	})

	t.Run("default client respects channel proxy setting and hides invalid proxy details", func(t *testing.T) {
		require.NoError(t, db.AutoMigrate(&model.Channel{}))
		proxySetting := `{"proxy":"http://proxy.internal:8080"}`
		proxiedChannel := model.Channel{Type: 45, Name: "proxied", Key: "secret", Setting: &proxySetting}
		badProxySetting := `{"proxy":"://bad-proxy"}`
		badProxyChannel := model.Channel{Type: 45, Name: "bad-proxy", Key: "secret", Setting: &badProxySetting}
		require.NoError(t, db.Create(&proxiedChannel).Error)
		require.NoError(t, db.Create(&badProxyChannel).Error)

		config := system_setting.VolcengineAssetConfig{
			AccessKey:   "access-key",
			SecretKey:   "secret-key",
			Endpoint:    system_setting.DefaultVolcengineAssetEndpoint,
			Region:      system_setting.DefaultVolcengineAssetRegion,
			Service:     system_setting.DefaultVolcengineAssetService,
			ProjectName: system_setting.DefaultVolcengineAssetProject,
			GroupID:     "group-1",
		}
		client, err := defaultNewVolcenginePrivateAssetClient(context.Background(), proxiedChannel.Id, config)
		require.NoError(t, err)
		require.NotNil(t, client)
		assert.NotNil(t, client.httpClient.CheckRedirect)

		_, err = defaultNewVolcenginePrivateAssetClient(context.Background(), badProxyChannel.Id, config)
		require.Error(t, err)
		assert.Equal(t, "Failed to initialize Volcengine asset client", err.Error())
	})

	t.Run("create rolls back upstream asset on DB failure without leaking SQL errors", func(t *testing.T) {
		setVolcengineAssetTestEnv(t, "proj-rollback")
		existing := &model.VolcenginePrivateAsset{
			ChannelID:   30,
			AssetID:     "asset-dup",
			AssetType:   "Image",
			ProjectName: "proj-rollback",
			GroupID:     "group-1",
			Status:      model.VolcenginePrivateAssetStatusActive,
			SourceURL:   "https://cdn.example.com/existing.png",
			CreatedAt:   1,
			UpdatedAt:   1,
		}
		require.NoError(t, db.Create(existing).Error)

		rolledBack := false
		handler = func(action, body string) (*http.Response, error) {
			switch action {
			case "CreateAsset":
				return volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{},"Result":{"Id":"asset-dup"}}`), nil
			case "DeleteAsset":
				assert.Contains(t, body, `"Id":"asset-dup"`)
				assert.Contains(t, body, `"ProjectName":"proj-rollback"`)
				rolledBack = true
				return volcengineJSONResponse(http.StatusOK, `{"ResponseMetadata":{},"Result":{}}`), nil
			default:
				return volcengineJSONResponse(http.StatusBadRequest, `{}`), nil
			}
		}

		_, err := CreateVolcenginePrivateAsset(context.Background(), 30, VolcenginePrivateAssetCreateRequest{
			URL:       "https://cdn.example.com/new.png",
			AssetType: "image",
		})
		require.Error(t, err)
		assert.Equal(t, "Failed to save Volcengine asset", err.Error())
		assert.True(t, rolledBack)
	})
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
