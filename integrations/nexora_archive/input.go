package archive

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/QuantumNous/new-api/common"
)

// Input holds the portable parts of a video request. Only an allowlist of
// generation settings is retained, never the entire provider request.
type Input struct {
	Prompt     string
	Parameters map[string]any
	References []Reference
}

// Reference contains exactly one transient source. A signed URL or private
// provider identifier must not be serialized into the export manifest.
type Reference struct {
	Kind    string
	Role    string
	MIME    string
	URL     string `json:"-"`
	Data    []byte `json:"-"`
	AssetID string `json:"-"`
}

const (
	maxInputReferences = 128
	maxPromptBytes     = 256 << 10
)

var (
	errInvalidInput = errors.New("invalid archive input")
	errInputLimit   = errors.New("archive input limit exceeded")
	errInvalidMedia = errors.New("invalid archive reference")
	promptSecrets   = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://|data:[a-z]+/|bearer\s+|sk-|(?:api[_-]?key|(?:access[_-]?)?token|authorization|password|secret)["']?\s*[:=]\s*["']?(?:(?:basic|bearer)\s+)?)[^\s"<>]+`)
	assetPattern    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,255}$`)
	dimensionValue  = regexp.MustCompile(`(?i)^(?:[0-9]{1,5}(?:p|k|[:x*][0-9]{1,5})?|adaptive|auto|sd|hd|fhd|uhd)$`)
)

type inputParser struct {
	Input
	prompt strings.Builder
}

// ParseInput parses the bounded decrypted body in place. It never resolves
// URLs or creates temporary files. Preserve reference order, including repeats:
// the prompt can refer to the same file by several different positions.
func ParseInput(contentType string, raw []byte, maxBytes int64) (Input, error) {
	if len(raw) == 0 || int64(len(raw)) > maxBytes || len(raw) > MaxCaptureBody {
		return Input{}, errInputLimit
	}
	if contentType == "" {
		contentType = "application/json"
	}
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return Input{}, errInvalidInput
	}
	p := inputParser{Input: Input{Parameters: make(map[string]any)}}
	switch {
	case mediaType == "multipart/form-data" && params["boundary"] != "":
		err = p.form(multipart.NewReader(bytes.NewReader(raw), params["boundary"]))
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		if !ojson.ValidBytes(raw) {
			return Input{}, errInvalidInput
		}
		root := ojson.GetBytesNoCopy(raw, "@this")
		if !root.IsObject() {
			return Input{}, errInvalidInput
		}
		err = p.visit(root, Reference{}, 0)
	default:
		return Input{}, errInvalidInput
	}
	if errors.Is(err, errInputLimit) {
		return Input{}, errInputLimit
	}
	if errors.Is(err, errInvalidMedia) {
		return Input{}, errInvalidMedia
	}
	if err != nil {
		// Never propagate a provider URL, multipart header or JSON fragment.
		return Input{}, errInvalidInput
	}
	p.Prompt = p.prompt.String()
	return p.Input, nil
}

func (p *inputParser) form(reader *multipart.Reader) error {
	for count := 0; ; count++ {
		part, err := reader.NextPart()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return errInvalidInput
		}
		if count >= 256 {
			return errInputLimit
		}
		name := fieldName(part.FormName())
		body, err := io.ReadAll(part)
		if err != nil {
			return errInvalidInput
		}
		if filename := part.FileName(); filename != "" {
			ref, ok := mediaField(name)
			if !ok {
				continue
			}
			ref.Data = body
			ref.MIME = mediaMIME(part.Header.Get("Content-Type"))
			if ref.MIME == "" {
				ref.MIME = mediaMIME(mime.TypeByExtension(path.Ext(filename)))
			}
			if err := p.addReference(ref); err != nil {
				return err
			}
			continue
		}
		value := ojson.Result{Type: ojson.String, Str: string(body)}
		if err := p.field(name, value, Reference{}, 0); err != nil {
			return err
		}
	}
}

// Match snake_case, camelCase and multipart arrays such as images[0].
func fieldName(s string) string {
	if base, index, ok := strings.Cut(s, "["); ok && strings.HasSuffix(index, "]") && strings.Trim(index, "[]0123456789") == "" {
		s = base
	}
	return strings.ToLower(strings.ReplaceAll(s, "_", ""))
}

func mediaField(name string) (Reference, bool) {
	switch name {
	case "firstframe", "firstframeurl", "firstframeimage", "firstframeimageurl", "startframe", "startimage", "firstframeimg", "firstframeimgurl":
		return Reference{Kind: "image", Role: "first_frame"}, true
	case "lastframe", "lastframeurl", "lastframeimage", "lastframeimageurl", "endframe", "endimage", "lastframeimg", "lastframeimgurl", "imagetail":
		return Reference{Kind: "image", Role: "last_frame"}, true
	case "image", "images", "img", "imgurl", "imageurl", "imageurls", "imagelist", "imagebase64", "promptimage",
		"inputimage", "inputimages", "inputimageurl", "inputimageurls", "referenceimage", "referenceimages", "referenceimageurl", "referenceimageurls":
		return Reference{Kind: "image"}, true
	case "video", "videos", "videourl", "videourls", "videolist", "sourcevideo", "sourcevideourl",
		"inputvideo", "inputvideos", "inputvideourl", "inputvideourls", "referencevideo", "referencevideos", "referencevideourl", "referencevideourls":
		return Reference{Kind: "video"}, true
	case "audio", "audios", "audiourl", "audiourls", "audiolist",
		"inputaudio", "inputaudios", "inputaudiourl", "inputaudiourls", "referenceaudio", "referenceaudios", "referenceaudiourl", "referenceaudiourls":
		return Reference{Kind: "audio"}, true
	case "reference", "references", "inputreference", "inputreferences", "media", "medias", "files", "file", "assets", "inlinedata", "filedata":
		return Reference{Role: "reference"}, true
	}
	return Reference{}, false
}

// visit traverses only known containers. Object iteration uses source order,
// including when a request mixes individual media fields and content arrays.
func (p *inputParser) visit(v ojson.Result, hint Reference, depth int) error {
	if depth > 12 {
		return errInputLimit
	}
	if v.IsObject() {
		// Some mixed media arrays include text alongside files. A URL in
		// a text part is not a media source.
		if hint.Kind == "" && hint.Role == "reference" && v.Get("type").Str == "text" {
			return p.field("text", v.Get("text"), Reference{}, depth)
		}
		for _, key := range []string{"type", "role"} {
			if h, ok := mediaField(fieldName(v.Get(key).Str)); ok {
				if h.Kind != "" {
					hint.Kind = h.Kind
				}
				if h.Role != "" {
					hint.Role = h.Role
				}
			}
		}
		for _, key := range []string{"mime_type", "mimeType", "media_type"} {
			if mt := mediaMIME(v.Get(key).Str); mt != "" {
				hint.MIME = mt
				break
			}
		}
	}
	before := len(p.References)
	var err error
	v.ForEach(func(k, value ojson.Result) bool {
		if v.IsArray() {
			err = p.value(value, hint, depth)
		} else {
			err = p.field(fieldName(k.Str), value, hint, depth)
		}
		return err == nil
	})
	// A declared media object with an unrecognised source must not silently
	// disappear from an otherwise complete archive or shift later references.
	if err == nil && depth > 0 && v.IsObject() && (hint.Kind != "" || hint.Role != "") && len(p.References) == before {
		return errInvalidMedia
	}
	return err
}

func (p *inputParser) field(name string, value ojson.Result, hint Reference, depth int) error {
	switch name {
	case "prompt", "text", "prompttext":
		if value.Type != ojson.String || value.Str == "" {
			return nil
		}
		if len(value.Str)+p.prompt.Len() > maxPromptBytes {
			return errInputLimit
		}
		if p.prompt.Len() > 0 {
			p.prompt.WriteByte('\n')
		}
		p.prompt.WriteString(promptSecrets.ReplaceAllString(value.Str, "[redacted]"))
		return nil
	case "content", "contents", "input", "metadata", "parameters", "extrabody", "instances", "parts", "multiprompt":
		if value.Type == ojson.String && !strings.HasPrefix(strings.TrimSpace(value.Str), "{") && !strings.HasPrefix(strings.TrimSpace(value.Str), "[") {
			return nil
		}
		if name != "multiprompt" {
			return p.value(value, Reference{}, depth)
		}
		// Per-shot durations and other local options must not overwrite
		// the requested duration and settings for the entire video.
		settings := p.Parameters
		p.Parameters = make(map[string]any)
		err := p.value(value, Reference{}, depth)
		p.Parameters = settings
		return err
	case "assetid", "fileid":
		if value.Str == "" {
			return nil
		}
		hint.AssetID = value.Str
		return p.addReference(hint)
	case "data", "base64", "bytesbase64encoded":
		if hint.MIME != "" {
			return p.value(value, hint, depth)
		}
		fallthrough
	case "url", "uri", "source", "fileuri":
		if hint.Kind == "" && hint.Role == "" {
			return nil
		}
		return p.value(value, hint, depth)
	}
	if ref, ok := mediaField(name); ok {
		if ref.Kind == "" {
			ref.Kind = hint.Kind
		}
		if ref.Role == "" {
			ref.Role = hint.Role
		}
		ref.MIME = hint.MIME
		return p.value(value, ref, depth)
	}
	p.parameter(name, value)
	return nil
}

func (p *inputParser) parameter(name string, value ojson.Result) {
	if value.IsObject() || value.IsArray() {
		return
	}
	text := value.String()
	if len(text) > 32 {
		return
	}
	switch name {
	case "size", "resolution", "ratio", "aspectratio", "targetresolution":
		if dimensionValue.MatchString(text) {
			if name == "aspectratio" {
				name = "aspect_ratio"
			} else if name == "targetresolution" {
				name = "target_resolution"
			}
			p.Parameters[name] = strings.Clone(text)
		}
	case "mode":
		switch text {
		case "m2v", "t2v", "i2v", "v2v", "r2v", "upscale", "first_last_frame", "reference":
			p.Parameters[name] = strings.Clone(text)
		}
	case "duration", "durationseconds", "seconds", "fps", "n", "seed", "watermark", "generateaudio", "camerafixed", "promptextend":
		var scalar any
		if common.UnmarshalJsonStr(text, &scalar) != nil {
			return
		}
		switch scalar.(type) {
		case bool, float64:
			switch name {
			case "durationseconds":
				name = "duration"
			case "generateaudio":
				name = "generate_audio"
			case "camerafixed":
				name = "camera_fixed"
			case "promptextend":
				name = "prompt_extend"
			}
			p.Parameters[name] = scalar
		}
	}
}

func (p *inputParser) value(v ojson.Result, hint Reference, depth int) error {
	if v.IsObject() || v.IsArray() {
		return p.visit(v, hint, depth+1)
	}
	if v.Type != ojson.String || v.Str == "" {
		return nil
	}
	s := strings.TrimSpace(v.Str)
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		if !ojson.Valid(s) {
			return errInvalidInput
		}
		return p.visit(ojson.Parse(s), hint, depth+1)
	}
	// Plain strings in structural arrays such as parts or contents have
	// no declared media role. In particular, do not follow arbitrary links.
	if hint.Kind == "" && hint.Role == "" && hint.MIME == "" {
		return nil
	}
	switch {
	case strings.HasPrefix(s, "https://"), strings.HasPrefix(s, "http://"):
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" || u.User != nil || len(s) > 64<<10 {
			return errInvalidMedia
		}
		hint.URL = strings.Clone(s)
		if hint.MIME == "" {
			hint.MIME = mediaMIME(mime.TypeByExtension(path.Ext(u.Path)))
		}
	case strings.HasPrefix(s, "asset://"), strings.HasPrefix(s, "asset-"), strings.HasPrefix(s, "file-"):
		hint.AssetID = strings.TrimPrefix(s, "asset://")
	default:
		if strings.HasPrefix(s, "data:") {
			header, payload, found := strings.Cut(s[5:], ",")
			if !found || !strings.HasSuffix(header, ";base64") {
				return errInvalidMedia
			}
			hint.MIME = mediaMIME(strings.TrimSuffix(header, ";base64"))
			if hint.MIME == "" {
				return errInvalidMedia
			}
			s = payload
		}
		enc := base64.StdEncoding
		if strings.ContainsAny(s, "-_") {
			enc = base64.URLEncoding
		}
		if !strings.Contains(s, "=") {
			enc = enc.WithPadding(base64.NoPadding)
		}
		var err error
		hint.Data, err = enc.DecodeString(s)
		if err != nil || len(hint.Data) == 0 {
			return errInvalidMedia
		}
	}
	return p.addReference(hint)
}

func mediaMIME(raw string) string {
	if raw == "" || len(raw) > 128 {
		return ""
	}
	mt, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return ""
	}
	switch mt {
	case "audio/x-m4a", "audio/m4a":
		return "audio/mp4"
	case "image/jpg":
		return "image/jpeg"
	case "image/jpeg", "image/png", "image/webp", "image/gif", "image/avif", "image/heic",
		"video/mp4", "video/webm", "video/quicktime", "video/mpeg", "video/x-msvideo",
		"audio/mpeg", "audio/mp3", "audio/wav", "audio/x-wav", "audio/mp4", "audio/aac", "audio/ogg", "audio/flac":
		return strings.Clone(mt)
	}
	return ""
}

func (p *inputParser) addReference(ref Reference) error {
	if len(p.References) >= maxInputReferences {
		return errInputLimit
	}
	if ref.AssetID != "" {
		if !assetPattern.MatchString(ref.AssetID) || strings.HasPrefix(ref.AssetID, "sk-") {
			return errInvalidMedia
		}
		ref.AssetID = strings.Clone(ref.AssetID)
	}
	if len(ref.Data) > 0 && ref.MIME == "" {
		ref.MIME = mediaMIME(http.DetectContentType(ref.Data))
	}
	if ref.AssetID == "" && ref.URL == "" && len(ref.Data) == 0 {
		return errInvalidMedia
	}
	if ref.Kind == "" {
		ref.Kind, _, _ = strings.Cut(ref.MIME, "/")
		if ref.Kind == "" {
			// The untyped OpenAI input_reference is an image by default.
			ref.Kind = "image"
		}
	}
	if ref.Role == "" || ref.Role == "reference" {
		ref.Role = "reference_" + ref.Kind
	}
	p.References = append(p.References, ref)
	return nil
}
