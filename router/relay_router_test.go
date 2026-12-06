package router

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestListModelsSupportsOpenAIAndGeminiAuthentication(t *testing.T) {
	setupRelayRouterTestDB(t)

	user := model.User{
		Username: "models-user",
		Status:   common.UserStatusEnabled,
		Group:    "default",
		Quota:    100,
	}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "modelstestkey",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	tests := []struct {
		name           string
		path           string
		headerName     string
		expectedObject string
		expectedField  string
	}{
		{
			name:           "OpenAI bearer token",
			path:           "/v1/models",
			headerName:     "Authorization",
			expectedObject: "list",
			expectedField:  "data",
		},
		{
			name:          "Gemini API key header",
			path:          "/v1/models",
			headerName:    "x-goog-api-key",
			expectedField: "models",
		},
		{
			name:          "Gemini API key query",
			path:          "/v1/models?key=modelstestkey",
			expectedField: "models",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.headerName != "" {
				value := "modelstestkey"
				if test.headerName == "Authorization" {
					value = "Bearer " + value
				}
				request.Header.Set(test.headerName, value)
			}

			engine.ServeHTTP(recorder, request)

			require.Equal(t, http.StatusOK, recorder.Code)
			var payload map[string]any
			require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
			assert.Contains(t, payload, test.expectedField)
			assert.NotContains(t, payload, "error")
			if test.expectedObject != "" {
				assert.Equal(t, test.expectedObject, payload["object"])
			}
		})
	}
}

func TestGeminiRelayHandsLongRunningPredictionToPluginRoute(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	user := model.User{Username: "veo-user", Status: common.UserStatusEnabled, Group: "default", Quota: 100}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: "veotestkey", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}).Error)

	engine := gin.New()
	SetRelayRouter(engine)
	source, err := plugins.Source("google")
	require.NoError(t, err)
	registry := jsplugin.NewRegistry()
	_, err = registry.RegisterFactory(source, jsplugin.Options{Key: "google"})
	require.NoError(t, err)
	handlers := func(generation *jsplugin.RoutingGeneration, group jsplugin.RouteGroup) []gin.HandlerFunc {
		production := productionPluginRouteHandlers(generation, group)
		return []gin.HandlerFunc{production[0], production[1], production[2], func(c *gin.Context) {
			c.String(http.StatusOK, "plugin %s for user %d", group.Bindings[0].Plugin.Meta.Key, c.GetInt("id"))
		}}
	}
	require.NoError(t, registry.SetGenerationPreparer(newPluginGenerationBuilder(engine.Routes(), nil, handlers).prepare))
	require.Empty(t, registry.RoutingErrors())
	previousRegistry := defaultPluginDispatcher.registry
	defaultPluginDispatcher.registry = registry
	t.Cleanup(func() { defaultPluginDispatcher.registry = previousRegistry })
	engine.NoRoute(defaultPluginDispatcher.dispatch)

	for _, testCase := range []struct {
		method   string
		path     string
		toPlugin bool
	}{
		{method: http.MethodPost, path: "/v1beta/models/veo-3.1-generate-preview:predictLongRunning", toPlugin: true},
		{method: http.MethodGet, path: "/v1beta/models/veo-3.1-generate-preview/operations/task_sample", toPlugin: true},
		{method: http.MethodPost, path: "/v1beta/models/gemini-2.5-flash:generateContent"},
	} {
		t.Run(testCase.path, func(t *testing.T) {
			request := httptest.NewRequest(testCase.method, testCase.path, strings.NewReader(`{}`))
			request.Header.Set("x-goog-api-key", "veotestkey")
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			if testCase.toPlugin {
				assert.Equal(t, fmt.Sprintf("plugin google for user %d", user.Id), recorder.Body.String())
				return
			}
			assert.Equal(t, http.StatusNotFound, recorder.Code)
			assert.Contains(t, recorder.Body.String(), `"code":"model_not_found"`)
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestVolcengineTTS3NativeRelayBillingAndGuards(t *testing.T) {
	setupRelayRouterTestDB(t)
	require.NoError(t, i18n.Init())
	ratio_setting.InitRatioSettings()
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.SystemTask{}, &model.QuotaData{}, &model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}, &model.VolcengineTTSVoice{}))

	prevMem, prevLog, prevBatch, prevRetry, prevCount := common.MemoryCacheEnabled, common.LogConsumeEnabled, common.BatchUpdateEnabled, common.RetryTimes, constant.CountToken
	prevTrust := operation_setting.GetQuotaSetting().TrustQuotaUSD
	common.MemoryCacheEnabled, common.LogConsumeEnabled, common.BatchUpdateEnabled, common.RetryTimes, constant.CountToken = true, true, false, 2, true
	operation_setting.GetQuotaSetting().TrustQuotaUSD = 0
	t.Cleanup(func() {
		common.MemoryCacheEnabled, common.LogConsumeEnabled, common.BatchUpdateEnabled, common.RetryTimes, constant.CountToken = prevMem, prevLog, prevBatch, prevRetry, prevCount
		operation_setting.GetQuotaSetting().TrustQuotaUSD = prevTrust
		_ = config.GlobalConfig.LoadFromDB(map[string]string{
			"billing_setting.billing_mode": `{}`,
			"billing_setting.billing_expr": `{}`,
		})
	})

	// Volcengine list prices, billed in CNY at a 1:1 USD ratio:
	// synthesis = 1.5 CNY / 10k characters => p * 150; voice-clone demo text
	// (声音复刻 2.0, one per rune) = 3 CNY / 10k characters => p * 300; voice
	// query/design = free => fixed(0). With QuotaPerUnit=500000:
	// one synthesis billing character = 75 quota; one demo character = 150 quota.
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"group_ratio_setting.group_ratio": `{"default":1}`,
		"billing_setting.billing_mode":    `{"doubao-seed-tts-3.0":"tiered_expr","doubao-seed-tts-3.0-voice-clone":"tiered_expr","doubao-seed-tts-3.0-voice-query":"tiered_expr","doubao-seed-tts-3.0-voice-design":"tiered_expr","doubao-seed-tts-3.0-bad-voice-clone":"tiered_expr","doubao-seed-tts-3.0-bad-voice-query":"tiered_expr"}`,
		"billing_setting.billing_expr":    `{"doubao-seed-tts-3.0":"tier(\"base\", p * 150)","doubao-seed-tts-3.0-voice-clone":"tier(\"base\", p * 300)","doubao-seed-tts-3.0-voice-query":"tier(\"request\", fixed(0))","doubao-seed-tts-3.0-voice-design":"tier(\"request\", fixed(0))","doubao-seed-tts-3.0-bad-voice-clone":"tier(\"request\", fixed(0.5))","doubao-seed-tts-3.0-bad-voice-query":"tier(\"request\", fixed(0.5))"}`,
	}))

	service.InitHttpClient()
	origTransport := service.GetHttpClient().Transport
	t.Cleanup(func() { service.GetHttpClient().Transport = origTransport })

	var upstreamHits atomic.Int32
	streamOK := "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n{\"event\":\"audio\",\"audio\":\"AA==\"}\n{\"event\":\"final\",\"reason\":\"TTS_STREAM_FINAL_REASON_CLOSED\"}\n"
	okTransport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		upstreamHits.Add(1)
		if strings.HasSuffix(req.URL.Path, "/streaming") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
				Body:       io.NopCloser(strings.NewReader(streamOK)),
			}, nil
		}
		bodyBytes, _ := io.ReadAll(req.Body)
		speaker := gjson.GetBytes(bodyBytes, "custom_speaker_id").String()
		if speaker == "" {
			speaker = "S_1"
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"speaker_id":%q,"status":2}`, speaker))),
		}, nil
	})
	service.GetHttpClient().Transport = okTransport

	ch := &model.Channel{
		Type:   constant.ChannelTypeVolcEngine,
		Key:    "volc-speech-api-key",
		Status: common.ChannelStatusEnabled,
		Name:   "volc-tts3",
		Models: "doubao-seed-tts-3.0,doubao-seed-tts-3.0-voice-clone,doubao-seed-tts-3.0-voice-query,doubao-seed-tts-3.0-voice-design,doubao-seed-tts-3.0-bad-voice-clone,doubao-seed-tts-3.0-bad-voice-query",
		Group:  "default",
	}
	require.NoError(t, ch.Insert())
	model.InitChannelCache()

	user := model.User{Username: "tts3-user", Status: common.UserStatusEnabled, Group: "default", Quota: 50}
	require.NoError(t, model.DB.Create(&user).Error)
	require.NoError(t, model.DB.Create(&model.Token{
		UserId:         user.Id,
		Key:            "tts3token",
		Status:         common.TokenStatusEnabled,
		ExpiredTime:    -1,
		UnlimitedQuota: true,
		Group:          "default",
	}).Error)

	engine := gin.New()
	SetRelayRouter(engine)

	call := func(path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tts3token")
		req.Header.Set("Content-Type", "application/json")
		engine.ServeHTTP(rec, req)
		return rec
	}

	// 1. Pre-consume must count Han characters as 2 each: "你好世界" = 8 chars = 600 quota > 50 wallet.
	upstreamHits.Store(0)
	rec := call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"你好世界"}`)
	assert.Equal(t, http.StatusForbidden, rec.Code, "8 billable chars (600 quota) must fail pre-consume against 50 quota: %s", rec.Body.String())
	assert.Zero(t, upstreamHits.Load())

	// Top up user for the remaining assertions (the 138 CNY slot fee is 69,000,000 quota).
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", user.Id).Update("quota", 200_000_000).Error)

	// 2. Plain text starting with '<' must bill full characters (< + 你(2) + 好(2) + > = 6 chars = 60 quota), never 0.
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"<你好>"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	var refreshed model.User
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, 200_000_000-450, refreshed.Quota)

	// 3. SSML markup is included in the provider's character billing.
	// This request is 45 billable characters, including the alias text and tags.
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"ssml":"<speak><sub alias=\"人工智能\">AI</sub></speak>"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, 200_000_000-450-3_375, refreshed.Quota)

	// 4. SSML bounds & validity: oversized SSML, tag-only SSML, and malformed SSML must be rejected with 400 before upstream.
	upstreamHits.Store(0)
	oversizedSSML := "<speak>" + strings.Repeat("a", 10001) + "</speak>"
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", fmt.Sprintf(`{"ssml":%q}`, oversizedSSML)).Code)
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"ssml":"<speak><break time=\"500ms\"/></speak>"}`).Code)
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"ssml":"<speak><p>unclosed</speak>"}`).Code)
	assert.Zero(t, upstreamHits.Load())

	// 5. Cross-endpoint model arbitrage guards.
	upstreamHits.Store(0)
	// Synthesis model used on voice-clone must be rejected.
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/tts/doubao-seed-tts-3.0/voice-clone", `{"speaker_id":"S_1"}`).Code)
	// Free voice-query model used on voice-clone must be rejected.
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/tts/doubao-seed-tts-3.0-voice-query/voice-clone", `{"speaker_id":"S_1"}`).Code)
	// Free voice-query model used on streaming synthesis must be rejected.
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0-voice-query/zh_female_test/streaming", `{"text":"你好"}`).Code)
	// Voice-clone model misconfigured with request pricing (instead of per-character pricing) must be rejected before upstream.
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/tts/doubao-seed-tts-3.0-bad-voice-clone/voice-clone", `{"speaker_id":"S_1"}`).Code)
	// Spoofed body model_id different from URL :model must be rejected with 400 before upstream.
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"你好","model_id":"other-expensive-model"}`).Code)
	// Duplicate JSON keys (model_id, text, ssml) and whitespace-only text must be rejected with 400 before upstream.
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"model_id":"doubao-seed-tts-3.0","model_id":"other-expensive-model","text":"你好"}`).Code)
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"长文本绕过计费","text":"a"}`).Code)
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"   "}`).Code)
	assert.Zero(t, upstreamHits.Load())

	// 5b. Voice management pricing must match Volcengine: clone bills demo_text
	// per rune at 3 CNY / 10k characters, query/design are free.
	assert.Equal(t, http.StatusBadRequest, call("/volcengine/v1/tts/doubao-seed-tts-3.0-bad-voice-query/voice-query", `{"speaker_id":"S_1"}`).Code)
	assert.Zero(t, upstreamHits.Load())

	quotaBeforeClone := refreshed.Quota
	rec = call("/volcengine/v1/tts/doubao-seed-tts-3.0-voice-clone/voice-clone",
		`{"speaker_id":"custom_speaker_id","custom_speaker_id":"S_1","audio":{"data":"AA=="},"extra_params":{"demo_text":"测试"}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeClone-2*150, refreshed.Quota, "demo_text bills 2 runes at 3 CNY / 10k characters")
	var storedVoice model.VolcengineTTSVoice
	require.NoError(t, model.DB.Where("channel_id = ? AND speaker_id = ?", ch.Id, "S_1").First(&storedVoice).Error)
	assert.Zero(t, storedVoice.ActivatedAt)

	// Query and design are free and must not change the wallet.
	quotaBeforeQuery := refreshed.Quota
	rec = call("/volcengine/v1/tts/doubao-seed-tts-3.0-voice-query/voice-query", `{"speaker_id":"S_1"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	rec = call("/volcengine/v1/tts/doubao-seed-tts-3.0-voice-design/voice-design", `{"prompt":"温柔女声"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeQuery, refreshed.Quota, "voice query/design are free per Volcengine pricing")

	// 5c. The post-paid voice-slot fee (138 CNY = 69,000,000 quota) is charged
	// once, on the first synthesis with the voice; later syntheses only pay
	// characters.
	quotaBeforeFirstSynth := refreshed.Quota
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/S_1/streaming", `{"text":"你好"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeFirstSynth-69_000_000-4*75, refreshed.Quota)

	quotaBeforeSecondSynth := refreshed.Quota
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/S_1/streaming", `{"text":"你好"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeSecondSynth-4*75, refreshed.Quota, "the slot fee is charged only once")

	// 5d. A failed first synthesis releases the slot claim, so the next
	// successful synthesis charges the fee.
	rec = call("/volcengine/v1/tts/doubao-seed-tts-3.0-voice-clone/voice-clone",
		`{"speaker_id":"custom_speaker_id","custom_speaker_id":"S_fail","audio":{"data":"AA=="}}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var storedFail model.VolcengineTTSVoice
	require.NoError(t, model.DB.Where("channel_id = ? AND speaker_id = ?", ch.Id, "S_fail").First(&storedFail).Error)
	assert.Zero(t, storedVoice.ActivatedAt)

	service.GetHttpClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader("{\"event\":\"error\",\"error\":{\"code\":\"400\",\"message\":\"content audit failed\"}}\n")),
		}, nil
	})
	quotaBeforeFailedSynth := refreshed.Quota
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/S_fail/streaming", `{"text":"你好"}`)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	for deadline := time.Now().Add(2 * time.Second); gopool.WorkerCount() > 0 && time.Now().Before(deadline); {
		time.Sleep(2 * time.Millisecond)
	}
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeFailedSynth, refreshed.Quota, "a failed synthesis must refund the character charge and the slot claim")
	require.NoError(t, model.DB.Where("channel_id = ? AND speaker_id = ?", ch.Id, "S_fail").First(&storedFail).Error)
	assert.Zero(t, storedFail.ActivatedAt)

	service.GetHttpClient().Transport = okTransport
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/S_fail/streaming", `{"text":"你好"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeFailedSynth-69_000_000-4*75, refreshed.Quota)

	// 6. Mid-stream upstream drop after writing audio must NOT retry a second channel or append OpenAI error JSON, and must refund the broken synthesis.
	ch2 := &model.Channel{
		Type:   constant.ChannelTypeVolcEngine,
		Key:    "volc-speech-api-key-2",
		Status: common.ChannelStatusEnabled,
		Name:   "volc-tts3-backup",
		Models: "doubao-seed-tts-3.0",
		Group:  "default",
	}
	require.NoError(t, ch2.Insert())
	model.InitChannelCache()

	upstreamHits.Store(0)
	quotaBeforeDrop := refreshed.Quota
	partialPrefix := "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n{\"event\":\"audio\",\"audio\":\"AA==\"}\n"
	service.GetHttpClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		upstreamHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(io.MultiReader(bytes.NewReader([]byte(partialPrefix)), io.MultiReader(&brokenStreamReader{}))),
		}, nil
	})
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"你好"}`)
	for deadline := time.Now().Add(2 * time.Second); gopool.WorkerCount() > 0 && time.Now().Before(deadline); {
		time.Sleep(2 * time.Millisecond)
	}
	assert.Equal(t, int32(1), upstreamHits.Load(), "must not retry a second channel once stream bytes were flushed")
	assert.Equal(t, partialPrefix, rec.Body.String(), "must not append OpenAI JSON error onto a partial JSONL stream")
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeDrop, refreshed.Quota, "upstream broken synthesis must refund reserved quota")

	// 6b. Post-audio mid-stream error event must NOT retry a second channel and must refund reserved quota.
	upstreamHits.Store(0)
	midStreamErr := partialPrefix + "{\"event\":\"error\",\"error\":{\"code\":\"500\",\"message\":\"mid-stream crash\"}}\n"
	service.GetHttpClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		upstreamHits.Add(1)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(midStreamErr)),
		}, nil
	})
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"你好"}`)
	for deadline := time.Now().Add(2 * time.Second); gopool.WorkerCount() > 0 && time.Now().Before(deadline); {
		time.Sleep(2 * time.Millisecond)
	}
	assert.Equal(t, int32(1), upstreamHits.Load(), "post-audio error event must not retry a second channel")
	assert.Equal(t, midStreamErr, rec.Body.String())
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeDrop, refreshed.Quota, "post-audio error event must refund reserved quota")

	// 6c. Pre-audio HTTP 200 rate-limit / 5xx envelope on first channel must retry backup channel and succeed cleanly.
	upstreamHits.Store(0)
	service.GetHttpClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempt := upstreamHits.Add(1)
		if attempt == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header: http.Header{
					"Content-Type":      []string{"text/plain; charset=utf-8"},
					"X-Api-Status-Code": []string{"45000292"},
					"X-Api-Message":     []string{"qps limit exceeded"},
					"X-Tt-Logid":        []string{"failed-channel-logid"},
				},
				Body: io.NopCloser(strings.NewReader("")),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": []string{"text/plain; charset=utf-8"},
				"X-Tt-Logid":   []string{"ok-channel-logid"},
			},
			Body: io.NopCloser(strings.NewReader(streamOK)),
		}, nil
	})
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"你好"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, int32(2), upstreamHits.Load(), "pre-audio 429 envelope must failover to backup channel")
	assert.Equal(t, "ok-channel-logid", rec.Header().Get("X-Tt-Logid"))
	assert.Empty(t, rec.Header().Get("X-Api-Status-Code"), "failed attempt header must not leak to retried response")
	require.NoError(t, model.DB.First(&refreshed, user.Id).Error)
	assert.Equal(t, quotaBeforeDrop-4*75, refreshed.Quota)

	// 7. A global SSE ping must not be written into the native JSONL stream.
	generalSettings := operation_setting.GetGeneralSetting()
	prevPingEnabled, prevPingSeconds := generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds
	generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds = true, 1
	t.Cleanup(func() {
		generalSettings.PingIntervalEnabled, generalSettings.PingIntervalSeconds = prevPingEnabled, prevPingSeconds
	})
	service.GetHttpClient().Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		time.Sleep(1200 * time.Millisecond)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}},
			Body:       io.NopCloser(strings.NewReader(streamOK)),
		}, nil
	})
	rec = call("/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/zh_female_test/streaming", `{"text":"你好"}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, streamOK, rec.Body.String(), "an SSE ping must not be injected into the native JSONL stream")
	assert.Equal(t, "text/plain; charset=utf-8", rec.Header().Get("Content-Type"))
}

type brokenStreamReader struct{}

func (*brokenStreamReader) Read([]byte) (int, error) {
	return 0, io.ErrUnexpectedEOF
}

func setupRelayRouterTestDB(t *testing.T) {
	t.Helper()

	gin.SetMode(gin.TestMode)
	originalIsMasterNode := common.IsMasterNode
	originalRedisEnabled := common.RedisEnabled
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")

	common.IsMasterNode = false
	common.RedisEnabled = false
	common.SQLitePath = fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))
	require.NoError(t, model.InitDB())
	model.LOG_DB = model.DB
	require.NoError(t, model.DB.AutoMigrate(&model.User{}, &model.Token{}, &model.Ability{}))

	t.Cleanup(func() {
		if sqlDB, err := model.DB.DB(); err == nil {
			_ = sqlDB.Close()
		}
		common.IsMasterNode = originalIsMasterNode
		common.RedisEnabled = originalRedisEnabled
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	})
}
