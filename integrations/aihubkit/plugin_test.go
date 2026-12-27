package aihubkit_test

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/relay/channel"
	adaptor "github.com/QuantumNous/new-api/relay/channel/task/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/requestplugin"
	"github.com/QuantumNous/new-api/relaykit/dto"
	kittypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/request_plugin_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const k1 = "happywan_k1"

func loadPlugin(t *testing.T) *jsplugin.LoadedPlugin {
	t.Helper()
	source, err := os.ReadFile("plugin.js")
	require.NoError(t, err)
	plugin, err := jsplugin.DefaultRegistry.Register(string(source), jsplugin.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, jsplugin.DefaultRegistry.Unregister(plugin.Meta.Key)) })
	return plugin
}

func videoRequest(request any) jsplugin.ProtocolRequestContext {
	return jsplugin.ProtocolRequestContext{
		RouteRequestContext: jsplugin.RouteRequestContext{Body: map[string]any{"kind": "json", "value": request}},
		Protocol:            "openai_video", Operation: "create", Model: k1, UpstreamModel: k1,
	}
}

func TestAIHubKitRequests(t *testing.T) {
	plugin := loadPlugin(t)
	assert.Equal(t, "aihubkit", plugin.Meta.Key)
	assert.Equal(t, "https://apitoken.aihubkit.com", plugin.Meta.BaseURL)
	assert.Equal(t, []string{k1}, plugin.Meta.Models)
	t.Run("shared probe default", func(t *testing.T) {
		instance, err := plugin.ValidateConfig(nil)
		require.NoError(t, err)
		assert.JSONEq(t, `{"probeUrl":"http://127.0.0.1:8791/probe"}`, string(instance))
		assert.Equal(t, []string{"127.0.0.1:8791"}, plugin.ConfigURLHosts(instance))
	})
	registry := jsplugin.DefaultRegistry.Generation()
	_, ok := registry.LookupEndpoint(http.MethodPost, "/v1/videos", k1)
	require.True(t, ok)
	for _, name := range []string{"happywan-prime", "happywan", "wan3.0-video", "seedance_2.5"} {
		_, found := registry.LookupEndpoint(http.MethodPost, "/v1/videos", name)
		assert.False(t, found, name)
	}

	for _, tc := range []struct{ name, input, expected string }{
		{"shortest text", `{"duration":4,"resolution":"480p"}`, `{"model":"happywan_k1","prompt":"waves","duration":4,"resolution":"480p"}`},
		{"longest with image", `{"seconds":"45","size":"1080x1920","input_reference":"https://media.example/ref.png","n":1}`,
			`{"model":"happywan_k1","prompt":"waves","duration":45,"resolution":"1080p","ratio":"9:16","referenceImages":["https://media.example/ref.png"]}`},
		{"native images and audio", `{"seconds":7,"resolution":"720P","referenceImages":["https://media.example/i"],"referenceAudios":["https://media.example/a"]}`,
			`{"model":"happywan_k1","prompt":"waves","duration":7,"resolution":"720p","referenceImages":["https://media.example/i"],"referenceAudios":["https://media.example/a"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			require.NoError(t, common.UnmarshalJsonStr(tc.input, &body))
			body["model"], body["prompt"] = k1, "waves"
			request := videoRequest(body)
			decoded, err := plugin.CallProtocolDecode(t.Context(), 0, request.Protocol, request)
			require.NoError(t, err)
			driver := map[string]any{"model": k1, "requestBody": decoded.Result["requestBody"], "apiKey": "fixture-only", "baseUrl": plugin.Meta.BaseURL + "/"}
			submit, err := plugin.CallRequestDescriptor(t.Context(), "buildSubmitRequest", driver)
			require.NoError(t, err)
			assert.Equal(t, "https://apitoken.aihubkit.com/v1/videos", submit.URL)
			wire, err := common.Marshal(submit.Body)
			require.NoError(t, err)
			assert.JSONEq(t, tc.expected, string(wire))
			usage, err := plugin.Engine.Call(t.Context(), "extractUsage", driver)
			require.NoError(t, err)
			facts := usage.(map[string]any)
			assert.EqualValues(t, 0, facts["input_video_seconds"])
			var expected map[string]any
			require.NoError(t, common.Unmarshal(wire, &expected))
			assert.EqualValues(t, expected["duration"], facts["seconds"])
			assert.Equal(t, expected["resolution"], facts["resolution"])
			driver["usagePurpose"] = "billing_ratios"
			_, err = plugin.Engine.Call(t.Context(), "extractUsage", driver)
			assert.ErrorContains(t, err, "billing expression")
		})
	}

	for _, tc := range []struct {
		name, field string
		value       any
	}{
		{"wrong model", "model", "happywan-prime"}, {"blank prompt", "prompt", " \n"},
		{"short", "duration", 3}, {"long", "duration", 46}, {"overflow", "duration", "18446744073709551615"},
		{"fraction", "duration", 4.5}, {"automatic", "duration", -1}, {"null", "duration", nil},
		{"alias conflict", "seconds", 8}, {"unexpected batch", "n", 2}, {"zero batch", "n", 0}, {"boolean batch", "n", true},
		{"metadata bypass", "metadata", map[string]any{"duration": 99}}, {"extra params", "parameters", map[string]any{"n": 4}},
		{"wrong resolution", "resolution", "4k"}, {"size conflict", "size", "1920x1080"}, {"ratio", "ratio", "9:0"},
		{"credentials", "images", []string{"https://me:secret@media.example/o.png"}},
		{"http", "input_reference", "http://media.example/i.png"}, {"inline", "referenceAudios", []string{"data:audio/wav;base64,AAAA"}},
		{"first frame", "first_image", "https://media.example/x"}, {"bad reference", "references", []any{map[string]any{"type": "toString"}}},
		{"too many images", "referenceImages", make([]string, 51)}, {"too many videos", "videos", make([]string, 11)}, {"too many audios", "audios", make([]string, 11)},
		{"untrusted seconds", "input_video_seconds", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{"model": k1, "prompt": "waves", "duration": 5, "resolution": "720p"}
			body[tc.field] = tc.value
			_, err := plugin.CallProtocolDecode(t.Context(), 0, "openai_video", videoRequest(body))
			require.Error(t, err)
		})
	}
	request := videoRequest(nil)
	request.Body = map[string]any{"kind": "multipart", "fields": map[string]any{"duration": []string{"10"}}}
	_, err := plugin.CallProtocolDecode(t.Context(), 0, "openai_video", request)
	require.Error(t, err)

	t.Run("reference video fails closed before submission without a probe", func(t *testing.T) {
		request := map[string]any{"model": k1, "prompt": "waves", "duration": 5, "resolution": "720p",
			"referenceVideos": []string{"https://media.example/ref.mp4"}}
		driver := map[string]any{"model": k1, "requestBody": request, "baseUrl": plugin.Meta.BaseURL}
		for _, hook := range []string{"extractUsage", "buildSubmitRequest"} {
			_, err := plugin.Engine.Call(t.Context(), hook, driver)
			assert.ErrorContains(t, err, "verification")
		}
	})
}

// Exercise the real ingress, channel, polling and settlement adapters with
// isolated loopback endpoints and a synthetic tariff. No vendor calls or DB.
func TestAIHubKitLifecycle(t *testing.T) {
	plugin := loadPlugin(t)
	service.InitHttpClient()
	const key = "local-only-probe-signing-key-for-fixtures"
	const payload = `{"model":"happywan_k1","prompt":"waves","seconds":"8","size":"720x1280","mode":"m2v",
		"references":[{"type":"image","url":"https://media.example/image.png"},{"type":"video","url":"https://media.example/a.mp4"},
		{"type":"audio","url":"https://media.example/ref.wav"},{"type":"video","url":"https://media.example/b.webm"}],
		"_aihubkit_probe":{"durationMs":1}}`
	var submits, polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/probe" {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Empty(t, r.Header.Get("Authorization"))
			wire, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			switch {
			case strings.Contains(string(wire), "invalid.mp4"):
				fmt.Fprint(w, `{"durationsMs":[300001,1]}`)
			case strings.Contains(string(wire), "partial.mp4"):
				fmt.Fprint(w, `{"durationsMs":[1]}`)
			default:
				assert.JSONEq(t, `{"urls":["https://media.example/a.mp4","https://media.example/b.webm"]}`, string(wire))
				fmt.Fprint(w, `{"durationsMs":[1500,3750]}`)
			}
			return
		}
		assert.Equal(t, "Bearer mock-only", r.Header.Get("Authorization"))
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/videos":
			submits.Add(1)
			wire, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
			assert.JSONEq(t, `{"model":"happywan_k1","prompt":"waves","duration":8,"resolution":"720p","ratio":"9:16",
				"referenceImages":["https://media.example/image.png"],"referenceAudios":["https://media.example/ref.wav"],
				"referenceVideos":["https://media.example/a.mp4","https://media.example/b.webm"]}`, string(wire))
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{"id":"task_k1","task_id":"task_k1","status":"queued","seconds":"8"}`)
		case "GET /v1/videos/task_k1":
			if polls.Add(1) == 1 {
				fmt.Fprint(w, `{"id":"task_k1","status":"in_progress","progress":42}`)
				return
			}
			fmt.Fprint(w, `{"task_id":"task_k1","model":"happywan_k1","status":"completed","seconds":"7","resolution":"720p","fee":9999,"url":"https://different.example/v1/videos/task_k1/content"}`)
		case "GET /v1/videos/task_k1/content", "HEAD /v1/videos/task_k1/content":
			w.Header().Set("Content-Type", "video/mp4")
			if r.Method == http.MethodGet {
				fmt.Fprint(w, "simulated-video")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	instances := fmt.Sprintf(`[{"id":"aihub-probe","name":"Probe","plugin":"aihubkit","enabled":true,"global":true,"models":["happywan_k1"],"config":{"probeUrl":%q,"probeKey":%q}}]`, server.URL+"/probe", key)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: instances}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{request_plugin_setting.InstancesOption: "[]"}))
	})
	originalCache := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() { common.MemoryCacheEnabled = originalCache })
	probeConfig, err := common.Marshal(map[string]string{"probeKey": key})
	require.NoError(t, err)
	ch := &model.Channel{Id: 995, Type: constant.ChannelTypeTaskPlugin, Models: k1, Group: k1, Key: "mock-only"}
	ch.SetOtherSettings(dto.ChannelOtherSettings{PluginConfig: probeConfig})
	model.CacheUpdateChannel(ch)
	info := &relaycommon.RelayInfo{OriginModelName: k1,
		ChannelMeta:   &relaycommon.ChannelMeta{ChannelId: ch.Id, ChannelType: ch.Type, ChannelBaseUrl: server.URL + "/", ApiKey: ch.Key, UpstreamModelName: k1},
		TaskRelayInfo: &relaycommon.TaskRelayInfo{PublicTaskID: "task_gateway"},
	}
	newRequest := func(body string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/videos", strings.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		return c
	}
	for _, name := range []string{"partial.mp4", "invalid.mp4"} {
		c := newRequest(strings.Replace(payload, "a.mp4", name, 1))
		_, _, _, apiErr := requestplugin.SubmitIngress(c, kittypes.RelayFormatTask, k1)
		require.NotNil(t, apiErr)
		assert.Contains(t, apiErr.Error(), "verify all")
	}
	c := newRequest(payload)
	changed, _, _, apiErr := requestplugin.SubmitIngress(c, kittypes.RelayFormatTask, k1)
	require.Nil(t, apiErr)
	require.True(t, changed)
	stored, err := common.GetBodyStorage(c)
	require.NoError(t, err)
	var patched map[string]any
	require.NoError(t, common.DecodeJson(stored, &patched))
	c.Set(jsplugin.ContextKeyPinnedEndpoint, jsplugin.PinnedEndpoint{Plugin: plugin, Protocol: "openai_video", Model: k1})
	c.Set(jsplugin.ContextKeyProtocolRequest, videoRequest(patched))
	host := adaptor.New(plugin)
	host.Init(info)
	require.Nil(t, host.ValidateRequestAndSetAction(c, info))
	facts, err := host.ExtractUsageFactsValidated(c, info)
	require.NoError(t, err)
	require.EqualValues(t, 8, facts["seconds"])
	require.EqualValues(t, 5.25, facts["input_video_seconds"])
	require.Equal(t, "720p", facts["resolution"])
	snap := &billingexpr.BillingSnapshot{TaskUsageBilling: true, ExprString: `tier("mock", u("seconds") * 0.1 + u("input_video_seconds") * 0.1)`, GroupRatio: 1, QuotaPerUnit: 500000, UsageFacts: facts}
	reserved, _, err := service.EvaluateTaskCompletionUsage(snap, nil)
	require.NoError(t, err)
	assert.Equal(t, 662500, reserved.ActualQuotaAfterGroup)

	input := c.MustGet("task_request").(map[string]any)
	driver := map[string]any{"model": k1, "requestBody": input, "config": map[string]any{"probeKey": key}, "baseUrl": server.URL}
	for field, bad := range map[string]any{"duration": 9, "resolution": "480p", "referenceVideos": []string{"https://media.example/x.mp4"}, "_aihubkit_probe": nil} {
		prev := input[field]
		input[field] = bad
		for _, hook := range []string{"extractUsage", "buildSubmitRequest"} {
			_, err := plugin.Engine.Call(t.Context(), hook, driver)
			assert.ErrorContains(t, err, "duration", field)
		}
		input[field] = prev
	}
	require.Zero(t, submits.Load())
	endpoint, err := host.BuildRequestURL(info)
	require.NoError(t, err)
	require.Equal(t, server.URL+"/v1/videos", endpoint)
	outbound, err := host.BuildRequestBody(c, info)
	require.NoError(t, err)
	response, err := host.DoRequest(c, info, outbound)
	require.NoError(t, err)
	submitted, taskErr := host.ParseResponse(c, response, info)
	require.NoError(t, response.Body.Close())
	require.Nil(t, taskErr)
	require.Equal(t, "task_k1", submitted.UpstreamTaskID)
	task := &model.Task{TaskID: info.PublicTaskID, Data: submitted.TaskData, Status: model.TaskStatusSubmitted,
		Properties:  model.Properties{OriginModelName: k1, UpstreamModelName: k1},
		PrivateData: model.TaskPrivateData{UpstreamTaskID: submitted.UpstreamTaskID, PluginState: submitted.PluginState}}
	artifacts, err := host.ListArtifacts(task)
	require.NoError(t, err)
	assert.Empty(t, artifacts)
	for _, want := range []string{"IN_PROGRESS", "SUCCESS"} {
		response, err = host.FetchTask(server.URL, ch.Key, task, "")
		require.NoError(t, err)
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		updated, err := host.ParseTaskResult(task, response, raw)
		require.NoError(t, err)
		require.Equal(t, want, updated.Status)
		task.Status, task.Data = model.TaskStatus(updated.Status), raw
		if want == "IN_PROGRESS" {
			assert.Equal(t, "42%", updated.Progress)
			assert.Empty(t, updated.UsageFacts)
			continue
		}
		require.EqualValues(t, 7, updated.UsageFacts["seconds"])
		assert.Len(t, updated.UsageFacts, 1)
		settled, _, err := service.EvaluateTaskCompletionUsage(snap, updated.UsageFacts)
		require.NoError(t, err)
		assert.Equal(t, 612500, settled.ActualQuotaAfterGroup)
	}
	public, err := host.ConvertToOpenAIVideo(task)
	require.NoError(t, err)
	assert.Contains(t, string(public), `"video_url":"/v1/videos/task_gateway/content"`)
	assert.Contains(t, string(public), `"status":"completed"`)
	for _, secret := range []string{"task_k1", "different.example", "fee", key, ch.Key} {
		assert.NotContains(t, string(public), secret)
	}
	artifacts, err = host.ListArtifacts(task)
	require.NoError(t, err)
	require.Len(t, artifacts, 1)
	require.Equal(t, "video", artifacts[0].Key)
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		download, err := host.BuildContentRequest(t.Context(), task, "video", channel.TaskArtifactClientRequest{Method: method})
		require.NoError(t, err)
		require.Equal(t, server.URL+"/v1/videos/task_k1/content", download.URL)
		require.Equal(t, method, download.Method)
		req, err := http.NewRequestWithContext(t.Context(), download.Method, download.URL, nil)
		require.NoError(t, err)
		for k, v := range download.Headers {
			req.Header.Set(k, v)
		}
		resp, err := server.Client().Do(req)
		require.NoError(t, err)
		content, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		if method == http.MethodGet {
			assert.Equal(t, "simulated-video", string(content))
		}
	}
	assert.EqualValues(t, 1, submits.Load())
	assert.EqualValues(t, 2, polls.Load())
}

func TestAIHubKitReceipts(t *testing.T) {
	plugin := loadPlugin(t)
	// The generic task route passes a raw size instead of a decoded resolution.
	driver := map[string]any{"model": k1, "requestBody": map[string]any{"prompt": "waves", "seconds": "5", "size": "720x1280"}}
	for _, body := range []string{`{}`, `{"id":"../bad"}`, `{"id":"task_a","task_id":"task_b"}`, `{"error":{"message":"rejected"}}`} {
		var receipt map[string]any
		require.NoError(t, common.UnmarshalJsonStr(body, &receipt))
		_, err := plugin.Engine.Call(t.Context(), "parseSubmitResponse", driver, map[string]any{"statusCode": 200, "body": receipt})
		assert.ErrorContains(t, err, "task ID")
	}
	result, err := plugin.Engine.Call(t.Context(), "parseSubmitResponse", driver, map[string]any{"statusCode": 202, "body": map[string]any{"task_id": "task_a", "status": "accepted"}})
	require.NoError(t, err)
	receipt := result.(map[string]any)
	require.Equal(t, "task_a", receipt["taskId"])
	state, err := common.Marshal(receipt["state"])
	require.NoError(t, err)
	task := &model.Task{TaskID: "task_public", PrivateData: model.TaskPrivateData{UpstreamTaskID: "task_a", PluginState: state}}
	host := adaptor.New(plugin)
	host.Init(&relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelBaseUrl: "https://unused.example", ApiKey: "mock"}})
	for _, tc := range []struct {
		name, body, want string
		code             int
	}{
		{"queued", `{"id":"task_a","status":"queued"}`, "QUEUED", 200},
		{"unknown", `{"id":"task_a","status":"unknown"}`, "UNKNOWN", 200},
		{"unexpected", `{"id":"task_a","status":"toString"}`, "UNKNOWN", 200},
		{"other task", `{"id":"task_b","status":"completed","seconds":"7"}`, "UNKNOWN", 200},
		{"other model", `{"task_id":"task_a","model":"other","status":"completed"}`, "UNKNOWN", 200},
		{"bad receipt", `{"id":"task_a","status":"completed","seconds":0}`, "UNKNOWN", 200},
		{"overflow", `{"id":"task_a","status":"completed","seconds":"999999999999999999999"}`, "UNKNOWN", 200},
		{"conflicting durations", `{"id":"task_a","status":"completed","seconds":"7","duration":5}`, "UNKNOWN", 200},
		{"wrong tier", `{"id":"task_a","status":"completed","resolution":"480p"}`, "UNKNOWN", 200},
		{"rate limit", `{"id":"task_a","status":"failed"}`, "UNKNOWN", 429},
		{"provider outage", `{"id":"task_a","status":"completed"}`, "UNKNOWN", 503},
		{"no duration retains reservation", `{"task_id":"task_a","status":"completed","resolution":"720P","fee":100}`, "SUCCESS", 200},
		{"failure", `{"id":"task_a","status":"failed","fee":null,"error":{"code":"bad_input","message":"Input rejected"}}`, "FAILURE", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			updated, err := host.ParseTaskResult(task, &http.Response{StatusCode: tc.code}, []byte(tc.body))
			require.NoError(t, err)
			require.Equal(t, tc.want, updated.Status)
			assert.Empty(t, updated.UsageFacts)
			if tc.want == "FAILURE" {
				assert.Equal(t, "Input rejected", updated.Reason)
				task.Status, task.FailReason = model.TaskStatusFailure, updated.Reason
				artifacts, err := host.ListArtifacts(task)
				require.NoError(t, err)
				assert.Empty(t, artifacts)
				public, err := host.ConvertToOpenAIVideo(task)
				require.NoError(t, err)
				assert.Contains(t, string(public), "video_generation_failed")
				assert.NotContains(t, string(public), "video_url")
			}
		})
	}
}
