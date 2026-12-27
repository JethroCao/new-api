package archive

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseVideoInput(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		prompt string
		params map[string]any
		refs   []Reference
	}{
		{
			name:   "text only",
			body:   `{"model":"seedance_2.6","prompt":"风吹过麦田","ratio":"16:9","resolution":"720p","n":1,"seconds":"5","generate_audio":false}`,
			prompt: "风吹过麦田",
			params: map[string]any{"ratio": "16:9", "resolution": "720p", "n": float64(1), "seconds": float64(5), "generate_audio": false},
		},
		{
			name:   "dreamina mixed sources",
			body:   `{"prompt":"Image 1, Image 2","mode":"m2v","references":[{"type":"video","url":"https://cdn.invalid/v?sig=private"},{"type":"image","url":"data:image/png;base64,cG5n"},{"type":"audio","url":"https://cdn.invalid/sound"},{"type":"image","url":"data:image/png;base64,cG5n"}]}`,
			prompt: "Image 1, Image 2",
			params: map[string]any{"mode": "m2v"},
			refs: []Reference{
				{Kind: "video", Role: "reference_video", URL: "https://cdn.invalid/v?sig=private"},
				{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("png")},
				{Kind: "audio", Role: "reference_audio", URL: "https://cdn.invalid/sound"},
				{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("png")},
			},
		},
		{
			name:   "ark content and private image",
			body:   `{"content":[{"type":"text","text":"出发"},{"type":"image_url","image_url":{"url":"asset://asset-123"},"role":"first_frame"},{"type":"text","text":"到达"},{"type":"image_url","image_url":{"url":"https://cdn.invalid/end.png"},"role":"last_frame"},{"type":"audio_url","audio_url":{"url":"data:audio/wav;base64,d2F2"}}],"duration":6}`,
			prompt: "出发\n到达",
			params: map[string]any{"duration": float64(6)},
			refs: []Reference{
				{Kind: "image", Role: "first_frame", AssetID: "asset-123"},
				{Kind: "image", Role: "last_frame", URL: "https://cdn.invalid/end.png", MIME: "image/png"},
				{Kind: "audio", Role: "reference_audio", MIME: "audio/wav", Data: []byte("wav")},
			},
		},
		{
			name:   "wan media",
			body:   `{"input":{"prompt":"人物行走","media":[{"type":"reference_image","url":"https://cdn.invalid/person.jpg"},{"type":"reference_video","url":"https://cdn.invalid/motion.mp4"}]},"parameters":{"size":"1280*720","prompt_extend":true}}`,
			prompt: "人物行走",
			params: map[string]any{"size": "1280*720", "prompt_extend": true},
			refs: []Reference{
				{Kind: "image", Role: "reference_image", URL: "https://cdn.invalid/person.jpg", MIME: "image/jpeg"},
				{Kind: "video", Role: "reference_video", URL: "https://cdn.invalid/motion.mp4", MIME: "video/mp4"},
			},
		},
		{
			name:   "native image to video",
			body:   `{"model":"happywan","input":{"prompt":"湖面","media":[{"type":"first_frame","url":"https://cdn.invalid/first"},{"type":"reference_audio","url":"https://cdn.invalid/voice"},{"type":"last_frame","url":"https://cdn.invalid/last"}]},"parameters":{"duration":5,"resolution":"720p","ratio":"16:9","watermark":false}}`,
			prompt: "湖面",
			params: map[string]any{"duration": float64(5), "resolution": "720p", "ratio": "16:9", "watermark": false},
			refs: []Reference{
				{Kind: "image", Role: "first_frame", URL: "https://cdn.invalid/first"},
				{Kind: "audio", Role: "reference_audio", URL: "https://cdn.invalid/voice"},
				{Kind: "image", Role: "last_frame", URL: "https://cdn.invalid/last"},
			},
		},
		{
			name:   "mixed text and typed media",
			body:   `{"input":{"media":[{"type":"text","text":"lake","url":"https://ignore.invalid/text"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YQ=="}}]},"metadata":{"media_type":"video/mp4","url":"https://ignore.invalid/callback"}}`,
			prompt: "lake",
			params: map[string]any{},
			refs:   []Reference{{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("a")}},
		},
		{
			name:   "nested video instances and typed inline media",
			body:   `{"instances":[{"prompt":"sun","image":{"bytesBase64Encoded":"YQ==","mimeType":"image/png"},"lastFrame":{"bytesBase64Encoded":"Yg==","mimeType":"image/jpeg"},"referenceImages":[{"image":{"bytesBase64Encoded":"YQ==","mimeType":"image/png"},"referenceType":"asset"}]}],"parameters":{"aspectRatio":"9:16","durationSeconds":8,"storageUri":"https://ignore.invalid/output"}}`,
			prompt: "sun",
			params: map[string]any{"aspect_ratio": "9:16", "duration": float64(8)},
			refs: []Reference{
				{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("a")},
				{Kind: "image", Role: "last_frame", MIME: "image/jpeg", Data: []byte("b")},
				{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("a")},
			},
		},
		{
			name:   "media lists and per shot prompts",
			body:   `{"duration":7,"multi_prompt":[{"prompt":"first","duration":3},{"prompt":"last","duration":4}],"image_list":[{"image_url":"https://cdn.invalid/start"}],"image_tail":"https://cdn.invalid/end","video_list":[{"video_url":"https://cdn.invalid/video"}],"audio_list":[{"audio_url":"https://cdn.invalid/sound"}],"callback_url":"https://ignore.invalid/"}`,
			prompt: "first\nlast",
			params: map[string]any{"duration": float64(7)},
			refs: []Reference{
				{Kind: "image", Role: "reference_image", URL: "https://cdn.invalid/start"},
				{Kind: "image", Role: "last_frame", URL: "https://cdn.invalid/end"},
				{Kind: "video", Role: "reference_video", URL: "https://cdn.invalid/video"},
				{Kind: "audio", Role: "reference_audio", URL: "https://cdn.invalid/sound"},
			},
		},
		{
			name:   "contents and parts",
			body:   `{"contents":[{"parts":[{"text":"wave"},"https://ignore.invalid/link",{"inlineData":{"mimeType":"image/webp","data":"YQ=="}},{"fileData":{"mimeType":"video/mp4","fileUri":"https://cdn.invalid/clip"}},{"mimeType":"audio/wav","data":"Yg=="}]}],"fileUri":"https://ignore.invalid/file","bytesBase64Encoded":"YQ=="}`,
			prompt: "wave",
			params: map[string]any{},
			refs: []Reference{
				{Kind: "image", Role: "reference_image", MIME: "image/webp", Data: []byte("a")},
				{Kind: "video", Role: "reference_video", MIME: "video/mp4", URL: "https://cdn.invalid/clip"},
				{Kind: "audio", Role: "reference_audio", MIME: "audio/wav", Data: []byte("b")},
			},
		},
		{
			name:   "dreamina m4a",
			params: map[string]any{},
			body:   `{"references":[{"type":"audio","url":"data:audio/x-m4a;base64,YWJj"},{"type":"audio","url":"data:audio/m4a;base64,ZGVm"}]}`,
			refs:   []Reference{{Kind: "audio", Role: "reference_audio", MIME: "audio/mp4", Data: []byte("abc")}, {Kind: "audio", Role: "reference_audio", MIME: "audio/mp4", Data: []byte("def")}},
		},
		{
			name:   "upscale",
			body:   `{"video_url":"https://cdn.invalid/movie.mp4","metadata":{"target_resolution":"1080p"}}`,
			params: map[string]any{"target_resolution": "1080p"},
			refs:   []Reference{{Kind: "video", Role: "reference_video", URL: "https://cdn.invalid/movie.mp4", MIME: "video/mp4"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseInput("application/json; charset=utf-8", []byte(tc.body), int64(len(tc.body)))
			require.NoError(t, err)
			assert.Equal(t, tc.prompt, got.Prompt)
			assert.Equal(t, tc.params, got.Parameters)
			assert.Equal(t, tc.refs, got.References)
		})
	}
}

func TestArchiveInputPrivacy(t *testing.T) {
	body := `{"prompt":"sunset https://secret.invalid/demo?signature=secret Bearer abcdef sk-private","authorization":"abc","headers":{"token":"secret"},"token":"key","metadata":{"callback_url":"https://secret.invalid","password":"private","seed":"secret","mode":"https://secret.invalid"},"input_reference":[{"image_url":{"url":"https://secret.invalid/a.jpg?signature=secret"}},{"file_id":"file-privateref"}],"reference_video":"data:video/mp4;base64,eHl6"}`
	got, err := ParseInput("application/json", []byte(body), 64<<10)
	require.NoError(t, err)
	require.Len(t, got.References, 3)
	assert.Contains(t, got.Prompt, "sunset")
	assert.Empty(t, got.Parameters)
	assert.Equal(t, "https://secret.invalid/a.jpg?signature=secret", got.References[0].URL)
	assert.Equal(t, "file-privateref", got.References[1].AssetID)
	assert.Equal(t, []byte("xyz"), got.References[2].Data)
	b, err := common.Marshal(got)
	require.NoError(t, err)
	for _, forbidden := range []string{"private", "https://", "abcdef", "secret", "eHl6", "file-", "authorization"} {
		assert.NotContains(t, string(b), forbidden)
	}
}

func TestArchiveMultipart(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	require.NoError(t, w.WriteField("prompt", "看图一和图二"))
	part, err := w.CreateFormFile("input_reference", "sensitive-name.png")
	require.NoError(t, err)
	_, err = part.Write([]byte("A"))
	require.NoError(t, err)
	require.NoError(t, w.WriteField("metadata", `{"ratio":"9:16","images":["data:image/png;base64,Qg=="]}`))
	part, err = w.CreateFormFile("input_reference", "third.mp4")
	require.NoError(t, err)
	_, err = part.Write([]byte("C"))
	require.NoError(t, err)
	require.NoError(t, w.WriteField("api_key", "secret"))
	require.NoError(t, w.WriteField("image_base64[0]", "data:image/png;base64,RA=="))
	require.NoError(t, w.Close())
	got, err := ParseInput(w.FormDataContentType(), buf.Bytes(), int64(buf.Len()))
	require.NoError(t, err)
	assert.Equal(t, "看图一和图二", got.Prompt)
	assert.Equal(t, map[string]any{"ratio": "9:16"}, got.Parameters)
	assert.Equal(t, []Reference{
		{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("A")},
		{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("B")},
		{Kind: "video", Role: "reference_video", MIME: "video/mp4", Data: []byte("C")},
		{Kind: "image", Role: "reference_image", MIME: "image/png", Data: []byte("D")},
	}, got.References)
	_, err = ParseInput(w.FormDataContentType(), buf.Bytes(), int64(buf.Len()-1))
	assert.ErrorIs(t, err, errInputLimit)
}

func TestArchiveInputBoundaries(t *testing.T) {
	for _, body := range []string{
		`{"prompt":"secret"}{}`, `["invalid"]`, `{"image_url":"https://user:secret@example.com/file"}`,
		`{"image_url":"data:image/png;base64,?secret"}`, `{"image_url":"file:///secret"}`,
		`{"input":{"media":[{"type":"first_frame","url":"https://cdn.invalid/first"},{"type":"reference_video","unknown_source":"secret"}]}}`,
		`{"instances":[{"image":{"gcsUri":"gs://secret/bucket"}}]}`,
		`{"references":[` + strings.Repeat(`"https://example.com/secret",`, 128) + `"https://example.com/last"]}`,
	} {
		got, err := ParseInput("application/json", []byte(body), 64<<10)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "secret")
		assert.Equal(t, Input{}, got)
	}
	body := `{"prompt":"ok"}` + strings.Repeat(" ", 1024)
	_, err := ParseInput("application/json", []byte(body), 20)
	assert.ErrorIs(t, err, errInputLimit)
}

func TestArchiveExport(t *testing.T) {
	s := newTestStore(t)
	ctx := t.Context()
	input, err := ParseInput("application/json", []byte(`{
		"prompt":"跟随图一和音频一", "metadata":{"duration":4,"aspect_ratio":"9:16"},
		"input_reference":[{"url":"https://cdn.invalid/source.png?signature=private"}],
		"reference_audio":{"base64":"d2F2","mime_type":"audio/wav"}
	}`), 4096)
	require.NoError(t, err)
	require.Len(t, input.References, 2)
	assert.Equal(t, "image", input.References[0].Kind)
	assert.Equal(t, []byte("wav"), input.References[1].Data)
	m := Manifest{Day: "2026/12/16", ID: 205506, TaskID: "task_a", ChannelID: 1, Model: "seedance_2.5_flash", UserID: 123, Finished: 1797418066, Prompt: input.Prompt, Parameters: input.Parameters}
	root, err := s.Root(m.Day, m.TaskID)
	require.NoError(t, err)
	save := func(key, mt, data string) Object {
		obj, err := s.Save(ctx, root+key, mt, strings.NewReader(data), 128)
		require.NoError(t, err)
		obj.MIME = mt // The in-memory bucket reports every object as video/mp4.
		return obj
	}
	m.Materials = []Material{
		{Kind: "image", Object: save("inputs/001.png", "image/png", "png")},
		{Kind: "audio", Object: save("inputs/002.wav", "audio/wav", "wav")},
	}
	m.Videos = []Object{save("outputs/001.mp4", "video/mp4", "first"), save("outputs/002.mp4", "video/mp4", "second")}
	require.NoError(t, s.Finalize(ctx, m, false))
	dest := filepath.Join(t.TempDir(), "batch.zip")
	require.NoError(t, s.Export(ctx, 123, []string{"task_a"}, dest, ExportOptions{Day: m.Day}))
	st, err := os.Stat(dest)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), st.Mode().Perm())
	z, err := zip.OpenReader(dest)
	require.NoError(t, err)
	defer z.Close()
	files := map[string]string{}
	for _, file := range z.File {
		require.True(t, strings.HasPrefix(file.Name, "205506_seedance_2.5_flash/"))
		r, err := file.Open()
		require.NoError(t, err)
		b, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		files[filepath.Base(file.Name)] = string(b)
	}
	assert.Len(t, files, 6)
	assert.Equal(t, m.Prompt, files["提示词.txt"])
	assert.Equal(t, "png", files["图片1.png"])
	assert.Equal(t, "wav", files["音频1.wav"])
	assert.Equal(t, "first", files["成片.mp4"])
	assert.Equal(t, "second", files["成片2.mp4"])
	assert.JSONEq(t, fmt.Sprintf(`{
		"id":205506,"model":"seedance_2.5_flash","seconds":4,"ratio":"9:16","collected_at":"2026-12-16T10:47:46.000Z","prompt":"跟随图一和音频一",
		"materials":[
			{"label":"图片1","kind":"image","index":1,"file":"图片1.png","size":3,"sha256":"%[1]s","thumb":false},
			{"label":"音频1","kind":"audio","index":1,"file":"音频1.wav","size":3,"sha256":"%[2]s","thumb":false}
		],
		"video":{"file":"成片.mp4","size":5,"sha256":"%[3]s"},
		"videos":[{"file":"成片.mp4","size":5,"sha256":"%[3]s"},{"file":"成片2.mp4","size":6,"sha256":"%[4]s"}]
	}`, m.Materials[0].Object.SHA256, m.Materials[1].Object.SHA256, m.Videos[0].SHA256, m.Videos[1].SHA256), files["信息.json"])
	require.Error(t, s.Export(ctx, 123, []string{"task_a"}, dest, ExportOptions{Day: m.Day}))
	st2, err := os.Stat(dest)
	require.NoError(t, err)
	assert.True(t, os.SameFile(st, st2))
}

func TestIncompleteArchiveNotPublished(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		missing       bool
	}{
		{"short", "vide", false}, {"long", "video+", false}, {"corrupt", "abcde", false}, {"missing reference", "video", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "partial.zip")
			root, err := s.Root("2026/12/18", "task_b")
			require.NoError(t, err)
			obj := Object{Key: root + "outputs/001.mp4", MIME: "video/mp4", Size: 5, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("video")))}
			m := Manifest{Day: "2026/12/18", ID: 1, TaskID: "task_b", UserID: 123, Model: "seedance", ChannelID: 3, Videos: []Object{obj}}
			if tc.missing {
				m.Materials = []Material{{Kind: "audio", Missing: "private reason"}}
			}
			s.Bucket.(memoryBucket)[obj.Key] = []byte(tc.content)
			// Simulate an already published legacy manifest with missing data.
			require.NoError(t, s.writeManifest(ctx, m, true))
			err = s.Export(ctx, 123, []string{"task_b"}, path, ExportOptions{Day: m.Day})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "private")
			assert.Error(t, s.Export(ctx, 999, []string{"task_b"}, path, ExportOptions{Day: m.Day}))
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, files)
		})
	}
}
