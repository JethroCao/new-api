package volcengine

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
	appconstant "github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

const (
	tts3BaseURL            = "https://voice.cn-beijing.volces.com"
	tts3MaxPreAudioBytes   = 256 * 1024
	tts3DefaultMaxLineSize = 64 << 20
)

func isTTS3Native(info *relaycommon.RelayInfo) bool {
	return info != nil && info.RelayMode == constant.RelayModeAudioSpeechNative
}

func tts3AudioRequest(info *relaycommon.RelayInfo) *dto.AudioRequest {
	if info == nil {
		return nil
	}
	request, _ := info.Request.(*dto.AudioRequest)
	return request
}

// tts3RequestURL joins the vendor's native synthesize path for one voice.
func tts3RequestURL(baseURL, voiceID string) (string, error) {
	voiceID = strings.TrimSpace(voiceID)
	if voiceID == "" {
		return "", errors.New("voice_id is required")
	}
	return strings.TrimRight(baseURL, "/") + "/api/v3/text-to-speech/" + url.PathEscape(voiceID) + "/streaming", nil
}

// tts3NativeBody forwards the client's native JSON body while enforcing that
// model_id appears at most once and matches the routed/mapped model, preventing
// duplicate-key JSON smuggling or URL/body model mismatch.
func tts3NativeBody(rawBody []byte, upstreamModel string, allowedModels ...string) ([]byte, error) {
	if len(rawBody) == 0 {
		return nil, errors.New("request body is required")
	}
	if !ojson.ValidBytes(rawBody) || !ojson.GetBytesNoCopy(rawBody, "@this").IsObject() {
		return nil, errors.New("request body must be a valid JSON object")
	}

	var (
		copies    int
		field     ojson.Result
		memberErr error
	)
	ojson.GetBytesNoCopy(rawBody, "@this").ForEach(func(key, val ojson.Result) bool {
		if key.Str != "model_id" {
			return true
		}
		copies++
		if copies > 1 {
			memberErr = types.NewErrorWithStatusCode(
				errors.New("duplicate \"model_id\" field is not allowed"),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
			return false
		}
		field = val
		return true
	})
	if memberErr != nil {
		return nil, memberErr
	}

	if copies == 0 || field.Type == ojson.Null || (field.Type == ojson.String && strings.TrimSpace(field.Str) == "") {
		if upstreamModel == "" {
			return rawBody, nil
		}
		doc := ojson.NewDoc(rawBody)
		if err := relaycommon.SetJSONMember(doc, "", "model_id", upstreamModel); err != nil {
			return nil, err
		}
		return doc.Bytes(), nil
	}

	if field.Type != ojson.String {
		return nil, types.NewErrorWithStatusCode(
			errors.New("model_id must be a string"),
			types.ErrorCodeInvalidRequest,
			http.StatusBadRequest,
			types.ErrOptionWithSkipRetry(),
		)
	}

	given := strings.TrimSpace(field.Str)
	if upstreamModel != "" && given != upstreamModel {
		matched := false
		for _, candidate := range allowedModels {
			if candidate != "" && given == strings.TrimSpace(candidate) {
				matched = true
				break
			}
		}
		if !matched {
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("model_id %q does not match request model", given),
				types.ErrorCodeInvalidRequest,
				http.StatusBadRequest,
				types.ErrOptionWithSkipRetry(),
			)
		}
		doc := ojson.NewDoc(rawBody)
		if err := relaycommon.SetJSONMember(doc, "", "model_id", upstreamModel); err != nil {
			return nil, err
		}
		return doc.Bytes(), nil
	}
	return rawBody, nil
}

// tts3BillingCharacters counts the vendor's billable characters: Han
// characters (including Japanese kanji) count twice, every other rune once.
func tts3BillingCharacters(text string) int {
	return relaycommon.VolcengineTTS3BillingCharacters(text)
}

// tts3BillingText returns the exact input string used for billing. The
// provider counts SSML markup as ordinary input characters, so validation may
// parse SSML while billing still uses the original request text.
func tts3BillingText(request *dto.AudioRequest) string {
	if request == nil {
		return ""
	}
	return request.Input
}

// setupTTS3Header authenticates with the new console API key. A legacy
// "appid|token" channel key is rejected instead of being guessed at.
func setupTTS3Header(header *http.Header, apiKey string) error {
	if strings.Contains(apiKey, "|") {
		return errors.New("volcengine TTS 3.0 requires an API Key, not appid|token")
	}
	header.Set("X-Api-Key", apiKey)
	header.Set("Content-Type", "application/json")
	// The streaming endpoint documents the optional X-Request-Id, while the
	// voice management endpoints require X-Api-Request-Id and reject the
	// request without it. Send the same id under both names.
	requestID := generateRequestID()
	header.Set("X-Request-Id", requestID)
	header.Set("X-Api-Request-Id", requestID)
	return nil
}

func copyTTS3ResponseHeaders(c *gin.Context, resp *http.Response) {
	if resp == nil || resp.Header == nil {
		return
	}
	for _, name := range []string{"X-Tt-Logid", "X-Api-Status-Code", "X-Api-Request-Id", "X-Request-Id"} {
		if value := resp.Header.Get(name); value != "" {
			c.Header(name, value)
		}
	}
}

func tts3StreamLineLimit() int {
	if limit := appconstant.StreamScannerMaxBufferMB << 20; limit > 0 {
		return limit
	}
	return tts3DefaultMaxLineSize
}

func readTTS3Line(reader *bufio.Reader, maxBytes int) ([]byte, error) {
	var line []byte
	for {
		frag, err := reader.ReadSlice('\n')
		line = append(line, frag...)
		if len(line) > maxBytes {
			return nil, errors.New("volcengine TTS 3.0 stream event exceeds buffer limit")
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, err
	}
}

func tts3Usage(info *relaycommon.RelayInfo) *dto.Usage {
	req := tts3AudioRequest(info)
	// NativeBillingChars is computed during request validation; reuse it so
	// settlement matches the pre-consume quantity.
	characters := 0
	if req != nil {
		characters = req.NativeBillingChars
		if characters <= 0 {
			characters = tts3BillingCharacters(tts3BillingText(req))
		}
	}
	return &dto.Usage{
		PromptTokens:     characters,
		CompletionTokens: 0,
		TotalTokens:      characters,
	}
}

func tts3StreamEventError(trimmed []byte, allowRetry bool) *types.NewAPIError {
	if apiErr := tts3PayloadError(nil, trimmed, allowRetry); apiErr != nil {
		return apiErr
	}
	parsed := gjson.ParseBytes(trimmed)
	event := strings.TrimSpace(parsed.Get("event").String())
	if strings.EqualFold(event, "error") {
		msg := strings.TrimSpace(parsed.Get("error.message").String())
		code := strings.TrimSpace(parsed.Get("error.code").String())
		if msg == "" {
			msg = strings.TrimSpace(parsed.Get("message").String())
		}
		if msg == "" {
			msg = strings.TrimSpace(parsed.Get("reason").String())
		}
		if msg == "" {
			msg = "volcengine TTS 3.0 stream returned an error event"
		}
		if code != "" {
			msg = fmt.Sprintf("%s (code %s)", msg, code)
		}
		return buildTTS3UpstreamError(code, msg, allowRetry)
	}
	if strings.EqualFold(event, "final") {
		reason := strings.TrimSpace(parsed.Get("reason").String())
		if reason != "" && reason != "TTS_STREAM_FINAL_REASON_CLOSED" && reason != "TTS_STREAM_FINAL_REASON_FLUSHED" {
			err := fmt.Errorf("volcengine stream terminated early: %s", reason)
			if !allowRetry {
				return types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponse, http.StatusBadGateway, types.ErrOptionWithSkipRetry())
			}
			return types.NewErrorWithStatusCode(err, types.ErrorCodeBadResponse, http.StatusBadGateway)
		}
	}
	return nil
}

// handleTTS3NativeResponse relays the vendor's JSONL event stream byte-for-byte.
// Control lines before the first audio chunk are buffered briefly so an HTTP 200
// error frame can still fail cleanly without billing (and retry on 429/5xx);
// once audio is delivered, client disconnects settle the full character usage
// while mid-stream upstream errors or truncated streams skip channel retry and
// refund the incomplete synthesis.
func handleTTS3NativeResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (any, *types.NewAPIError) {
	defer resp.Body.Close()
	if resp.Header != nil {
		if headerCode := strings.TrimSpace(resp.Header.Get("X-Api-Status-Code")); !isTTS3OKCode(headerCode) {
			return nil, tts3PayloadError(resp.Header, []byte(`{}`), true)
		}
	}

	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	maxLineBytes := tts3StreamLineLimit()
	var preAudio bytes.Buffer
	audioDelivered := false
	sawFinal := false

	for {
		line, readErr := readTTS3Line(reader, maxLineBytes)
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if !audioDelivered {
				if len(trimmed) > 0 {
					if apiErr := tts3StreamEventError(trimmed, true); apiErr != nil {
						return nil, apiErr
					}
					parsed := gjson.ParseBytes(trimmed)
					event := strings.TrimSpace(parsed.Get("event").String())
					if strings.EqualFold(event, "final") {
						sawFinal = true
					}
					if event == "audio" && strings.TrimSpace(parsed.Get("audio").String()) != "" {
						audioDelivered = true
						if info != nil {
							info.SetFirstResponseTime()
						}
						copyTTS3ResponseHeaders(c, resp)
						c.Header("Content-Type", "text/plain; charset=utf-8")
						c.Status(http.StatusOK)
						if preAudio.Len() > 0 {
							if _, writeErr := c.Writer.Write(preAudio.Bytes()); writeErr != nil {
								logger.LogWarn(c, common.LogText("client disconnected during volcengine TTS 3.0 stream: %v", writeErr))
								return tts3Usage(info), nil
							}
							preAudio.Reset()
						}
						if _, writeErr := c.Writer.Write(line); writeErr != nil {
							logger.LogWarn(c, common.LogText("client disconnected during volcengine TTS 3.0 stream: %v", writeErr))
							return tts3Usage(info), nil
						}
						c.Writer.Flush()
					} else {
						if preAudio.Len()+len(line) > tts3MaxPreAudioBytes {
							return nil, types.NewErrorWithStatusCode(
								errors.New("volcengine TTS 3.0 stream exceeded pre-audio buffer without audio"),
								types.ErrorCodeBadResponseBody,
								http.StatusBadGateway,
								types.ErrOptionWithSkipRetry(),
							)
						}
						preAudio.Write(line)
					}
				} else if preAudio.Len()+len(line) <= tts3MaxPreAudioBytes {
					preAudio.Write(line)
				}
			} else {
				if _, writeErr := c.Writer.Write(line); writeErr != nil {
					logger.LogWarn(c, common.LogText("client disconnected during volcengine TTS 3.0 stream: %v", writeErr))
					return tts3Usage(info), nil
				}
				c.Writer.Flush()
				if len(trimmed) > 0 {
					if apiErr := tts3StreamEventError(trimmed, false); apiErr != nil {
						return nil, apiErr
					}
					if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(trimmed, "event").String()), "final") {
						sawFinal = true
					}
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if !audioDelivered {
					return nil, types.NewErrorWithStatusCode(
						errors.New("volcengine TTS 3.0 stream ended without audio"),
						types.ErrorCodeBadResponse,
						http.StatusBadGateway,
					)
				}
				if !sawFinal {
					if c.Request != nil && c.Request.Context().Err() != nil {
						logger.LogWarn(c, common.LogText("client canceled volcengine TTS 3.0 stream before final event"))
						return tts3Usage(info), nil
					}
					return nil, types.NewErrorWithStatusCode(
						errors.New("volcengine TTS 3.0 stream ended before final event"),
						types.ErrorCodeBadResponse,
						http.StatusBadGateway,
						types.ErrOptionWithSkipRetry(),
					)
				}
				break
			}
			clientCanceled := c.Request != nil && c.Request.Context().Err() != nil
			if audioDelivered {
				if clientCanceled {
					logger.LogWarn(c, common.LogText("client canceled volcengine TTS 3.0 stream after audio delivery: %v", readErr))
					return tts3Usage(info), nil
				}
				return nil, types.NewErrorWithStatusCode(
					readErr,
					types.ErrorCodeReadResponseBodyFailed,
					http.StatusBadGateway,
					types.ErrOptionWithSkipRetry(),
				)
			}
			if clientCanceled {
				return nil, types.NewErrorWithStatusCode(
					readErr,
					types.ErrorCodeReadResponseBodyFailed,
					http.StatusRequestTimeout,
					types.ErrOptionWithSkipRetry(),
				)
			}
			return nil, types.NewErrorWithStatusCode(
				readErr,
				types.ErrorCodeReadResponseBodyFailed,
				http.StatusBadGateway,
			)
		}
	}

	return tts3Usage(info), nil
}
