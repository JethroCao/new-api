package archive

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
)

var errExportWrite = errors.New("could not write archive ZIP")

// Day is required for a manifest-only read without access to the task DB.
// Lookup must resolve a single successful, retrievable row owned by the user.
type ExportOptions struct {
	Day    string
	Lookup func(context.Context, int, string) (*model.Task, error)
}

func (s *Store) exportManifest(ctx context.Context, userID int, taskID string, opts ExportOptions) (Manifest, bool, error) {
	if opts.Lookup == nil {
		m, err := s.Load(ctx, userID, taskID, opts.Day)
		return m, false, err
	}
	task, err := opts.Lookup(ctx, userID, taskID)
	if err != nil || task == nil || task.UserId != userID || task.TaskID != taskID || task.ID <= 0 || task.ChannelId <= 0 || task.Status != model.TaskStatusSuccess || !task.ResultRetrievable() {
		return Manifest{}, false, errManifest
	}
	d, err := s.DeliveryForTask(task)
	if err != nil || (opts.Day != "" && opts.Day != d.Day) {
		return Manifest{}, false, errManifest
	}
	m, err := s.Load(ctx, userID, taskID, d.Day)
	if err == nil {
		if m.ID != task.ID || m.ChannelID != task.ChannelId {
			return Manifest{}, false, errManifest
		}
		return m, false, nil
	}
	// Never reinterpret denied access, invalid metadata or an unfinished
	// new archive as a legacy job. Only two explicit NoSuchKey results qualify.
	if !missingKey(err) {
		return Manifest{}, false, errManifest
	}
	if _, err = s.LoadInput(ctx, userID, taskID, d.Day); !missingKey(err) {
		return Manifest{}, false, errManifest
	}
	videos, err := s.BridgeVideos(ctx, task, d, true)
	if err != nil || len(videos) == 0 {
		return Manifest{}, false, errManifest
	}
	name := task.Properties.OriginModelName
	if name == "" {
		name = task.Properties.UpstreamModelName
	}
	if name == "" {
		name = "video"
	}
	return Manifest{ID: task.ID, UserID: userID, ChannelID: task.ChannelId, TaskID: taskID, Model: name, Day: d.Day, Submitted: task.SubmitTime, Finished: task.FinishTime, Videos: videos}, true, nil
}

func missingKey(err error) bool {
	var e oss.ServiceError
	return errors.As(err, &e) && e.StatusCode == 404 && e.Code == "NoSuchKey"
}

// Export publishes only a complete, verified archive. The temporary file
// lives beside dest so link(2) is atomic and cannot replace an existing file.
func (s *Store) Export(ctx context.Context, userID int, taskIDs []string, dest string, opts ExportOptions) error {
	if userID <= 0 || len(taskIDs) == 0 || !strings.EqualFold(filepath.Ext(dest), ".zip") {
		return errors.New("provide a user, one or more task IDs and a ZIP destination")
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return errors.New("archive destination exists or is inaccessible")
	}
	f, err := os.CreateTemp(filepath.Dir(dest), ".nexora-archive-*")
	if err != nil {
		return errExportWrite
	}
	defer os.Remove(f.Name())
	defer f.Close()
	z := zip.NewWriter(f)
	seen := make(map[int64]bool)
	for i, taskID := range taskIDs {
		if err := ctx.Err(); err != nil {
			return err
		}
		m, videoOnly, err := s.exportManifest(ctx, userID, taskID, opts)
		if err != nil {
			return fmt.Errorf("task %d: no verified archive or eligible historical delivery", i+1)
		}
		if seen[m.ID] {
			return errors.New("duplicate archive task")
		}
		seen[m.ID] = true
		if err := s.exportTask(ctx, z, m, videoOnly); err != nil {
			return fmt.Errorf("task %d: %w", i+1, err)
		}
	}
	if z.Close() != nil || f.Sync() != nil || f.Close() != nil {
		return errExportWrite
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if os.Link(f.Name(), dest) != nil {
		return errors.New("could not publish archive without overwriting destination")
	}
	return nil
}

// This format intentionally excludes internal IDs, storage paths and credentials.
// Keep video for readers of single-output archives, adding videos only for batches.
type exportFile struct {
	File   string `json:"file"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type exportMaterial struct {
	Label string `json:"label"`
	Kind  string `json:"kind"`
	Index int    `json:"index"`
	exportFile
	Thumb bool `json:"thumb"`
}

var archiveExtensions = map[string]string{
	"image/jpeg": ".jpg", "image/jpg": ".jpg", "image/png": ".png", "image/webp": ".webp",
	"image/gif": ".gif", "image/avif": ".avif", "image/heic": ".heic",
	"audio/wav": ".wav", "audio/x-wav": ".wav", "audio/mpeg": ".mp3", "audio/mp3": ".mp3",
	"audio/mp4": ".m4a", "audio/x-m4a": ".m4a", "audio/m4a": ".m4a", "audio/aac": ".aac", "audio/flac": ".flac", "audio/ogg": ".ogg",
	"video/mp4": ".mp4", "video/webm": ".webm", "video/quicktime": ".mov",
	"video/x-msvideo": ".avi", "video/mpeg": ".mpeg",
}

func (s *Store) exportTask(ctx context.Context, z *zip.Writer, m Manifest, videoOnly bool) error {
	if m.Model == "" || len(m.Model) > 190 || strings.ContainsAny(m.Model, "\x00\r\n:") {
		return errManifest
	}
	// Model IDs can include provider/model. Never let the ID add path segments.
	model := strings.NewReplacer("/", "_", "\\", "_").Replace(m.Model)
	dir := fmt.Sprintf("%d_%s/", m.ID, model)
	labels := map[string]string{"image": "图片", "video": "视频", "audio": "音频"}
	counts := make(map[string]int)
	materials := make([]exportMaterial, 0, len(m.Materials))
	for _, ref := range m.Materials {
		if ref.Missing != "" || labels[ref.Kind] == "" {
			return errors.New("reference material unavailable; refusing incomplete export")
		}
		counts[ref.Kind]++
		index := counts[ref.Kind]
		label := fmt.Sprintf("%s%d", labels[ref.Kind], index)
		file, err := s.exportObject(ctx, z, dir, label, ref.Object)
		if err != nil {
			return err
		}
		materials = append(materials, exportMaterial{Label: label, Kind: ref.Kind, Index: index, exportFile: file})
	}
	videos := make([]exportFile, 0, len(m.Videos))
	for i, video := range m.Videos {
		label := "成片"
		if i > 0 {
			label = fmt.Sprintf("成片%d", i+1)
		}
		file, err := s.exportObject(ctx, z, dir, label, video)
		if err != nil {
			return err
		}
		videos = append(videos, file)
	}
	info := map[string]any{"id": m.ID, "model": m.Model, "video": videos[0]}
	if m.Finished > 0 {
		info["collected_at"] = time.Unix(m.Finished, 0).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if len(videos) > 1 {
		info["videos"] = videos
	}
	if videoOnly {
		info["archive_mode"] = "video_only"
	} else {
		info["prompt"] = m.Prompt
		info["materials"] = materials
		info["seconds"] = m.Parameters["seconds"]
		if info["seconds"] == nil {
			info["seconds"] = m.Parameters["duration"]
		}
		info["ratio"] = m.Parameters["ratio"]
		if info["ratio"] == nil {
			info["ratio"] = m.Parameters["aspect_ratio"]
		}
	}
	data, err := common.Marshal(info)
	if err != nil {
		return errManifest
	}
	files := map[string][]byte{"信息.json": data}
	if !videoOnly {
		files["提示词.txt"] = []byte(m.Prompt)
	}
	for name, content := range files {
		entry, err := z.Create(dir + name)
		if err != nil {
			return errExportWrite
		}
		if _, err := entry.Write(content); err != nil {
			return errExportWrite
		}
	}
	return nil
}

func (s *Store) exportObject(ctx context.Context, z *zip.Writer, dir, label string, obj Object) (exportFile, error) {
	ext := mediaExtension(obj.MIME)
	name := label + ext
	header := &zip.FileHeader{Name: dir + name, Method: zip.Store}
	header.SetMode(0600)
	entry, err := z.CreateHeader(header)
	if err != nil {
		return exportFile{}, errExportWrite
	}
	if _, err = s.copyVerifiedObject(ctx, obj, entry); err != nil {
		return exportFile{}, err
	}
	return exportFile{File: name, Size: obj.Size, SHA256: obj.SHA256}, nil
}

func mediaExtension(mime string) string {
	mt, _, _ := strings.Cut(mime, ";")
	ext := archiveExtensions[strings.ToLower(strings.TrimSpace(mt))]
	if ext == "" {
		return ".bin"
	}
	return ext
}
