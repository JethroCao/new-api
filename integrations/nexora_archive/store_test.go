package archive

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type memoryBucket map[string][]byte

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return &Store{Bucket: memoryBucket{}, Name: "nexora-test", Region: "cn-hangzhou", Prefix: "prod/videos", TempDir: t.TempDir()}
}
func (b memoryBucket) PutObject(key string, r io.Reader, _ ...oss.Option) error {
	if _, ok := b[key]; ok {
		return oss.ServiceError{StatusCode: 409}
	}
	data, err := io.ReadAll(r)
	if err == nil {
		b[key] = data
	}
	return err
}
func (b memoryBucket) GetObject(key string, _ ...oss.Option) (io.ReadCloser, error) {
	data, ok := b[key]
	if !ok {
		return nil, oss.ServiceError{StatusCode: 404, Code: "NoSuchKey"}
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}
func (b memoryBucket) GetObjectDetailedMeta(key string, _ ...oss.Option) (http.Header, error) {
	data, ok := b[key]
	if !ok {
		return nil, oss.ServiceError{StatusCode: 404, Code: "NoSuchKey"}
	}
	h := http.Header{}
	h.Set("content-length", fmt.Sprint(len(data)))
	h.Set("etag", fmt.Sprintf(`"%x"`, sha256.Sum256(data)))
	h.Set("x-oss-meta-sha256", fmt.Sprintf("%x", sha256.Sum256(data)))
	h.Set("content-type", "video/mp4")
	if strings.HasSuffix(key, ".png") {
		h.Set("content-type", "image/png")
	}
	return h, nil
}

func TestPrivateArchiveObjects(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	const day = "2026/12/20"
	root, err := s.Root(day, "task_a")
	require.NoError(t, err)
	key := root + "inputs/001.png"
	save := func(input string) (Object, error) { return s.Save(ctx, key, "image/png", strings.NewReader(input), 4) }
	_, err = save("abcde")
	require.Error(t, err)
	_, err = save("")
	require.Error(t, err)
	assert.Empty(t, s.Bucket.(memoryBucket))
	obj, err := save("abcd")
	require.NoError(t, err)
	again, err := save("abcd")
	require.NoError(t, err)
	assert.Equal(t, obj, again)
	_, err = save("abcx")
	require.Error(t, err)
	m := Manifest{Day: day, ID: 11, UserID: 7, ChannelID: 2, TaskID: "task_a", Materials: []Material{{Kind: "image", Object: obj}}}
	require.NoError(t, s.WriteInput(ctx, m))
	require.Error(t, s.Finalize(ctx, m, true))
	assert.NotContains(t, s.Bucket.(memoryBucket), root+"inputs/verified.json")
	_, err = s.Load(ctx, 7, "task_a", day)
	require.Error(t, err)
	got, err := s.LoadInput(ctx, 7, "task_a", day)
	require.NoError(t, err)
	assert.Equal(t, m, got)
	_, err = s.LoadInput(ctx, 8, "task_a", day)
	require.Error(t, err)
	m.Materials[0].Object.Key = "another/user"
	require.Error(t, s.WriteInput(ctx, m))
	assert.Equal(t, []byte("abcd"), s.Bucket.(memoryBucket)[key])
}
func TestDreaminaArchiveScope(t *testing.T) {
	s := newTestStore(t)
	key := "prod/videos/2026/12/20/task_a/outputs/001.mp4"
	s.Bucket.(memoryBucket)[key] = []byte("video")
	base := "https://nexora-test.oss-cn-hangzhou.aliyuncs.com/"
	task := &model.Task{TaskID: "task_a", Platform: "dreamina-cli"}
	d := Delivery{Day: "2026/12/20", URLs: []string{base + key + "?sig=secret"}}
	obj, err := s.BridgeVideos(t.Context(), task, d, false)
	require.NoError(t, err)
	require.Len(t, obj, 1)
	assert.Equal(t, key, obj[0].Key)
	for _, raw := range []string{base + "../" + key, strings.Replace(base, "nexora-test", "foreign", 1) + key, base + strings.Replace(key, "task_a", "task_b", 1), "http://attacker.example/" + key} {
		d.URLs[0] = raw
		_, err = s.BridgeVideos(t.Context(), task, d, false)
		assert.Error(t, err)
	}
}

func TestArchiveSpoolRecovery(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	key := make([]byte, 32)
	rand.Read(key)
	_, err := OpenSpool(dir, key[:16], 8192)
	require.Error(t, err)
	s, err := OpenSpool(dir, key, 8192)
	require.NoError(t, err)
	require.Error(t, s.Put(Capture{ID: 1, Body: make([]byte, MaxCaptureBody+1)}))
	c := Capture{ID: 8, TaskID: "task_private", UserID: 9, ChannelID: 3, Model: "video-model", Group: "internal", ContentType: "multipart/form-data", Body: []byte("input\x00\n\xffsigned-secret")}
	require.NoError(t, s.Put(c))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	filename := filepath.Join(dir, files[0].Name())
	encrypted, err := os.ReadFile(filename)
	require.NoError(t, err)
	assert.NotContains(t, string(encrypted), "signed-secret")
	assert.NotContains(t, string(encrypted), c.TaskID)
	assert.NotContains(t, files[0].Name(), c.TaskID)
	info, err := files[0].Info()
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0600), info.Mode().Perm())

	// The disk budget counts encrypted files left by the previous process.
	s, err = OpenSpool(dir, key, info.Size())
	require.NoError(t, err)
	require.Error(t, s.Put(c))
	var delivered []Capture
	s.drain(t.Context(), func(_ context.Context, got Capture) error {
		delivered = append(delivered, got)
		return nil
	})
	c.Replay = true
	require.Equal(t, []Capture{c}, delivered)
	assert.NoFileExists(t, filename)
	require.NoError(t, s.Put(c))
}

func TestArchiveSpoolCorruptionAndExpiry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	key := make([]byte, 32)
	rand.Read(key)
	s, err := OpenSpool(dir, key, 8192)
	require.NoError(t, err)
	require.NoError(t, s.Put(Capture{ID: 1, Body: []byte("tamper")}))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, files, 1)
	bad := filepath.Join(dir, files[0].Name())
	data, err := os.ReadFile(bad)
	require.NoError(t, err)
	data[len(data)-1] ^= 1
	require.NoError(t, os.WriteFile(bad, data, 0600))
	require.NoError(t, s.Put(Capture{ID: 2, Body: []byte("valid")}))
	var delivered []int64
	s.drain(t.Context(), func(_ context.Context, c Capture) error {
		delivered = append(delivered, c.ID)
		return nil
	})
	assert.Equal(t, []int64{2}, delivered)
	// A key mismatch might be fixed on restart. Keep unreadable items only
	// until the same four-hour deadline as failed uploads.
	old := time.Now().Add(-4 * time.Hour)
	require.NoError(t, os.Chtimes(bad, old, old))
	_, err = OpenSpool(dir, key, 8192)
	require.NoError(t, err)
	assert.NoFileExists(t, bad)
}

func TestArchiveSpoolRetry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	synctest.Test(t, func(t *testing.T) {
		s, err := OpenSpool(dir, make([]byte, 32), 8192)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := make(chan int64, 4)
		first := true
		go s.Run(ctx, func(_ context.Context, c Capture) error {
			calls <- c.ID
			if first {
				first = false
				return errors.New("temporary upload failure")
			}
			return nil
		})
		synctest.Wait()
		require.NoError(t, s.Put(Capture{ID: 1, Body: []byte("first")}))
		synctest.Wait()
		require.NoError(t, s.Put(Capture{ID: 2, Body: []byte("second")}))
		synctest.Wait()
		require.Len(t, calls, 2)
		assert.Equal(t, int64(1), <-calls)
		assert.Equal(t, int64(2), <-calls)
		<-time.After(5 * time.Second)
		synctest.Wait()
		require.Len(t, calls, 1)
		assert.Equal(t, int64(1), <-calls)
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, files)
	})
}

func TestArchiveSpoolWaitForVideo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	synctest.Test(t, func(t *testing.T) {
		s, err := OpenSpool(dir, make([]byte, 32), 8192)
		require.NoError(t, err)
		candidate := Capture{ID: 1, WaitForVideo: true, Body: []byte("native")}
		known := Capture{ID: 2, Body: []byte("standard")}
		require.NoError(t, s.Put(candidate))
		require.NoError(t, s.Put(known))
		var delivered []Capture
		upload := func(_ context.Context, c Capture) error {
			delivered = append(delivered, c)
			if len(delivered) == 1 {
				return ErrAwaitingResult
			}
			return nil
		}
		s.drain(t.Context(), upload)
		time.Sleep(5 * time.Second)
		s.drain(t.Context(), upload)
		require.Equal(t, []Capture{candidate, known}, delivered)
		time.Sleep(25 * time.Second)
		s.drain(t.Context(), upload)
		require.Equal(t, []Capture{candidate, known, candidate}, delivered)
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, files)
	})
}

func TestArchiveSpoolReservesSpaceForConfirmedVideo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	key := make([]byte, 32)
	s, err := OpenSpool(dir, key, 4096)
	require.NoError(t, err)
	c := Capture{ID: 1, WaitForVideo: true, Body: bytes.Repeat([]byte("a"), 1200)}
	require.NoError(t, s.Put(c))
	s, err = OpenSpool(dir, key, 4096)
	require.NoError(t, err)
	require.Error(t, s.Put(c))
	require.NoError(t, s.Put(Capture{ID: 2, Body: c.Body}))
	var jobs []int64
	s.drain(t.Context(), func(_ context.Context, got Capture) error {
		jobs = append(jobs, got.ID)
		assert.Equal(t, got.ID == 1, got.WaitForVideo)
		return nil
	})
	require.ElementsMatch(t, []int64{1, 2}, jobs)
	require.NoError(t, s.Put(c))
}
