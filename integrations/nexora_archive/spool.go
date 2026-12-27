package archive

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const (
	// MaxCaptureBody accommodates a 64 MiB upload after Base64 encoding.
	MaxCaptureBody = 96 << 20
	maxCaptureMeta = 16 << 10
	spoolTTL       = 4 * time.Hour
)

// ErrAwaitingResult defers classification without counting an upload failure.
var ErrAwaitingResult = errors.New("waiting for task artifacts")

type Capture struct {
	ID                                int64
	UserID, ChannelID                 int
	TaskID, Model, Group, ContentType string
	Day                               string
	Submitted                         int64
	Body                              []byte `json:"-"`
	Replay                            bool   `json:"-"`
	WaitForVideo                      bool   `json:"-"`
}

type spoolEntry struct {
	name    string
	size    int64
	expires time.Time
	retry   time.Time
	backoff time.Duration
	replay  bool
	remove  bool
}

// Each gateway process owns a private local queue. The directory must not
// be shared with a second process, a network volume or the scratch directory.
type Spool struct {
	dir            string
	aead           cipher.AEAD
	limit          int64
	wake           chan struct{}
	running        atomic.Bool
	mu             sync.Mutex
	used           int64
	candidateBytes int64
	entries        []spoolEntry
}

var spoolFile = regexp.MustCompile(`^(capture|candidate)-[A-Z2-7]{26,}\.(tmp|enc)$`)

func OpenSpool(dir string, key []byte, limit int64) (*Spool, error) {
	if dir == "" || len(key) != 32 || limit <= 0 {
		return nil, errors.New("invalid archive spool configuration")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	dir = filepath.Clean(dir)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return nil, errors.New("archive spool requires a private directory")
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	s := &Spool{dir: dir, aead: aead, limit: limit, wake: make(chan struct{}, 1)}
	for _, file := range files {
		if !spoolFile.MatchString(file.Name()) || !file.Type().IsRegular() {
			continue
		}
		stat, err := file.Info()
		if err != nil {
			return nil, err
		}
		expires := stat.ModTime().Add(spoolTTL)
		expired := strings.HasSuffix(file.Name(), ".tmp") || !expires.After(time.Now())
		if expired {
			if err := os.Remove(filepath.Join(dir, file.Name())); err == nil {
				continue
			}
			common.SysError(common.LogText("Could not remove expired archive capture"))
		}
		s.used += stat.Size()
		if strings.HasPrefix(file.Name(), "candidate-") {
			s.candidateBytes += stat.Size()
		}
		s.entries = append(s.entries, spoolEntry{name: file.Name(), size: stat.Size(), expires: expires, replay: true, remove: expired})
	}
	return s, nil
}

// Put seals the metadata and raw body together before any bytes reach disk.
// The newline delimits compact JSON from arbitrary binary form data.
func (s *Spool) Put(c Capture) error {
	if len(c.Body) == 0 || len(c.Body) > MaxCaptureBody {
		return errors.New("invalid archive capture size")
	}
	meta, err := common.Marshal(c)
	if err != nil || len(meta) > maxCaptureMeta {
		return errors.New("invalid archive capture metadata")
	}
	size := int64(len(meta) + 1 + len(c.Body) + s.aead.Overhead())
	s.mu.Lock()
	defer s.mu.Unlock()
	if size > s.limit-s.used {
		return errors.New("archive spool full")
	}
	// The authenticated filename keeps unclassified jobs invisible to
	// older workers if the gateway is rolled back with a nonempty queue.
	prefix := "capture-"
	if c.WaitForVideo {
		// A backlog of slow or non-video jobs must leave at least half
		// of the spool available to confirmed videos.
		if size > s.limit/2-s.candidateBytes {
			return errors.New("unclassified archive spool full")
		}
		prefix = "candidate-"
	}
	name := prefix + rand.Text() + ".enc"
	buf := make([]byte, 0, size)
	buf = append(buf, meta...)
	buf = append(buf, '\n')
	buf = append(buf, c.Body...)
	sealed := s.aead.Seal(buf[:0], nil, buf, []byte(name))

	tmp := filepath.Join(s.dir, strings.TrimSuffix(name, ".enc")+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err = f.Write(sealed); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(s.dir, name)); err != nil {
		return err
	}
	s.used += size
	if c.WaitForVideo {
		s.candidateBytes += size
	}
	s.entries = append(s.entries, spoolEntry{name: name, size: size, expires: time.Now().Add(spoolTTL)})
	select {
	case s.wake <- struct{}{}:
	default:
	}
	// Persist the rename as well as the ciphertext before acknowledging Put.
	dir, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (s *Spool) deliver(ctx context.Context, entry spoolEntry, upload func(context.Context, Capture) error) (err error) {
	// The worker runs outside request recovery. Isolate malformed media and
	// provider failures without logging an exception containing customer data.
	defer func() {
		if recover() != nil {
			err = errors.New("archive capture delivery panic")
		}
	}()
	if entry.size <= int64(s.aead.Overhead()) || entry.size > int64(MaxCaptureBody+maxCaptureMeta+1+s.aead.Overhead()) {
		return errors.New("invalid archive spool size")
	}
	f, err := os.OpenInRoot(s.dir, entry.name)
	if err != nil {
		return err
	}
	defer f.Close()
	data := make([]byte, entry.size)
	if _, err := io.ReadFull(f, data); err != nil {
		return err
	}
	data, err = s.aead.Open(data[:0], nil, data, []byte(entry.name))
	if err != nil {
		return err
	}
	var c Capture
	meta, body, ok := bytes.Cut(data, []byte{'\n'})
	if !ok || len(body) == 0 || len(body) > MaxCaptureBody || common.Unmarshal(meta, &c) != nil {
		return errors.New("invalid archive spool payload")
	}
	c.Body = body
	c.Replay = entry.replay
	c.WaitForVideo = strings.HasPrefix(entry.name, "candidate-")
	attempt, cancel := context.WithTimeout(ctx, min(time.Until(entry.expires), 5*time.Minute))
	defer cancel()
	return upload(attempt, c)
}

func (s *Spool) Run(ctx context.Context, upload func(context.Context, Capture) error) {
	if !s.running.CompareAndSwap(false, true) {
		return
	}
	defer s.running.Store(false)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		s.drain(ctx, upload)
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-ticker.C:
		}
	}
}

// Drain one snapshot. A failed item waits independently of newer captures.
func (s *Spool) drain(ctx context.Context, upload func(context.Context, Capture) error) {
	s.mu.Lock()
	batch := s.entries
	s.entries = nil
	s.mu.Unlock()
	pending := batch[:0]
	for _, entry := range batch {
		if ctx.Err() != nil {
			pending = append(pending, entry)
			continue
		}
		now := time.Now()
		if now.Before(entry.retry) && (entry.remove || now.Before(entry.expires)) {
			pending = append(pending, entry)
			continue
		}
		if !entry.remove && now.Before(entry.expires) {
			err := s.deliver(ctx, entry, upload)
			if errors.Is(err, ErrAwaitingResult) {
				entry.retry = time.Now().Add(30 * time.Second)
				pending = append(pending, entry)
				continue
			}
			entry.remove = err == nil
			entry.replay = true
		}
		if !entry.remove && !time.Now().Before(entry.expires) {
			common.SysError(common.LogText("Archive capture expired before delivery"))
			entry.remove = true
		}
		if entry.remove {
			err := os.Remove(filepath.Join(s.dir, entry.name))
			if err == nil || errors.Is(err, os.ErrNotExist) {
				s.mu.Lock()
				s.used -= entry.size
				if strings.HasPrefix(entry.name, "candidate-") {
					s.candidateBytes -= entry.size
				}
				s.mu.Unlock()
				continue
			}
		}
		if entry.backoff == 0 {
			common.SysError(common.LogText("Archive capture processing failed, will retry"))
		}
		entry.backoff = min(5*time.Minute, max(5*time.Second, 2*entry.backoff))
		entry.retry = time.Now().Add(entry.backoff)
		pending = append(pending, entry)
	}
	s.mu.Lock()
	s.entries = append(pending, s.entries...)
	s.mu.Unlock()
}
