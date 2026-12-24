package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

type Material struct {
	Kind    string `json:"kind"`
	Role    string `json:"role,omitempty"`
	Object  Object `json:"object"`
	Missing string `json:"missing,omitempty"`
}

// Manifest is the allowlist for durable metadata. No header, upstream
// credential, signed URL, request body, or raw provider response belongs here.
type Manifest struct {
	ID         int64          `json:"id"`
	UserID     int            `json:"user_id"`
	TaskID     string         `json:"task_id"`
	ChannelID  int            `json:"channel_id"`
	Model      string         `json:"model"`
	Day        string         `json:"day"`
	Submitted  int64          `json:"submitted"`
	Finished   int64          `json:"finished,omitempty"`
	Prompt     string         `json:"prompt"`
	Parameters map[string]any `json:"parameters,omitempty"`
	Materials  []Material     `json:"materials"`
	Videos     []Object       `json:"videos,omitempty"`
}

const maxManifestBytes = 2 << 20

var errManifest = errors.New("invalid or incomplete archive manifest")

// MediaKey keeps the bridge's one-based, three-digit file numbering. Never
// copy arbitrary filenames or suffixes from incoming URLs into OSS keys.
func MediaKey(root, folder string, index int, mime string) string {
	return fmt.Sprintf("%s%s/%03d%s", root, folder, index, mediaExtension(mime))
}

// Persist the upload owner with the first PUT. This also covers losing the PUT
// acknowledgement or crashing before inputs/index.json can be written.
func (c Capture) inputOwner() string {
	return fmt.Sprintf("%d-%d-%d", c.ID, c.UserID, c.ChannelID)
}

func (s *Store) SaveReference(ctx context.Context, c Capture, index int, mime string, body io.Reader, limit int64) (Object, error) {
	root, err := s.Root(c.Day, c.TaskID)
	if err != nil || index < 1 || index > maxInputReferences || c.ID <= 0 || c.UserID <= 0 || c.ChannelID <= 0 {
		return Object{}, errManifest
	}
	key := MediaKey(root, "inputs", index, mime)
	return s.save(ctx, key, mime, body, limit, c.inputOwner())
}

// RecoverFailedInputs returns true if a durable index needs to be handed to
// the normal cleanup worker. Without an index, only remove this capture's own
// numbered inputs. Never list a prefix, fetch a source URL or touch outputs.
func (s *Store) RecoverFailedInputs(ctx context.Context, c Capture) (bool, error) {
	root, err := s.Root(c.Day, c.TaskID)
	if err != nil || !c.Replay || c.ID <= 0 || c.UserID <= 0 || c.ChannelID <= 0 {
		return false, errManifest
	}
	if _, err := s.Load(ctx, c.UserID, c.TaskID, c.Day); !missingKey(err) {
		// A completed archive is immutable. Access errors must never be
		// interpreted as a missing manifest.
		return false, err
	}
	m, err := s.LoadInput(ctx, c.UserID, c.TaskID, c.Day)
	if err == nil {
		if m.ID != c.ID || m.ChannelID != c.ChannelID {
			return false, errManifest
		}
		return true, nil
	}
	if !missingKey(err) {
		return false, err
	}
	input, err := ParseInput(c.ContentType, c.Body, MaxCaptureBody)
	if err != nil {
		// Parsing precedes the first upload. There is nothing to remove.
		return false, nil
	}
	for i, ref := range input.References {
		if ref.AssetID != "" {
			continue
		}
		key := MediaKey(root, "inputs", i+1, ref.MIME)
		if ref.URL != "" || ref.MIME == "" || ref.MIME == "application/octet-stream" {
			// The response Content-Type may differ from the URL extension.
			obj, err := s.ResumeReference(ctx, c, i+1, ref.Kind)
			if err != nil {
				return false, err
			}
			if obj.Key == "" {
				continue
			}
			key = obj.Key
		}
		if err := s.removeReference(ctx, c.inputOwner(), Object{Key: key}); err != nil {
			return false, err
		}
	}
	return false, nil
}

// Unlike a GET, a failed HEAD may carry no XML error code.
func missingObjectHeader(err error) bool {
	var e oss.ServiceError
	return errors.As(err, &e) && e.StatusCode == http.StatusNotFound && (e.Code == "" || e.Code == "NoSuchKey")
}

// ResumeReference recovers a previous upload even if the URL has no extension
// or has expired. Only probe the allowed names for this slot on spool replay.
func (s *Store) ResumeReference(ctx context.Context, c Capture, index int, kind string) (Object, error) {
	root, err := s.Root(c.Day, c.TaskID)
	if err != nil || index < 1 || index > maxInputReferences {
		return Object{}, errManifest
	}
	suffixes := map[string]bool{".bin": true}
	for mime, ext := range archiveExtensions {
		if strings.HasPrefix(mime, kind+"/") {
			suffixes[ext] = true
		}
	}
	var found Object
	for ext := range suffixes {
		key := fmt.Sprintf("%sinputs/%03d%s", root, index, ext)
		obj, err := s.inspect(ctx, key, c.inputOwner())
		if err != nil {
			if missingObjectHeader(err) {
				continue
			}
			return Object{}, err
		}
		if found.Key != "" || mediaExtension(obj.MIME) != ext || (!strings.HasPrefix(obj.MIME, kind+"/") && obj.MIME != "application/octet-stream") {
			return Object{}, errManifest
		}
		found = obj
	}
	return found, nil
}

func (s *Store) validate(m Manifest, final bool) (string, error) {
	root, err := s.Root(m.Day, m.TaskID)
	if err != nil || m.UserID <= 0 || m.ID <= 0 || m.ChannelID <= 0 || len(m.Materials) > 128 || len(m.Videos) > 64 || final && len(m.Videos) == 0 || !final && len(m.Videos) != 0 {
		return "", errManifest
	}
	for i, material := range m.Materials {
		if material.Missing != "" {
			if material.Object.Key != "" {
				return "", errManifest
			}
			continue
		}
		if material.Object.Key != MediaKey(root, "inputs", i+1, material.Object.MIME) {
			return "", errManifest
		}
	}
	for i, obj := range m.Videos {
		if obj.Key != MediaKey(root, "outputs", i+1, obj.MIME) {
			return "", errManifest
		}
	}
	if final {
		return root + "manifest.json", nil
	}
	return root + "inputs/index.json", nil
}

func (s *Store) WriteInput(ctx context.Context, m Manifest) error {
	return s.writeManifest(ctx, m, false)
}

func (s *Store) writeManifest(ctx context.Context, m Manifest, final bool) error {
	key, err := s.validate(m, final)
	if err != nil {
		return err
	}
	b, err := common.Marshal(m)
	if err != nil || len(b) > maxManifestBytes {
		return errManifest
	}
	return s.writeJSON(ctx, key, b)
}

type receiptFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	ETag string `json:"etag"`
}

// Finalize reads each reference back before publishing a complete manifest.
// Bind the optional cleanup receipt to the observed versions of those inputs.
func (s *Store) Finalize(ctx context.Context, m Manifest, confirmBridge bool) error {
	if _, err := s.validate(m, true); err != nil {
		return err
	}
	var files []receiptFile
	var hashes []string
	for _, ref := range m.Materials {
		if ref.Missing != "" {
			return ErrInvalidMedia
		}
		etag, err := s.copyVerifiedObject(ctx, ref.Object, io.Discard)
		if err != nil {
			return err
		}
		if confirmBridge {
			if etag == "" {
				return ErrInvalidMedia
			}
			files = append(files, receiptFile{Name: path.Base(ref.Object.Key), Size: ref.Object.Size, ETag: etag})
			hashes = append(hashes, ref.Object.SHA256)
		}
	}
	if err := s.writeManifest(ctx, m, true); err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	b, err := common.Marshal(map[string]any{"task_id": m.TaskID, "sha256": hashes, "files": files})
	if err != nil {
		return err
	}
	return s.writeJSON(ctx, s.Prefix+"/"+m.Day+"/"+m.TaskID+"/inputs/verified.json", b)
}

func (s *Store) Load(ctx context.Context, userID int, taskID, day string) (Manifest, error) {
	return s.readManifest(ctx, userID, taskID, day, true)
}

func (s *Store) LoadInput(ctx context.Context, userID int, taskID, day string) (Manifest, error) {
	return s.readManifest(ctx, userID, taskID, day, false)
}

func (s *Store) readManifest(ctx context.Context, userID int, taskID, day string, final bool) (Manifest, error) {
	var m Manifest
	root, err := s.Root(day, taskID)
	if err != nil {
		return m, err
	}
	key := root + "inputs/index.json"
	if final {
		key = root + "manifest.json"
	}
	r, err := s.Bucket.GetObject(key, oss.WithContext(ctx))
	if err != nil {
		return m, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, maxManifestBytes+1))
	if err != nil || len(b) > maxManifestBytes || common.Unmarshal(b, &m) != nil {
		return Manifest{}, errManifest
	}
	checked, err := s.validate(m, final)
	if err != nil || checked != key || m.UserID != userID || m.TaskID != taskID {
		return Manifest{}, errManifest
	}
	return m, nil
}

// Without an index only the original upload owner can authorize deletion.
// Older indexed inputs without the ownership header must match their digest.
func (s *Store) removeReference(ctx context.Context, owner string, ref Object) error {
	headers, err := s.Bucket.GetObjectDetailedMeta(ref.Key, oss.WithContext(ctx))
	if missingObjectHeader(err) {
		return nil
	}
	if err != nil {
		return err
	}
	storedOwner := headers.Get("X-Oss-Meta-Archive-Owner")
	if storedOwner != owner && (storedOwner != "" || ref.SHA256 == "") {
		return nil
	}
	if ref.SHA256 != "" && (headers.Get("X-Oss-Meta-Sha256") != ref.SHA256 || headers.Get("Content-Length") != fmt.Sprint(ref.Size)) {
		return nil
	}
	etag := headers.Get("ETag")
	if etag == "" {
		return errManifest
	}
	return s.Bucket.DeleteObject(ref.Key, oss.WithContext(ctx), oss.IfMatch(etag))
}

// RemoveInputs is used for jobs that never produced a retrievable result.
func (s *Store) RemoveInputs(ctx context.Context, m Manifest) error {
	key, err := s.validate(m, false)
	if err != nil {
		return err
	}
	owner := Capture{ID: m.ID, UserID: m.UserID, ChannelID: m.ChannelID}.inputOwner()
	for _, ref := range m.Materials {
		if ref.Object.Key != "" {
			if err = s.removeReference(ctx, owner, ref.Object); err != nil {
				return err
			}
		}
	}
	return s.Bucket.DeleteObject(key, oss.WithContext(ctx))
}
