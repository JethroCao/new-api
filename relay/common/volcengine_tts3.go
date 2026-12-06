package common

import (
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"

	relayconstant "github.com/QuantumNous/new-api/relay/constant"

	"github.com/MoeForge/moego/ojson"
)

const (
	// MaxVolcengineTTS3TextRunes is the vendor's 10,000-character spoken text limit.
	MaxVolcengineTTS3TextRunes = 10000
	// MaxVolcengineTTS3SSMLRunes bounds raw SSML markup size before XML parsing.
	MaxVolcengineTTS3SSMLRunes = 30000

	// VolcengineTTS3VoiceSlotPrice is the vendor's post-paid voice-slot fee.
	// It is expressed in the billing unit used by this deployment (CNY at a
	// 1:1 ratio to the USD price unit) and is charged once, on the first
	// synthesis with a post-paid voice.
	VolcengineTTS3VoiceSlotPrice = 138.0

	// ContextKeyVolcengineCreatedVoice carries the speaker_id of a voice that
	// a successful clone/design call created, so the relay can record it.
	ContextKeyVolcengineCreatedVoice = "volcengine_created_voice"
)

// VolcengineTTS3BillingCharacters counts billable characters under Volcengine
// TTS 3.0 rules: Han characters (including Japanese kanji) count twice, every
// other rune counts once.
func VolcengineTTS3BillingCharacters(text string) int {
	total := 0
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			total += 2
			continue
		}
		total++
	}
	return total
}

// VolcengineVoiceCloneDemoCharacters returns the billable character count of a
// voice-clone request's extra_params.demo_text. Voice cloning (声音复刻 2.0) bills
// every rune once, unlike TTS 3.0 synthesis which bills Han characters twice.
// Duplicate extra_params/demo_text members are rejected so a second key cannot
// under-declare the demo text that upstream will actually synthesize.
func VolcengineVoiceCloneDemoCharacters(body []byte) (int, error) {
	if len(body) == 0 {
		return 0, nil
	}
	if !ojson.ValidBytes(body) || !ojson.GetBytesNoCopy(body, "@this").IsObject() {
		return 0, errors.New("request body must be a valid JSON object")
	}
	var (
		extraCount int
		demoCount  int
		demoText   string
		memberErr  error
	)
	ojson.GetBytesNoCopy(body, "@this").ForEach(func(key, val ojson.Result) bool {
		if key.Str != "extra_params" {
			return true
		}
		extraCount++
		if extraCount > 1 {
			memberErr = errors.New("duplicate \"extra_params\" field is not allowed")
			return false
		}
		if !val.IsObject() {
			return true
		}
		val.ForEach(func(k, v ojson.Result) bool {
			if k.Str != "demo_text" {
				return true
			}
			demoCount++
			if demoCount > 1 {
				memberErr = errors.New("duplicate \"demo_text\" field is not allowed")
				return false
			}
			if v.Type == ojson.String {
				demoText = v.Str
			}
			return true
		})
		return memberErr == nil
	})
	if memberErr != nil {
		return 0, memberErr
	}
	return utf8.RuneCountInString(demoText), nil
}

// ExtractVolcengineSSMLText parses a single-root SSML document and returns the
// spoken text: <sub alias="..."> speaks its alias attribute in place of its
// inner text, XML entities are decoded, and directives/malformed markup fail.
func ExtractVolcengineSSMLText(ssml string) (string, error) {
	trimmed := strings.TrimSpace(ssml)
	if trimmed == "" {
		return "", errors.New("ssml is empty")
	}
	decoder := xml.NewDecoder(strings.NewReader(trimmed))
	// SSML may legally start with an XML declaration and use the usual named
	// entities, which the vendor accepts; neither affects the spoken text.
	// Keep strict parsing so malformed markup is still rejected.
	decoder.Entity = xml.HTMLEntity
	var spoken strings.Builder
	depth := 0
	seenRoot := false
	skipCharDataDepth := 0
	for {
		tok, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("invalid ssml: %w", err)
		}
		switch t := tok.(type) {
		case xml.Directive:
			return "", errors.New("invalid ssml: XML directives are not allowed")
		case xml.ProcInst:
			// The XML declaration is valid SSML and carries no spoken text.
			continue
		case xml.StartElement:
			if depth == 0 && seenRoot {
				return "", errors.New("invalid ssml: multiple root elements")
			}
			seenRoot = true
			depth++
			if skipCharDataDepth == 0 && strings.EqualFold(t.Name.Local, "sub") {
				for _, attr := range t.Attr {
					if strings.EqualFold(attr.Name.Local, "alias") && attr.Value != "" {
						spoken.WriteString(attr.Value)
						skipCharDataDepth = depth
						break
					}
				}
			}
		case xml.EndElement:
			if skipCharDataDepth == depth {
				skipCharDataDepth = 0
			}
			depth--
		case xml.CharData:
			if depth == 0 {
				if strings.TrimSpace(string(t)) != "" {
					return "", errors.New("invalid ssml: text outside root element")
				}
				continue
			}
			if skipCharDataDepth == 0 {
				spoken.Write(t)
			}
		}
	}
	if !seenRoot || depth != 0 {
		return "", errors.New("invalid ssml: incomplete XML document")
	}
	return spoken.String(), nil
}

// ValidateVolcengineTTS3ModelForMode isolates per-character synthesis models
// from per-request voice management models sharing the same Volcengine channel.
func ValidateVolcengineTTS3ModelForMode(modelName string, relayMode int) error {
	lower := strings.ToLower(strings.TrimSpace(modelName))
	isClone := strings.HasSuffix(lower, "voice-clone") || strings.HasSuffix(lower, "voice_clone")
	isQuery := strings.HasSuffix(lower, "voice-query") || strings.HasSuffix(lower, "voice_query")
	isDesign := strings.HasSuffix(lower, "voice-design") || strings.HasSuffix(lower, "voice_design")

	switch relayMode {
	case relayconstant.RelayModeAudioSpeechNative:
		if isClone || isQuery || isDesign {
			return fmt.Errorf("voice management model %q cannot be used on the speech synthesis endpoint", modelName)
		}
	case relayconstant.RelayModeVolcTT3VoiceClone:
		if !isClone {
			return fmt.Errorf("voice-clone endpoint requires a *-voice-clone model, got %q", modelName)
		}
	case relayconstant.RelayModeVolcTT3VoiceQuery:
		if !isQuery {
			return fmt.Errorf("voice-query endpoint requires a *-voice-query model, got %q", modelName)
		}
	case relayconstant.RelayModeVolcTT3VoiceDesign:
		if !isDesign {
			return fmt.Errorf("voice-design endpoint requires a *-voice-design model, got %q", modelName)
		}
	}
	return nil
}
