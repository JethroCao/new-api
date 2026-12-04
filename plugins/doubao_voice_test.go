package plugins_test

import (
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	builtinplugins "github.com/QuantumNous/new-api/plugins"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDoubaoVoiceNativeRoutes(t *testing.T) {
	source, err := builtinplugins.Source("doubao-voice")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	plugin, err := registry.RegisterFactory(source, jsplugin.Options{Key: "doubao-voice"})
	require.NoError(t, err)
	assert.Contains(t, plugin.Meta.UsageSchema, "seconds")
	assert.Equal(t, "second", plugin.Meta.UsageSchema["seconds"].Unit)
	usageEstimate, err := plugin.Engine.Call(t.Context(), "extractUsage", map[string]any{})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"seconds": float64(3600)}, decodePluginValue(t, usageEstimate))

	submitRoute, found := registry.Generation().LookupDeclaredRoute(http.MethodPost, "/api/v3/auc/bigmodel/submit")
	require.True(t, found)
	queryRoute, found := registry.Generation().LookupDeclaredRoute(http.MethodPost, "/api/v3/auc/bigmodel/query")
	require.True(t, found)

	body := map[string]any{
		"model":   "volc.seedasr.auc",
		"audio":   map[string]any{"url": "https://cdn.example/audio.mp3", "format": "mp3"},
		"request": map[string]any{"model_name": "bigmodel", "enable_itn": true},
	}
	value, err := plugin.Engine.CallPath(t.Context(), "native", []string{submitRoute.Route.Decode}, map[string]any{
		"path": "/api/v3/auc/bigmodel/submit",
		"body": map[string]any{"kind": "json", "value": body},
	})
	require.NoError(t, err)
	intent := decodePluginValue(t, value)
	assert.Equal(t, map[string]any{"kind": "submit", "model": "volc.seedasr.auc", "action": "transcribe", "requestBody": body}, intent)

	request := map[string]any{
		"requestBody":   body,
		"model":         "volc.seedasr.auc",
		"upstreamModel": "volc.seedasr.auc",
		"baseUrl":       "https://openspeech.bytedance.com",
		"apiKey":        "voice-key",
		"publicTaskId":  "task-public",
		"upstream":      map[string]any{"kind": "vendor"},
	}
	sentValue, err := plugin.Engine.Call(t.Context(), "buildSubmitRequest", request)
	require.NoError(t, err)
	sent := decodePluginValue(t, sentValue)
	assert.Equal(t, "https://openspeech.bytedance.com/api/v3/auc/bigmodel/submit", sent["url"])
	assert.Equal(t, "voice-key", sent["headers"].(map[string]any)["X-Api-Key"])
	assert.Equal(t, "volc.seedasr.auc", sent["headers"].(map[string]any)["X-Api-Resource-Id"])
	assert.NotContains(t, sent["body"], "model")

	parsedValue, err := plugin.Engine.Call(t.Context(), "parseSubmitResponse", map[string]any{"publicTaskId": "task-public"}, map[string]any{
		"statusCode": 200,
		"headers":    map[string]any{"X-Api-Request-Id": "task-upstream", "X-Api-Status-Code": "20000000", "X-Api-Message": "OK"},
		"body":       map[string]any{},
	})
	require.NoError(t, err)
	assert.Equal(t, "task-upstream", decodePluginValue(t, parsedValue)["taskId"])

	queryValue, err := plugin.Engine.CallPath(t.Context(), "native", []string{queryRoute.Route.Decode}, map[string]any{
		"path":           "/api/v3/auc/bigmodel/query",
		"requestHeaders": map[string]any{"X-Api-Request-Id": "task-upstream"},
		"body":           map[string]any{"kind": "json", "value": map[string]any{}},
	})
	require.NoError(t, err)
	assert.Equal(t, "query", decodePluginValue(t, queryValue)["kind"])

	queryRequestValue, err := plugin.Engine.Call(t.Context(), "buildQueryRequest", map[string]any{
		"taskId":  "task-upstream",
		"baseUrl": "https://openspeech.bytedance.com",
		"apiKey":  "voice-key",
	})
	require.NoError(t, err)
	queryRequest := decodePluginValue(t, queryRequestValue)
	assert.Equal(t, "https://openspeech.bytedance.com/api/v3/auc/bigmodel/query", queryRequest["url"])
	queryHeaders := queryRequest["headers"].(map[string]any)
	assert.Equal(t, "task-upstream", queryHeaders["X-Api-Request-Id"])
	assert.Equal(t, "volc.seedasr.auc", queryHeaders["X-Api-Resource-Id"])

	resultValue, err := plugin.Engine.Call(t.Context(), "parseTaskResult", map[string]any{}, map[string]any{
		"audio_info": map[string]any{"duration": 3723},
		"result":     map[string]any{"text": "识别结果"},
	}, map[string]any{"status": 200, "headers": map[string]any{"X-Api-Status-Code": "20000000", "X-Api-Message": "OK"}})
	require.NoError(t, err)
	assert.Equal(t, "SUCCESS", decodePluginValue(t, resultValue)["status"])

	usageValue, err := plugin.Engine.Call(t.Context(), "extractUsageOnComplete", map[string]any{}, map[string]any{}, map[string]any{
		"audio_info": map[string]any{"duration": 3723},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"seconds": 3.723}, decodePluginValue(t, usageValue))

	encoded, err := common.Marshal(intent["requestBody"])
	require.NoError(t, err)
	assert.Contains(t, string(encoded), "audio.mp3")
}

func TestDoubaoVoiceAudioSource(t *testing.T) {
	source, err := builtinplugins.Source("doubao-voice")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	plugin, err := registry.RegisterFactory(source, jsplugin.Options{Key: "doubao-voice"})
	require.NoError(t, err)
	submitRoute, found := registry.Generation().LookupDeclaredRoute(http.MethodPost, "/api/v3/auc/bigmodel/submit")
	require.True(t, found)

	tests := []struct {
		name    string
		audio   map[string]any
		wantErr string
	}{
		{name: "url only", audio: map[string]any{"url": "https://cdn.example/audio.mp3", "format": "mp3"}},
		{name: "data only", audio: map[string]any{"data": "UklGRg==", "format": "mp3"}},
		{
			name:    "url and data together",
			audio:   map[string]any{"url": "https://cdn.example/audio.mp3", "data": "UklGRg==", "format": "mp3"},
			wantErr: "audio.url and audio.data cannot be combined",
		},
		{name: "neither", audio: map[string]any{"format": "mp3"}, wantErr: "audio.url or audio.data is required"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			value, err := plugin.Engine.CallPath(t.Context(), "native", []string{submitRoute.Route.Decode}, map[string]any{
				"path": "/api/v3/auc/bigmodel/submit",
				"body": map[string]any{"kind": "json", "value": map[string]any{
					"model":   "volc.seedasr.auc",
					"audio":   tc.audio,
					"request": map[string]any{"model_name": "bigmodel"},
				}},
			})
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "submit", decodePluginValue(t, value)["kind"])
		})
	}
}
