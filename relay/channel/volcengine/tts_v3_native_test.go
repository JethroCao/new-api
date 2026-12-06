package volcengine

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTTS3BillingCharacters(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
	}{
		{"empty", "", 0},
		{"documented example", "你好，world!", 11},
		{"han counts twice", "你好", 4},
		{"latin and punctuation", "ab, ", 4},
		{"japanese kanji and kana", "日本のアニメ", 8},
		{"mixed", "A中B", 4},
		{"inline emotion tag", "[happy]你好", 11},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tts3BillingCharacters(tt.text))
		})
	}
}

func TestTTS3BillingText(t *testing.T) {
	assert.Equal(t, "你好", tts3BillingText(&dto.AudioRequest{Input: "你好"}))
	// Plain text starting with '<' is NOT SSML and must never be stripped to zero.
	assert.Equal(t, "<你好，world!>", tts3BillingText(&dto.AudioRequest{Input: "<你好，world!>"}))
	assert.Equal(t, "<未闭合文本", tts3BillingText(&dto.AudioRequest{Input: "<未闭合文本"}))
	ssml := `<speak rate="1"><p>你好</p><p>世界</p></speak>`
	assert.Equal(t, ssml, tts3BillingText(&dto.AudioRequest{Input: ssml}))
	assert.Equal(t, 46, tts3BillingCharacters(ssml))
	assert.Equal(t, `<speak><p>你好</p><sub alias="人工智能">AI</sub><p>世界 &amp; 未来</p></speak>`, tts3BillingText(&dto.AudioRequest{Input: `<speak><p>你好</p><sub alias="人工智能">AI</sub><p>世界 &amp; 未来</p></speak>`}))
	assert.Equal(t, "", tts3BillingText(nil))
}

func TestTTS3RequestURL(t *testing.T) {
	url, err := tts3RequestURL(tts3BaseURL, "zh_female_tianmei")
	require.NoError(t, err)
	assert.Equal(t, "https://voice.cn-beijing.volces.com/api/v3/text-to-speech/zh_female_tianmei/streaming", url)

	url, err = tts3RequestURL("https://proxy.example/", "voice id")
	require.NoError(t, err)
	assert.Equal(t, "https://proxy.example/api/v3/text-to-speech/voice%20id/streaming", url)

	_, err = tts3RequestURL(tts3BaseURL, "  ")
	require.Error(t, err)
}

func TestTTS3NativeBody(t *testing.T) {
	body, err := tts3NativeBody([]byte(`{"text":"hello"}`), "doubao-seed-tts-3.0")
	require.NoError(t, err)
	assert.JSONEq(t, `{"text":"hello","model_id":"doubao-seed-tts-3.0"}`, string(body))

	// Matching explicit model_id is accepted.
	body, err = tts3NativeBody([]byte(`{"text":"hello","model_id":"doubao-seed-tts-3.0"}`), "doubao-seed-tts-3.0")
	require.NoError(t, err)
	assert.JSONEq(t, `{"text":"hello","model_id":"doubao-seed-tts-3.0"}`, string(body))

	// Mismatched explicit model_id must be rejected to prevent model-price spoofing.
	_, err = tts3NativeBody([]byte(`{"text":"hello","model_id":"other-expensive-model"}`), "doubao-seed-tts-3.0")
	require.Error(t, err)

	// Duplicate model_id keys must be rejected so a trailing key cannot smuggle a different model upstream.
	_, err = tts3NativeBody([]byte(`{"model_id":"doubao-seed-tts-3.0","model_id":"other-expensive-model","text":"hello"}`), "doubao-seed-tts-3.0")
	require.Error(t, err)
	_, err = tts3NativeBody([]byte(`{"model_id":"","model_id":"other-expensive-model","text":"hello"}`), "doubao-seed-tts-3.0")
	require.Error(t, err)

	_, err = tts3NativeBody(nil, "doubao-seed-tts-3.0")
	require.Error(t, err)
	_, err = tts3NativeBody([]byte("not json"), "doubao-seed-tts-3.0")
	require.Error(t, err)
}

func TestSetupTTS3Header(t *testing.T) {
	header := http.Header{}
	require.NoError(t, setupTTS3Header(&header, "api-key"))
	assert.Equal(t, "api-key", header.Get("X-Api-Key"))
	assert.Equal(t, "application/json", header.Get("Content-Type"))
	assert.NotEmpty(t, header.Get("X-Request-Id"))
	assert.Equal(t, header.Get("X-Request-Id"), header.Get("X-Api-Request-Id"))

	header = http.Header{}
	require.Error(t, setupTTS3Header(&header, "appid|token"))

	// Adaptor.SetupRequestHeader must not forward a synthetic Accept: text/event-stream when client omitted Accept.
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/v/streaming", nil)
	c.Request.Header.Set("Content-Type", "application/json")
	adaptor := &Adaptor{}
	upHeader := http.Header{}
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{ApiKey: "api-key"},
		RelayMode:   constant.RelayModeAudioSpeechNative,
		IsStream:    true,
	}
	require.NoError(t, adaptor.SetupRequestHeader(c, &upHeader, info))
	assert.Empty(t, upHeader.Get("Accept"))
}

func TestHandleTTS3NativeResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("relays valid JSONL stream and bills characters", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/v/streaming", nil)

		stream := "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n" +
			"{\"event\":\"audio\",\"audio\":\"AA==\"}\n" +
			"{\"event\":\"final\",\"reason\":\"TTS_STREAM_FINAL_REASON_CLOSED\"}\n"
		response := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		}
		started := time.Now()
		info := &relaycommon.RelayInfo{
			RelayMode:         constant.RelayModeAudioSpeechNative,
			Request:           &dto.AudioRequest{Input: "你好"},
			StartTime:         started,
			FirstResponseTime: started.Add(-time.Second),
		}
		// Ensure SetFirstResponseTime works as initialized by GenRelayInfo.
		genRecorder := httptest.NewRecorder()
		genCtx, _ := gin.CreateTestContext(genRecorder)
		genCtx.Request = c.Request
		genInfo := relaycommon.GenRelayInfoOpenAIAudio(genCtx, &dto.AudioRequest{Input: "你好", VoiceID: "v"})
		genInfo.RelayMode = constant.RelayModeAudioSpeechNative
		info = genInfo

		usage, apiErr := handleTTS3NativeResponse(c, response, info)
		require.Nil(t, apiErr)
		assert.Equal(t, "text/plain; charset=utf-8", recorder.Header().Get("Content-Type"))
		assert.Equal(t, stream, recorder.Body.String())
		assert.True(t, info.HasSendResponse(), "first audio chunk must record FirstResponseTime")

		parsed, ok := usage.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 4, parsed.PromptTokens)
		assert.Equal(t, 0, parsed.CompletionTokens)
		assert.Equal(t, 4, parsed.TotalTokens)
	})

	t.Run("rejects pre-audio upstream JSONL error without billing or writing stream", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/v/streaming", nil)

		stream := "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n" +
			"{\"event\":\"error\",\"code\":400,\"message\":\"content audit failed\"}\n"
		response := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		}
		info := &relaycommon.RelayInfo{
			RelayMode: constant.RelayModeAudioSpeechNative,
			Request:   &dto.AudioRequest{Input: "你好"},
		}

		usage, apiErr := handleTTS3NativeResponse(c, response, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.False(t, c.Writer.Written())
		assert.Empty(t, recorder.Body.String())
	})

	t.Run("surfaces nested error event code and message", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/v/streaming", nil)

		stream := "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n" +
			"{\"event\":\"error\",\"error\":{\"type\":\"validation_error\",\"code\":\"400\",\"message\":\"content audit failed\"}}\n"
		response := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(stream)),
		}
		info := &relaycommon.RelayInfo{
			RelayMode: constant.RelayModeAudioSpeechNative,
			Request:   &dto.AudioRequest{Input: "你好"},
		}

		usage, apiErr := handleTTS3NativeResponse(c, response, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.False(t, c.Writer.Written())
		assert.Contains(t, apiErr.Error(), "content audit failed")
		assert.Contains(t, apiErr.Error(), "400")
	})

	t.Run("settles full usage when client disconnects after receiving audio", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		ctx, cancel := context.WithCancel(context.Background())
		c.Request = httptest.NewRequest(http.MethodPost, "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/v/streaming", nil).WithContext(ctx)
		c.Writer = &failingAfterFirstAudioWriter{ResponseWriter: c.Writer, cancel: cancel}

		chunk1 := "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n{\"event\":\"audio\",\"audio\":\"AA==\"}\n"
		chunk2 := "{\"event\":\"audio\",\"audio\":\"BB==\"}\n{\"event\":\"final\",\"reason\":\"TTS_STREAM_FINAL_REASON_CLOSED\"}\n"
		response := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(io.MultiReader(strings.NewReader(chunk1), strings.NewReader(chunk2))),
		}
		info := &relaycommon.RelayInfo{
			RelayMode: constant.RelayModeAudioSpeechNative,
			Request:   &dto.AudioRequest{Input: "你好"},
		}

		usage, apiErr := handleTTS3NativeResponse(c, response, info)
		require.Nil(t, apiErr)
		parsed, ok := usage.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 4, parsed.PromptTokens)
	})

	t.Run("marks mid-stream upstream read failure non-retryable after audio was written", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/v/streaming", nil)

		prefix := "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n{\"event\":\"audio\",\"audio\":\"AA==\"}\n"
		response := &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(io.MultiReader(bytes.NewReader([]byte(prefix)), errReader{err: io.ErrUnexpectedEOF})),
		}
		info := &relaycommon.RelayInfo{
			RelayMode: constant.RelayModeAudioSpeechNative,
			Request:   &dto.AudioRequest{Input: "你好"},
		}

		usage, apiErr := handleTTS3NativeResponse(c, response, info)
		require.NotNil(t, apiErr)
		assert.Nil(t, usage)
		assert.True(t, types.IsSkipRetryError(apiErr))
	})

	t.Run("fails and skips retry on post-audio error event or abnormal final or missing final", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			stream string
		}{
			{
				name: "post-audio error event",
				stream: "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n" +
					"{\"event\":\"audio\",\"audio\":\"AA==\"}\n" +
					"{\"event\":\"error\",\"error\":{\"code\":\"500\",\"message\":\"synthesis crashed\"}}\n",
			},
			{
				name: "post-audio abnormal final reason",
				stream: "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n" +
					"{\"event\":\"audio\",\"audio\":\"AA==\"}\n" +
					"{\"event\":\"final\",\"reason\":\"TTS_STREAM_FINAL_REASON_ERROR\"}\n",
			},
			{
				name: "post-audio EOF truncated before final",
				stream: "{\"event\":\"ready\",\"session_id\":\"s-1\"}\n" +
					"{\"event\":\"audio\",\"audio\":\"AA==\"}\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				c.Request = httptest.NewRequest(http.MethodPost, "/volcengine/v1/text-to-speech/doubao-seed-tts-3.0/v/streaming", nil)
				response := &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(tc.stream)),
				}
				info := &relaycommon.RelayInfo{
					RelayMode: constant.RelayModeAudioSpeechNative,
					Request:   &dto.AudioRequest{Input: "你好"},
				}
				usage, apiErr := handleTTS3NativeResponse(c, response, info)
				require.NotNil(t, apiErr, "incomplete/failed post-audio stream must not succeed and bill")
				assert.Nil(t, usage)
				assert.True(t, types.IsSkipRetryError(apiErr))
				assert.Equal(t, tc.stream, recorder.Body.String())
			})
		}
	})
}

type failingAfterFirstAudioWriter struct {
	gin.ResponseWriter
	wroteAudio bool
	cancel     context.CancelFunc
}

func (w *failingAfterFirstAudioWriter) Write(data []byte) (int, error) {
	if w.wroteAudio {
		if w.cancel != nil {
			w.cancel()
		}
		return 0, io.ErrClosedPipe
	}
	if bytes.Contains(data, []byte(`"event":"audio"`)) {
		w.wroteAudio = true
	}
	return w.ResponseWriter.Write(data)
}

type errReader struct {
	err error
}

func (r errReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestRecordCreatedTTS3Voice(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newContext := func() *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		return c
	}

	// Post-paid voice clone (custom_speaker_id) is recorded so its first
	// synthesis charges the one-time slot fee.
	c := newContext()
	recordCreatedTTS3Voice(c, &relaycommon.RelayInfo{
		RelayMode: constant.RelayModeVolcTT3VoiceClone,
		Request:   &dto.AudioRequest{NativeBody: []byte(`{"speaker_id":"custom_speaker_id","custom_speaker_id":"StudioVoice_01"}`)},
	}, []byte(`{"speaker_id":"StudioVoice_01","status":2}`))
	assert.Equal(t, "StudioVoice_01", c.GetString(relaycommon.ContextKeyVolcengineCreatedVoice))

	// Pre-paid voice clone (existing speaker_id) was already paid when the
	// slot was bought and must not be charged again.
	c = newContext()
	recordCreatedTTS3Voice(c, &relaycommon.RelayInfo{
		RelayMode: constant.RelayModeVolcTT3VoiceClone,
		Request:   &dto.AudioRequest{NativeBody: []byte(`{"speaker_id":"S_prepaid"}`)},
	}, []byte(`{"speaker_id":"S_prepaid","status":2}`))
	assert.Empty(t, c.GetString(relaycommon.ContextKeyVolcengineCreatedVoice))

	// Voice design only works on a purchased pre-paid voice slot, so its
	// response must never be recorded as a post-paid voice.
	c = newContext()
	recordCreatedTTS3Voice(c, &relaycommon.RelayInfo{
		RelayMode: constant.RelayModeVolcTT3VoiceDesign,
		Request:   &dto.AudioRequest{NativeBody: []byte(`{"speaker_id":"S_prepaid","text":"试听","prompt":{"text_prompt":"温柔女声"}}`)},
	}, []byte(`{"speaker_id":"S_prepaid","status":2,"demo_audio":"https://example/demo.mp3"}`))
	assert.Empty(t, c.GetString(relaycommon.ContextKeyVolcengineCreatedVoice))
}

func TestGetRequestURLTTS3Voice(t *testing.T) {
	adaptor := &Adaptor{}
	cases := []struct {
		mode int
		path string
	}{
		{constant.RelayModeVolcTT3VoiceClone, "/api/v3/tts/voice_clone"},
		{constant.RelayModeVolcTT3VoiceQuery, "/api/v3/tts/get_voice"},
		{constant.RelayModeVolcTT3VoiceDesign, "/api/v3/tts/voice_design"},
	}
	for _, tc := range cases {
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{},
			RelayMode:   tc.mode,
		}
		url, err := adaptor.GetRequestURL(info)
		require.NoError(t, err)
		assert.Equal(t, "https://voice.cn-beijing.volces.com"+tc.path, url)

		info.ChannelBaseUrl = "https://proxy.example/"
		url, err = adaptor.GetRequestURL(info)
		require.NoError(t, err)
		assert.Equal(t, "https://proxy.example"+tc.path, url)
	}
}

func TestHandleTTS3JSONResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("relays valid JSON response", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)

		body := `{"speaker_id":"S_test","status":2}`
		response := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{},
			RelayMode:   constant.RelayModeVolcTT3VoiceQuery,
			Request:     &dto.AudioRequest{},
		}

		usage, apiErr := handleTTS3JSONResponse(c, response, info)
		require.Nil(t, apiErr)
		assert.Equal(t, "application/json; charset=utf-8", recorder.Header().Get("Content-Type"))
		assert.Equal(t, body, recorder.Body.String())

		parsed, ok := usage.(*dto.Usage)
		require.True(t, ok)
		assert.Equal(t, 1, parsed.PromptTokens)
		assert.Equal(t, 1, parsed.TotalTokens)
	})

	for _, tc := range []struct {
		name       string
		header     map[string]string
		body       string
		wantStatus int
		wantRetry  bool
	}{
		{
			name:       "BaseResp non-zero client StatusCode",
			body:       `{"BaseResp":{"StatusCode":40001,"StatusMessage":"invalid audio sample"}}`,
			wantStatus: http.StatusBadRequest,
			wantRetry:  false,
		},
		{
			name:       "X-Api-Status-Code client failure header",
			header:     map[string]string{"X-Api-Status-Code": "45000000", "X-Api-Message": "invalid speaker", "X-Tt-Logid": "log-bad"},
			body:       `{}`,
			wantStatus: http.StatusBadRequest,
			wantRetry:  false,
		},
		{
			name:       "X-Api-Status-Code rate limit allows channel retry",
			header:     map[string]string{"X-Api-Status-Code": "45000292", "X-Api-Message": "qps limit exceeded", "X-Tt-Logid": "log-rl"},
			body:       `{}`,
			wantStatus: http.StatusTooManyRequests,
			wantRetry:  true,
		},
		{
			name:       "X-Api-Status-Code upstream 5xx allows channel retry",
			header:     map[string]string{"X-Api-Status-Code": "55000000", "X-Api-Message": "internal error"},
			body:       `{}`,
			wantStatus: http.StatusBadGateway,
			wantRetry:  true,
		},
		{
			name:       "top-level non-zero error code",
			body:       `{"code":400,"message":"bad voice design prompt"}`,
			wantStatus: http.StatusBadRequest,
			wantRetry:  false,
		},
		{
			name:       "invalid JSON body",
			body:       `not-json`,
			wantStatus: http.StatusBadGateway,
			wantRetry:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			headers := http.Header{}
			for k, v := range tc.header {
				headers.Set(k, v)
			}
			response := &http.Response{
				StatusCode: http.StatusOK,
				Header:     headers,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}
			info := &relaycommon.RelayInfo{
				ChannelMeta: &relaycommon.ChannelMeta{},
				RelayMode:   constant.RelayModeVolcTT3VoiceClone,
				Request:     &dto.AudioRequest{},
			}

			usage, apiErr := handleTTS3JSONResponse(c, response, info)
			require.NotNil(t, apiErr, "upstream error on HTTP 200 must not succeed and bill")
			assert.Nil(t, usage)
			assert.False(t, c.Writer.Written())
			assert.Empty(t, recorder.Header().Get("X-Tt-Logid"), "failed attempt must not pollute response headers")
			assert.Equal(t, tc.wantStatus, apiErr.StatusCode)
			assert.Equal(t, !tc.wantRetry, types.IsSkipRetryError(apiErr))
			assert.Error(t, apiErr.Err)
		})
	}
}

func TestGetRequestURLTTS3Native(t *testing.T) {
	adaptor := &Adaptor{}
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{},
		RelayMode:   constant.RelayModeAudioSpeechNative,
		Request:     &dto.AudioRequest{VoiceID: "zh_male_test"},
	}
	url, err := adaptor.GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "https://voice.cn-beijing.volces.com/api/v3/text-to-speech/zh_male_test/streaming", url)

	info.ChannelBaseUrl = "https://proxy.example"
	url, err = adaptor.GetRequestURL(info)
	require.NoError(t, err)
	assert.Equal(t, "https://proxy.example/api/v3/text-to-speech/zh_male_test/streaming", url)

	info.Request = &dto.AudioRequest{}
	_, err = adaptor.GetRequestURL(info)
	require.Error(t, err)
}

func TestTTS3UpstreamErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       string
		message    string
		wantStatus int
		wantRetry  bool
	}{
		{"8-digit server error retries", "50001201", "internal error", http.StatusBadGateway, true},
		{"concurrency limit retries", "45000000", "quota exceeded for types: concurrency", http.StatusTooManyRequests, true},
		{"client validation error stops", "45002001", "No readable text!", http.StatusBadRequest, false},
		{"legacy 5xx retries", "55000000", "服务端内部error", http.StatusBadGateway, true},
		{"explicit 429 retries", "429", "too many requests", http.StatusTooManyRequests, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			apiErr := buildTTS3UpstreamError(tc.code, tc.message, true)
			require.NotNil(t, apiErr)
			assert.Equal(t, tc.wantStatus, apiErr.StatusCode)
			assert.Equal(t, !tc.wantRetry, types.IsSkipRetryError(apiErr))
		})
	}
}

func TestVolcengineVoiceCloneDemoCharacters(t *testing.T) {
	chars, err := relaycommon.VolcengineVoiceCloneDemoCharacters([]byte(`{"extra_params":{"demo_text":"测试"}}`))
	require.NoError(t, err)
	assert.Equal(t, 2, chars, "voice cloning counts every rune once")

	chars, err = relaycommon.VolcengineVoiceCloneDemoCharacters([]byte(`{"speaker_id":"S_1"}`))
	require.NoError(t, err)
	assert.Zero(t, chars)

	_, err = relaycommon.VolcengineVoiceCloneDemoCharacters([]byte(`{"extra_params":{"demo_text":"a"},"extra_params":{"demo_text":"b"}}`))
	require.Error(t, err)

	_, err = relaycommon.VolcengineVoiceCloneDemoCharacters([]byte(`{"extra_params":{"demo_text":"a","demo_text":"b"}}`))
	require.Error(t, err)

	_, err = relaycommon.VolcengineVoiceCloneDemoCharacters([]byte(`not-json`))
	require.Error(t, err)
}

func TestExtractVolcengineSSMLTextAllowsXMLDeclaration(t *testing.T) {
	spoken, err := relaycommon.ExtractVolcengineSSMLText(`<?xml version="1.0"?><speak><p>你好</p></speak>`)
	require.NoError(t, err)
	assert.Equal(t, "你好", spoken)

	_, err = relaycommon.ExtractVolcengineSSMLText(`<speak><p>unclosed</speak>`)
	require.Error(t, err, "malformed SSML must still be rejected")
}
