package volcengine

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	channelconstant "github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	tts3VoiceClonePath  = "/api/v3/tts/voice_clone"
	tts3VoiceQueryPath  = "/api/v3/tts/get_voice"
	tts3VoiceDesignPath = "/api/v3/tts/voice_design"
)

// isTTS3JSON reports whether the request is one of the vendor's synchronous
// voice management calls, whose bodies are forwarded as they came.
func isTTS3JSON(info *relaycommon.RelayInfo) bool {
	if info == nil {
		return false
	}
	switch info.RelayMode {
	case constant.RelayModeVolcTT3VoiceClone,
		constant.RelayModeVolcTT3VoiceQuery,
		constant.RelayModeVolcTT3VoiceDesign:
		return true
	default:
		return false
	}
}

func tts3JSONPath(relayMode int) (string, bool) {
	switch relayMode {
	case constant.RelayModeVolcTT3VoiceClone:
		return tts3VoiceClonePath, true
	case constant.RelayModeVolcTT3VoiceQuery:
		return tts3VoiceQueryPath, true
	case constant.RelayModeVolcTT3VoiceDesign:
		return tts3VoiceDesignPath, true
	default:
		return "", false
	}
}

// tts3EndpointBase returns the vendor's host for the native TTS APIs. The
// channel's default address belongs to the Ark API, not the speech service.
func tts3EndpointBase(info *relaycommon.RelayInfo) string {
	base := tts3BaseURL
	if info.ChannelBaseUrl != "" && info.ChannelBaseUrl != channelconstant.GetChannelBaseURL(channelconstant.ChannelTypeVolcEngine) {
		base = info.ChannelBaseUrl
	}
	return strings.TrimRight(base, "/")
}

func isTTS3OKCode(code string) bool {
	switch strings.ToUpper(strings.TrimSpace(code)) {
	case "", "0", "200", "3000", "20000000", "OK", "SUCCESS":
		return true
	default:
		return false
	}
}

// buildTTS3UpstreamError classifies vendor error codes returned inside an HTTP
// 200 envelope so rate-limit and 5xx channel failures can fail over across
// channels before response bytes are flushed, while client errors stop fast.
func buildTTS3UpstreamError(code, msg string, allowRetry bool) *types.NewAPIError {
	trimmedCode := strings.TrimSpace(code)
	lowerCode := strings.ToLower(trimmedCode)
	lowerMsg := strings.ToLower(strings.TrimSpace(msg))

	statusCode := http.StatusBadRequest
	retryable := false

	switch {
	case trimmedCode == "401" || strings.Contains(lowerCode, "unauthorized") || strings.Contains(lowerCode, "unauthenticated"):
		statusCode = http.StatusUnauthorized
		retryable = true
	case trimmedCode == "403" || strings.Contains(lowerCode, "forbidden") || strings.Contains(lowerCode, "permission_denied"):
		statusCode = http.StatusForbidden
		retryable = true
	case trimmedCode == "429" || trimmedCode == "45000292" || strings.HasPrefix(trimmedCode, "429") ||
		strings.Contains(lowerCode, "rate_limit") || strings.Contains(lowerCode, "ratelimit") ||
		strings.Contains(lowerCode, "qps") || strings.Contains(lowerCode, "concurrency") ||
		strings.Contains(lowerCode, "quota_exceeded") || strings.Contains(lowerMsg, "qps limit") ||
		strings.Contains(lowerMsg, "rate limit") || strings.Contains(lowerMsg, "too many requests") ||
		strings.Contains(lowerMsg, "concurrency") || strings.Contains(lowerMsg, "quota exceeded"):
		statusCode = http.StatusTooManyRequests
		retryable = true
	default:
		if n, err := strconv.Atoi(trimmedCode); err == nil {
			// Volcengine documents server-side failures as 8-digit codes
			// starting with 5 (for example 50001201); any such code may fail
			// over to another channel.
			if (n >= 500 && n <= 599) || (n >= 50000 && n <= 59999) || (n >= 50000000 && n <= 59999999) {
				statusCode = http.StatusBadGateway
				retryable = true
			}
		} else if strings.Contains(lowerCode, "internal") || strings.Contains(lowerCode, "server_error") ||
			strings.Contains(lowerCode, "unavailable") || strings.Contains(lowerCode, "timeout") {
			statusCode = http.StatusBadGateway
			retryable = true
		}
	}

	err := fmt.Errorf("volcengine error: %s", msg)
	if !allowRetry || !retryable {
		return types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponse, statusCode, types.ErrOptionWithSkipRetry())
	}
	return types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponse, statusCode)
}

// tts3PayloadError inspects Volcengine speech JSON payloads and response
// headers for vendor-level errors returned inside an HTTP 200 envelope.
func tts3PayloadError(header http.Header, raw []byte, allowRetry bool) *types.NewAPIError {
	if header != nil {
		headerCode := strings.TrimSpace(header.Get("X-Api-Status-Code"))
		if !isTTS3OKCode(headerCode) {
			msg := strings.TrimSpace(header.Get("X-Api-Message"))
			if msg == "" {
				msg = fmt.Sprintf("volcengine api status code %s", headerCode)
			}
			return buildTTS3UpstreamError(headerCode, msg, allowRetry)
		}
	}

	if !gjson.ValidBytes(raw) {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("invalid JSON response from volcengine: %w", errors.New("malformed JSON")),
			types.ErrorCodeBadResponseBody,
			http.StatusBadGateway,
			types.ErrOptionWithSkipRetry(),
		)
	}
	parsed := gjson.ParseBytes(raw)
	if !parsed.IsObject() {
		return types.NewErrorWithStatusCode(
			fmt.Errorf("unexpected response root from volcengine: %w", errors.New("expected JSON object")),
			types.ErrorCodeBadResponseBody,
			http.StatusBadGateway,
			types.ErrOptionWithSkipRetry(),
		)
	}

	if baseCode := parsed.Get("BaseResp.StatusCode"); baseCode.Exists() && baseCode.Type != gjson.Null && !isTTS3OKCode(baseCode.String()) {
		codeStr := strings.TrimSpace(baseCode.String())
		msg := strings.TrimSpace(parsed.Get("BaseResp.StatusMessage").String())
		if msg == "" {
			msg = fmt.Sprintf("BaseResp.StatusCode=%s", codeStr)
		}
		return buildTTS3UpstreamError(codeStr, msg, allowRetry)
	}

	if errField := parsed.Get("error"); errField.Exists() && errField.Type != gjson.Null {
		msg := strings.TrimSpace(errField.Get("message").String())
		code := strings.TrimSpace(errField.Get("code").String())
		if msg == "" {
			msg = strings.TrimSpace(errField.Get("type").String())
		}
		if msg == "" {
			msg = strings.TrimSpace(errField.String())
		}
		if msg != "" && msg != "{}" {
			if code != "" {
				msg = fmt.Sprintf("%s (code %s)", msg, code)
			}
			return buildTTS3UpstreamError(code, msg, allowRetry)
		}
	}

	for _, key := range []string{"code", "status_code"} {
		field := parsed.Get(key)
		if field.Exists() && field.Type != gjson.Null && !isTTS3OKCode(field.String()) {
			codeStr := strings.TrimSpace(field.String())
			msg := strings.TrimSpace(parsed.Get("message").String())
			if msg == "" {
				msg = strings.TrimSpace(parsed.Get("msg").String())
			}
			if msg == "" {
				msg = fmt.Sprintf("%s=%s", key, codeStr)
			}
			return buildTTS3UpstreamError(codeStr, msg, allowRetry)
		}
	}
	return nil
}

// handleTTS3JSONResponse relays a native JSON reply unchanged. Voice
// management calls are priced per request, so a validated 200 reply reports
// one billable token for fixed/per-request settlement while vendor errors
// embedded in a 200 envelope fail without charging.
func handleTTS3JSONResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (any, *types.NewAPIError) {
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return nil, types.NewErrorWithStatusCode(readErr, types.ErrorCodeReadResponseBodyFailed, http.StatusBadGateway)
	}
	if apiErr := tts3PayloadError(resp.Header, body, true); apiErr != nil {
		return nil, apiErr
	}
	copyTTS3ResponseHeaders(c, resp)
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Status(http.StatusOK)
	if _, writeErr := c.Writer.Write(body); writeErr != nil {
		logger.LogWarn(c, common.LogText("failed to write volcengine TTS 3.0 JSON response: %v", writeErr))
	}
	recordCreatedTTS3Voice(c, info, body)
	if info != nil && info.RelayMode == constant.RelayModeVolcTT3VoiceClone {
		// Voice cloning bills its demo text (声音复刻 2.0), not a request.
		if request, ok := info.Request.(*dto.AudioRequest); ok {
			chars := request.NativeBillingChars
			return &dto.Usage{PromptTokens: chars, CompletionTokens: 0, TotalTokens: chars}, nil
		}
	}
	return &dto.Usage{
		PromptTokens:     1,
		CompletionTokens: 0,
		TotalTokens:      1,
	}, nil
}

// recordCreatedTTS3Voice remembers a post-paid voice created through the
// voice-clone API. The relay records it after a successful response so the
// one-time voice-slot fee can be charged on the voice's first synthesis.
// Voice design is excluded: it requires a `S_` pre-paid voice slot that was
// already paid for when it was purchased, so recording it would charge the
// post-paid slot fee a second time.
func recordCreatedTTS3Voice(c *gin.Context, info *relaycommon.RelayInfo, body []byte) {
	if c == nil || info == nil || info.RelayMode != constant.RelayModeVolcTT3VoiceClone {
		return
	}
	speakerID := strings.TrimSpace(gjson.GetBytes(body, "speaker_id").String())
	if speakerID == "" {
		return
	}
	request, ok := info.Request.(*dto.AudioRequest)
	if !ok || request == nil {
		return
	}
	// Only custom speaker IDs are post-paid; an existing speaker_id was
	// already bought as a pre-paid slot and must not be charged again.
	if strings.TrimSpace(gjson.GetBytes(request.NativeBody, "speaker_id").String()) != "custom_speaker_id" {
		return
	}
	c.Set(relaycommon.ContextKeyVolcengineCreatedVoice, speakerID)
}
