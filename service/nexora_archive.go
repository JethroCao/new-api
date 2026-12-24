package service

import (
	"context"
	"errors"
	"io"
	"strings"

	archive "github.com/QuantumNous/new-api/integrations/nexora_archive"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/types"
)

// This store belongs to one archive pass. Only Persist is enabled. Private
// archives must never become another source of public artifact downloads.
type nexoraOutputStore struct {
	disabledArtifactStore
	destination *archive.Store
	manifest    *archive.Manifest
	limit       int64
}

func NewNexoraOutputStore(destination *archive.Store, manifest *archive.Manifest, limit int64) TaskArtifactStore {
	return &nexoraOutputStore{destination: destination, manifest: manifest, limit: limit}
}

func (s *nexoraOutputStore) Enabled() bool { return true }

func (s *nexoraOutputStore) Persist(ctx context.Context, task *model.Task, artifact types.TaskArtifact, content io.Reader) (*StoredArtifactRef, error) {
	m := s.manifest
	if task == nil || m == nil || task.UserId != m.UserID || task.ID != m.ID || task.ChannelId != m.ChannelID || task.TaskID != m.TaskID || task.Status != model.TaskStatusSuccess || !task.ResultRetrievable() || artifact.Type != "video" || len(m.Videos) >= 64 {
		return nil, errors.New("invalid archive output")
	}
	root, err := s.destination.Root(m.Day, m.TaskID)
	if err != nil {
		return nil, err
	}
	mime := artifact.MimeType
	if !strings.HasPrefix(mime, "video/") {
		mime = "video/mp4"
	}
	key := archive.MediaKey(root, "outputs", len(m.Videos)+1, mime)
	obj, err := s.destination.Save(ctx, key, mime, content, s.limit)
	if err != nil {
		return nil, err
	}
	m.Videos = append(m.Videos, obj)
	return &StoredArtifactRef{Backend: "oss", Bucket: s.destination.Name, ObjectKey: key, MimeType: obj.MIME, Size: obj.Size}, nil
}
