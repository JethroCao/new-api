// Package archive keeps private task archives separate from public media delivery.
package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

type Object struct {
	Key    string `json:"key"`
	Size   int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	MIME   string `json:"mime"`
}

var ErrInvalidMedia = errors.New("archive media missing or failed size or SHA-256 verification")

// Verify the bytes, even if a replacement copied the old object's metadata.
// The ETag identifies this exact GET for the bridge's later conditional check.
func (s *Store) copyVerifiedObject(ctx context.Context, obj Object, dst io.Writer) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if obj.Size <= 0 || len(obj.SHA256) != sha256.Size*2 {
		return "", ErrInvalidMedia
	}
	var headers http.Header
	r, err := s.Bucket.GetObject(obj.Key, oss.WithContext(ctx), oss.GetResponseHeader(&headers))
	if err != nil {
		return "", ErrInvalidMedia
	}
	defer r.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(r, obj.Size))
	if err != nil || n != obj.Size {
		return "", ErrInvalidMedia
	}
	// An object with the expected prefix but additional bytes is also invalid.
	var tail [1]byte
	if _, err := io.ReadFull(r, tail[:]); err != io.EOF || !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), obj.SHA256) {
		return "", ErrInvalidMedia
	}
	return headers.Get("ETag"), nil
}

// The OSS connection is restricted to the configured bucket and region.
// Request data must never provide an endpoint, credential, or bucket name.
// Keep this interface append-only. A key can change between HEAD and DELETE,
// and OSS does not enforce If-Match on a versionless delete.
type Bucket interface {
	PutObject(string, io.Reader, ...oss.Option) error
	GetObject(string, ...oss.Option) (io.ReadCloser, error)
	GetObjectDetailedMeta(string, ...oss.Option) (http.Header, error)
}

type Store struct {
	Bucket  Bucket
	Name    string
	Region  string
	Prefix  string
	TempDir string
}

var (
	safePart   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,191}$`)
	safePrefix = regexp.MustCompile(`^[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+)*$`)
	regionName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}$`)
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
)

// OpenStore reads only the archive-specific configuration. No public URL
// or client-provided credentials are accepted.
func OpenStore() (*Store, error) {
	const env = "NEXORA_ARCHIVE_"
	name, region := os.Getenv(env+"BUCKET"), strings.TrimPrefix(os.Getenv(env+"REGION"), "oss-")
	prefix := os.Getenv(env + "PREFIX")
	if prefix == "" {
		prefix = "prod/videos"
	}
	id, secret := os.Getenv(env+"ACCESS_KEY_ID"), os.Getenv(env+"ACCESS_KEY_SECRET")
	if id == "" || secret == "" || !regionName.MatchString(region) || !bucketName.MatchString(name) || !safePrefix.MatchString(prefix) || len(prefix) > 180 {
		return nil, errors.New("invalid archive OSS configuration")
	}
	endpoint := "oss-" + region
	if os.Getenv(env+"INTERNAL") == "true" {
		endpoint += "-internal"
	}
	opts := []oss.ClientOption{oss.Region(region), oss.AuthVersion(oss.AuthV4), oss.Timeout(10, 120), oss.EnableCRC(true)}
	if token := os.Getenv(env + "SECURITY_TOKEN"); token != "" {
		opts = append(opts, oss.SecurityToken(token))
	}
	client, err := oss.New("https://"+endpoint+".aliyuncs.com", id, secret, opts...)
	if err != nil {
		return nil, errors.New("could not initialize archive client")
	}
	b, err := client.Bucket(name)
	if err != nil {
		return nil, errors.New("invalid archive bucket")
	}
	return &Store{Bucket: b, Name: name, Region: region, Prefix: prefix}, nil
}

const dayLayout = "2006/01/02"

func (s *Store) Root(day, taskID string) (string, error) {
	if _, err := time.Parse(dayLayout, day); err != nil || !safePart.MatchString(taskID) {
		return "", errors.New("invalid archive identity")
	}
	return s.Prefix + "/" + day + "/" + taskID + "/", nil
}

func (s *Store) Inspect(ctx context.Context, key string) (Object, error) {
	return s.inspect(ctx, key, "")
}

func (s *Store) inspect(ctx context.Context, key, owner string) (Object, error) {
	h, err := s.Bucket.GetObjectDetailedMeta(key, oss.WithContext(ctx))
	if err != nil {
		return Object{}, err
	}
	if stored := h.Get("X-Oss-Meta-Archive-Owner"); owner != "" && stored != "" && owner != stored {
		return Object{}, errors.New("archive input owner mismatch")
	}
	size, err := strconv.ParseInt(h.Get("Content-Length"), 10, 64)
	digest := h.Get("X-Oss-Meta-Sha256")
	if err != nil || size < 1 || len(digest) != 64 {
		return Object{}, errors.New("invalid archive object metadata")
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return Object{}, errors.New("invalid archive digest")
	}
	return Object{Key: key, Size: size, SHA256: digest, MIME: h.Get("Content-Type")}, nil
}

// Save verifies the remote identity even when a previous attempt reached OSS
// but its acknowledgement was lost. Never overwrite a different object.
func (s *Store) Save(ctx context.Context, key, mime string, r io.Reader, limit int64) (Object, error) {
	return s.save(ctx, key, mime, r, limit, "")
}

func (s *Store) save(ctx context.Context, key, mime string, r io.Reader, limit int64, owner string) (Object, error) {
	if !strings.HasPrefix(key, s.Prefix+"/") || strings.Contains(key, "..") || limit <= 0 {
		return Object{}, errors.New("invalid object destination")
	}
	// Read a bounded stream into a private scratch file. A partial transfer
	// must never be published as a complete artifact.
	f, err := os.CreateTemp(s.TempDir, ".media-*")
	if err != nil {
		return Object{}, err
	}
	// Unlink immediately on Unix so even a crash cannot leave a plaintext file.
	if err := os.Remove(f.Name()); err != nil {
		defer os.Remove(f.Name())
	}
	defer f.Close()
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(digest, f), io.LimitReader(r, limit+1))
	if err != nil {
		return Object{}, err
	}
	if size <= 0 || size > limit {
		return Object{}, errors.New("invalid media size")
	}
	if _, err = f.Seek(0, io.SeekStart); err != nil {
		return Object{}, err
	}
	return s.put(ctx, key, mime, f, size, hex.EncodeToString(digest.Sum(nil)), owner)
}

func (s *Store) put(ctx context.Context, key, mime string, r io.Reader, size int64, digest, owner string) (Object, error) {
	opts := []oss.Option{oss.WithContext(ctx), oss.ObjectACL(oss.ACLPrivate), oss.ForbidOverWrite(true), oss.ContentType(mime), oss.ContentLength(size), oss.Meta("sha256", digest)}
	if owner != "" {
		opts = append(opts, oss.Meta("archive-owner", owner))
	}
	err := s.Bucket.PutObject(key, r, opts...)
	if err != nil {
		var e oss.ServiceError
		if !errors.As(err, &e) || e.StatusCode != http.StatusConflict {
			return Object{}, err
		}
	}
	obj, err := s.inspect(ctx, key, owner)
	if err != nil {
		return Object{}, err
	}
	if obj.Size != size || obj.SHA256 != digest {
		return Object{}, errors.New("archive object conflict")
	}
	return obj, nil
}

func (s *Store) writeJSON(ctx context.Context, key string, data []byte) error {
	d := sha256.Sum256(data)
	_, err := s.put(ctx, key, "application/json", bytes.NewReader(data), int64(len(data)), hex.EncodeToString(d[:]), "")
	return err
}
