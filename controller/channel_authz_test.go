package controller

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	kitdto "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestChannelHasSensitiveChanges(t *testing.T) {
	baseURL := "https://api.example.com"
	headerOverride := `{"Authorization":"Bearer {api_key}"}`
	origin := &model.Channel{
		Type:           1,
		Key:            "old-key",
		BaseURL:        &baseURL,
		HeaderOverride: &headerOverride,
		Models:         "gpt-4o",
		Group:          "default",
	}

	t.Run("non-sensitive routing fields", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Models = "gpt-4o,gpt-4o-mini"
		updated.Group = "vip"

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{
			"models": updated.Models,
			"group":  updated.Group,
		}))
	})

	t.Run("key change", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Key = "new-key"

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"key": updated.Key}))
	})

	t.Run("base url change", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		newBaseURL := "https://leak.example.com"
		updated.BaseURL = &newBaseURL

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"base_url": newBaseURL}))
	})

	t.Run("header override change", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		newHeaderOverride := `{"X-Key":"{api_key}"}`
		updated.HeaderOverride = &newHeaderOverride

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"header_override": newHeaderOverride}))
	})

	t.Run("omitted sensitive fields do not use zero values", func(t *testing.T) {
		updated := PatchChannel{}
		updated.Id = origin.Id
		updated.Priority = origin.Priority

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"priority": 10}))
	})

	t.Run("unknown field fails closed", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}

		assert.True(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"future_secret_field": "x"}))
	})

	t.Run("status is operational", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Status = common.ChannelStatusManuallyDisabled

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{"status": updated.Status}))
	})

	t.Run("read-only fields are ignored by sensitivity check", func(t *testing.T) {
		updated := PatchChannel{Channel: *origin}
		updated.Balance = 99
		updated.UsedQuota = 100
		updated.ResponseTime = 200

		assert.False(t, channelHasSensitiveChanges(&updated, origin, map[string]any{
			"balance":       updated.Balance,
			"used_quota":    updated.UsedQuota,
			"response_time": updated.ResponseTime,
		}))
	})
}

func TestClearChannelReadOnlyFields(t *testing.T) {
	channel := PatchChannel{Channel: model.Channel{
		CreatedTime:        11,
		TestTime:           22,
		ResponseTime:       33,
		Balance:            44.5,
		BalanceUpdatedTime: 55,
		UsedQuota:          66,
		Models:             "gpt-4o",
		Group:              "default",
	}}

	clearChannelReadOnlyFields(&channel, map[string]any{
		"created_time":         channel.CreatedTime,
		"test_time":            channel.TestTime,
		"response_time":        channel.ResponseTime,
		"balance":              channel.Balance,
		"balance_updated_time": channel.BalanceUpdatedTime,
		"used_quota":           channel.UsedQuota,
		"models":               channel.Models,
		"group":                channel.Group,
	})

	assert.Zero(t, channel.CreatedTime)
	assert.Zero(t, channel.TestTime)
	assert.Zero(t, channel.ResponseTime)
	assert.Zero(t, channel.Balance)
	assert.Zero(t, channel.BalanceUpdatedTime)
	assert.Zero(t, channel.UsedQuota)
	assert.Equal(t, "gpt-4o", channel.Models)
	assert.Equal(t, "default", channel.Group)
}

func TestUpdateChannelRejectsStatusField(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(
		http.MethodPut,
		"/api/channel/",
		bytes.NewBufferString(`{"id":1,"status":2}`),
	)
	ctx.Request.Header.Set("Content-Type", "application/json")

	UpdateChannel(ctx)

	require.Equal(t, http.StatusOK, recorder.Code)
	var response struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.False(t, response.Success)
}

func TestChannelStatusValidation(t *testing.T) {
	assert.True(t, isManageableChannelStatus(common.ChannelStatusEnabled))
	assert.True(t, isManageableChannelStatus(common.ChannelStatusManuallyDisabled))
	assert.False(t, isManageableChannelStatus(common.ChannelStatusAutoDisabled))
	assert.False(t, isManageableChannelStatus(0))
}

// TestChannelFieldsAreClassified guards the fail-closed sensitivity check: every
// JSON field of PatchChannel (including the embedded model.Channel) must be listed
// in channelSensitiveFields, channelNonSensitiveFields, or
// channelOperationalFields. A newly added field that is left unclassified will
// fail this test, forcing a conscious permission decision instead of silently
// defaulting either way.
func TestChannelFieldsAreClassified(t *testing.T) {
	classified := func(name string) bool {
		if _, ok := channelSensitiveFields[name]; ok {
			return true
		}
		if _, ok := channelNonSensitiveFields[name]; ok {
			return true
		}
		if _, ok := channelOperationalFields[name]; ok {
			return true
		}
		_, ok := channelReadOnlyFields[name]
		return ok
	}

	var collect func(rt reflect.Type) []string
	collect = func(rt reflect.Type) []string {
		var names []string
		for i := 0; i < rt.NumField(); i++ {
			field := rt.Field(i)
			if field.Anonymous && field.Type.Kind() == reflect.Struct {
				names = append(names, collect(field.Type)...)
				continue
			}
			name := strings.Split(field.Tag.Get("json"), ",")[0]
			if name == "" || name == "-" {
				continue
			}
			names = append(names, name)
		}
		return names
	}

	for _, name := range collect(reflect.TypeFor[PatchChannel]()) {
		assert.Truef(t, classified(name),
			"channel field %q is not classified; add it to channelSensitiveFields, channelNonSensitiveFields, channelOperationalFields, or channelReadOnlyFields in channel_authz.go", name)
	}
}

func TestVolcenginePrivateAssetChannelValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.VolcenginePrivateAsset{}))
	previousDB := model.DB
	model.DB = db
	t.Cleanup(func() {
		model.DB = previousDB
		_ = sqlDB.Close()
	})

	volcChannel := model.Channel{Type: constant.ChannelTypeVolcEngine, Name: "volc", Key: "secret-volc-key"}
	doubaoChannel := model.Channel{Type: constant.ChannelTypeDoubaoVideo, Name: "doubao", Key: "secret-doubao-key"}
	doubaoPluginChannel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "doubao-plugin", Key: "secret-plugin-key"}
	doubaoPluginChannel.SetSetting(kitdto.ChannelSettings{TaskPluginKey: "doubao"})
	doubaoExtendPluginChannel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "doubao-extend", Key: "secret-extend-key"}
	doubaoExtendPluginChannel.SetSetting(kitdto.ChannelSettings{TaskPluginKey: "kling", TaskExtendPluginKeys: []string{"doubao"}})
	otherPluginChannel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "kling-plugin", Key: "secret-kling-key"}
	otherPluginChannel.SetSetting(kitdto.ChannelSettings{TaskPluginKey: "kling"})
	unboundPluginChannel := model.Channel{Type: constant.ChannelTypeTaskPlugin, Name: "unbound-plugin", Key: "secret-unbound-key"}
	newAPIDoubaoChannel := model.Channel{Type: constant.ChannelTypeNewAPI, Name: "newapi-doubao", Key: "secret-newapi-key"}
	newAPIDoubaoChannel.SetSetting(kitdto.ChannelSettings{TaskPluginKey: "doubao"})
	openaiChannel := model.Channel{Type: constant.ChannelTypeOpenAI, Name: "openai", Key: "secret-openai-key"}
	for _, ch := range []*model.Channel{
		&volcChannel,
		&doubaoChannel,
		&doubaoPluginChannel,
		&doubaoExtendPluginChannel,
		&otherPluginChannel,
		&unboundPluginChannel,
		&newAPIDoubaoChannel,
		&openaiChannel,
	} {
		require.NoError(t, db.Create(ch).Error)
	}

	for _, channel := range []model.Channel{volcChannel, doubaoChannel, doubaoPluginChannel, doubaoExtendPluginChannel} {
		require.NoError(t, db.Create(&model.VolcenginePrivateAsset{
			ChannelID:   channel.Id,
			AssetID:     "asset-deleted-" + channel.Name,
			AssetType:   "Video",
			ProjectName: "default",
			GroupID:     "group-1",
			Status:      model.VolcenginePrivateAssetStatusDeleted,
			SourceURL:   "",
			CreatedAt:   1,
			UpdatedAt:   1,
			DeletedAt:   2,
		}).Error)
	}

	callGet := func(channelID, assetID string) (bool, string) {
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodGet, "/api/channel/"+channelID+"/volcengine/assets/"+assetID, nil)
		ctx.Params = gin.Params{{Key: "id", Value: channelID}, {Key: "asset_id", Value: assetID}}
		GetVolcenginePrivateAsset(ctx)
		require.Equal(t, http.StatusOK, recorder.Code)
		var resp struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &resp))
		return resp.Success, resp.Message
	}

	for _, allowed := range []model.Channel{volcChannel, doubaoChannel, doubaoPluginChannel, doubaoExtendPluginChannel} {
		ok, msg := callGet(strconv.Itoa(allowed.Id), "asset-deleted-"+allowed.Name)
		assert.Truef(t, ok, "channel %s should be allowed, got: %s", allowed.Name, msg)
	}

	for _, rejected := range []model.Channel{otherPluginChannel, unboundPluginChannel, newAPIDoubaoChannel, openaiChannel} {
		ok, msg := callGet(strconv.Itoa(rejected.Id), "asset-deleted-volc")
		assert.Falsef(t, ok, "channel %s should be rejected", rejected.Name)
		assert.Equal(t, "This channel does not support Volcengine private assets", msg)
	}

	ok, msg := callGet("999", "asset-deleted-volc")
	assert.False(t, ok)
	assert.Equal(t, "Channel does not exist", msg)

	ok, msg = callGet(strconv.Itoa(doubaoChannel.Id), "")
	assert.False(t, ok)
	assert.Equal(t, "Invalid asset ID", msg)
}
