package controller

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	archive "github.com/QuantumNous/new-api/integrations/nexora_archive"
	"github.com/QuantumNous/new-api/model"
	pluginruntime "github.com/QuantumNous/new-api/pkg/jsplugin"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaytypes "github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const (
	archiveRefLimit   = 128 << 20
	archiveVideoLimit = 512 << 20
)

type videoArchive struct {
	store      *archive.Store
	spool      *archive.Spool
	groups     map[string]bool
	models     map[string]bool
	handoffs   chan struct{}
	candidates chan struct{}
}

// Set once, before any handlers or schedulers start.
var nexoraArchive *videoArchive

func StartNexoraArchive() func() {
	if os.Getenv("NEXORA_ARCHIVE_ENABLED") != "true" {
		return func() {}
	}
	a, err := openVideoArchive()
	if err != nil {
		common.SysError(common.LogText("Nexora archive disabled: invalid storage, spool or scope configuration"))
		return func() {}
	}
	nexoraArchive = a
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.spool.Run(ctx, a.upload)
	}()
	service.RegisterSystemTaskHandler(a)
	return func() { cancel(); <-done }
}

func archiveScope(value string) map[string]bool {
	names := map[string]bool{}
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" && item != "*" {
			names[item] = true
		}
	}
	return names
}

func openVideoArchive() (*videoArchive, error) {
	store, err := archive.OpenStore()
	if err != nil {
		return nil, err
	}
	groups := archiveScope(os.Getenv("NEXORA_ARCHIVE_GROUPS"))
	dir := os.Getenv("NEXORA_ARCHIVE_DIR")
	key, err := base64.StdEncoding.DecodeString(os.Getenv("NEXORA_ARCHIVE_SPOOL_KEY"))
	if err != nil || len(key) != 32 || len(groups) == 0 || !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
		return nil, errors.New("invalid archive configuration")
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("archive directory must be private")
	}
	store.TempDir = dir
	spool, err := archive.OpenSpool(filepath.Join(dir, "queue"), key, 2<<30)
	if err != nil {
		return nil, err
	}
	return &videoArchive{
		store: store, spool: spool, groups: groups, models: archiveScope(os.Getenv("NEXORA_ARCHIVE_MODELS")),
		handoffs: make(chan struct{}, 2), candidates: make(chan struct{}, 1),
	}, nil
}

type archiveRequest struct {
	reader      io.ReadCloser
	size        int64
	contentType string
	video       bool
}

// Observe the input before a request plugin can replace it. A separate reader
// survives cache replacement without advancing the caller's cursor.
func beginVideoArchive(c *gin.Context, info *relaycommon.RelayInfo) *archiveRequest {
	a := nexoraArchive
	if a == nil || info == nil || c.Request.Method != http.MethodPost {
		return nil
	}
	// An auto key may be routed to a different group on retry. Only the
	// accepted task's group authorizes persisting the body in commit.
	if !a.groups[info.UsingGroup] && info.UsingGroup != "auto" && info.TokenGroup != "auto" {
		return nil
	}
	path := common.NormalizeRelayPath(c.Request.URL.Path)
	endpoint, _ := common.GetContextKeyType[pluginruntime.PinnedEndpoint](c, pluginruntime.ContextKeyPinnedEndpoint)
	if endpoint.Protocol == pluginruntime.ProtocolOpenAIImage || endpoint.Protocol == relaytypes.RelayFormatOpenAIResponses ||
		strings.HasPrefix(path, "/v1/images/") || strings.HasPrefix(path, "/v1/audio/") || path == "/v1/responses" || path == "/v1/chat/completions" {
		return nil
	}
	// Native routes don't necessarily declare the media type until the
	// selected channel has accepted the task. Keep a reader, not a copy.
	video := endpoint.Protocol == "openai_video" || path == "/v1/videos" || path == "/v1/video/generations" ||
		(strings.HasPrefix(path, "/v1/videos/") && strings.HasSuffix(path, "/remix")) || a.models[info.OriginModelName]
	storage, err := common.GetBodyStorage(c)
	if err != nil || storage.Size() <= 0 || storage.Size() > archive.MaxCaptureBody {
		common.SysError(common.LogText("Nexora archive skipped: input unavailable or over limit"))
		return nil
	}
	reader, err := storage.NewReader()
	if err != nil {
		common.SysError(common.LogText("Nexora archive skipped: cannot read input"))
		return nil
	}
	return &archiveRequest{reader: reader, size: storage.Size(), contentType: c.GetHeader("Content-Type"), video: video}
}

func archiveVideoAction(action string) bool {
	switch action {
	case "t2v", "i2v", "v2v", "m2v", "r2v", "first_last_frame", "video_edit", "video_extension", "video_generation", "generate_video", "video_upscale":
		return true
	}
	return strings.HasSuffix(action, "_to_video")
}

// The only synchronous work after acceptance is a bounded encrypted handoff.
// An archive failure cannot trigger an upstream resubmission.
func (r *archiveRequest) commit(task *model.Task) {
	a := nexoraArchive
	if task == nil || task.Status == model.TaskStatusFailure || !task.ResultRetrievable() || !a.groups[task.Group] || task.Platform == constant.TaskPlatformSuno {
		return
	}
	action := strings.ToLower(strings.TrimSpace(task.Action))
	switch action {
	case "t2i", "i2i", "t2a", "tts", "image_generation", "image_edit", "audio_generation", "text_generation":
		return
	}
	if strings.HasSuffix(action, "_to_image") || strings.HasSuffix(action, "_to_audio") || strings.HasSuffix(action, "_to_text") {
		return
	}
	// Generic actions such as "generate" and "remix" are ambiguous on
	// native routes. Only a typed artifact can confirm them as video.
	waitForVideo := !r.video && !archiveVideoAction(action)
	handoffs := a.handoffs
	if waitForVideo {
		if !taskHasPluginExecution(task) {
			return
		}
		handoffs = a.candidates
	}
	select {
	case handoffs <- struct{}{}:
		defer func() { <-handoffs }()
	case <-time.After(250 * time.Millisecond):
		common.SysError(common.LogText("Nexora archive handoff busy for row %d", task.ID))
		return
	}
	// A failed status can replace the bridge receipt and its original UTC
	// admission timestamp. Keep the upload day stable across restarts.
	delivery, err := a.store.DeliveryForTask(task)
	if err != nil {
		common.SysError(common.LogText("Nexora archive handoff failed for row %d", task.ID))
		return
	}
	data := make([]byte, r.size)
	_, err = io.ReadFull(r.reader, data)
	if err != nil || a.spool.Put(archive.Capture{
		ID: task.ID, UserID: task.UserId, TaskID: task.TaskID, ChannelID: task.ChannelId, Group: task.Group, Day: delivery.Day,
		Model: task.Properties.OriginModelName, Submitted: task.SubmitTime, ContentType: r.contentType, Body: data,
		WaitForVideo: waitForVideo,
	}) != nil {
		common.SysError(common.LogText("Nexora archive handoff failed for row %d", task.ID))
	}
}

// Each node hands off a complete input index or a possible partial upload
// left by a failed task. Never retry or delete the latter's OSS objects.
func (a *videoArchive) upload(ctx context.Context, c archive.Capture) error {
	if !a.groups[c.Group] {
		return nil
	}
	entry := model.NexoraArchive{TaskRowID: c.ID, UserID: c.UserID, ChannelID: c.ChannelID, TaskID: c.TaskID}
	task, err := model.NexoraArchiveTask(ctx, entry)
	if err != nil {
		return err
	}
	if task == nil || task.Group != c.Group {
		return nil
	}
	if c.WaitForVideo {
		// Do not fetch references or write any OSS object until the plugin
		// positively identifies a video. This also applies after a restart.
		if !task.ResultRetrievable() || task.Status == model.TaskStatusFailure {
			return nil
		}
		if task.Status != model.TaskStatusSuccess {
			return archive.ErrAwaitingResult
		}
		artifacts, err := projectTaskArtifacts(task)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(artifacts, isArchiveVideo) {
			return nil
		}
	}
	if c.Day == "" {
		delivery, err := a.store.DeliveryForTask(task)
		if err != nil {
			return err
		}
		c.Day = delivery.Day
	}
	root, err := a.store.Root(c.Day, c.TaskID)
	if err != nil {
		return err
	}
	entry.InputKey = root + "inputs/index.json"
	if !task.ResultRetrievable() || task.Status == model.TaskStatusFailure {
		if !c.Replay {
			return nil
		}
		// A previous PUT may have succeeded even if no acknowledgement
		// reached us. Record the original path without probing or mutating it.
		entry.Status = model.NexoraArchiveCleanupPending
		entry.LastError = "upload_interrupted"
		return model.CreateNexoraArchive(ctx, &entry)
	}
	input, err := archive.ParseInput(c.ContentType, c.Body, archive.MaxCaptureBody)
	if err != nil {
		entry.LastError = "unsupported_input"
		if err = model.CreateNexoraArchive(ctx, &entry); err != nil {
			return err
		}
		return model.UpdateNexoraArchive(ctx, entry, model.NexoraArchiveFailed, 0, 0, "unsupported_input")
	}
	m := archive.Manifest{Day: c.Day, ID: c.ID, UserID: c.UserID, TaskID: c.TaskID, ChannelID: c.ChannelID, Model: c.Model, Submitted: c.Submitted, Parameters: input.Parameters, Prompt: input.Prompt}
	for i, ref := range input.References {
		material := archive.Material{Role: ref.Role, Kind: ref.Kind}
		switch {
		case ref.AssetID != "":
			material.Missing = "private_asset"
		case ref.URL != "":
			if c.Replay {
				material.Object, err = a.store.ResumeReference(ctx, c, i+1, ref.Kind)
				if err != nil {
					return err
				}
			}
			if material.Object.Key == "" {
				err = archiveReference(ctx, ref.URL, archiveRefLimit, func(mime string, r io.Reader) error {
					var saveErr error
					material.Object, saveErr = a.saveReference(ctx, c, i+1, ref.Kind, mime, r)
					return saveErr
				})
				// A restricted or expired reference must not discard the rest
				// of the job. Keep the gap explicit and block complete exports.
				if errors.Is(err, errTaskMediaRequestRejected) || (errors.Is(err, errArchiveMedia) && time.Since(time.Unix(c.Submitted, 0)) >= 30*time.Minute) {
					material.Missing = "reference_unavailable"
					err = nil
				}
			}
		default:
			material.Object, err = a.saveReference(ctx, c, i+1, ref.Kind, ref.MIME, bytes.NewReader(ref.Data))
		}
		if err != nil {
			return err
		}
		m.Materials = append(m.Materials, material)
	}
	if err = a.store.WriteInput(ctx, m); err != nil {
		return err
	}
	return model.CreateNexoraArchive(ctx, &entry)
}

func (a *videoArchive) saveReference(ctx context.Context, c archive.Capture, index int, kind, mime string, body io.Reader) (archive.Object, error) {
	reader := bufio.NewReader(body)
	if mime == "" || mime == "application/octet-stream" {
		header, _ := reader.Peek(512)
		mime = http.DetectContentType(header)
	}
	if !strings.HasPrefix(mime, kind+"/") && mime != "application/octet-stream" {
		return archive.Object{}, errArchiveMedia
	}
	return a.store.SaveReference(ctx, c, index, mime, reader, archiveRefLimit)
}

func (a *videoArchive) Type() string            { return "nexora_archive" }
func (a *videoArchive) Enabled() bool           { return true }
func (a *videoArchive) Interval() time.Duration { return 15 * time.Second }
func (a *videoArchive) NewPayload() any         { return nil }

func (a *videoArchive) Run(ctx context.Context, job *model.SystemTask, runnerID string) {
	items, err := model.PendingNexoraArchives(ctx, time.Now().Unix(), 100)
	status := model.SystemTaskStatusSucceeded
	processed := 0
	for _, item := range items {
		if err = ctx.Err(); err != nil {
			break
		}
		if err = a.process(ctx, item); err != nil {
			break
		}
		processed++
	}
	if err != nil {
		status = model.SystemTaskStatusFailed
		err = errors.New("archive batch interrupted")
	}
	finishSystemTaskHandler(job, runnerID, status, map[string]int{"processed": processed}, err)
}

func (a *videoArchive) process(ctx context.Context, item model.NexoraArchive) error {
	if item.LastError == "unsupported_input" {
		return model.UpdateNexoraArchive(ctx, item, model.NexoraArchiveFailed, item.Attempts, 0, "unsupported_input")
	}
	task, err := model.NexoraArchiveTask(ctx, item)
	if err != nil {
		return err
	}
	if task == nil || !a.groups[task.Group] {
		return model.UpdateNexoraArchive(ctx, item, model.NexoraArchiveSkipped, item.Attempts, 0, "task_unavailable")
	}
	if task.ResultRetrievable() && task.Status != model.TaskStatusSuccess && task.Status != model.TaskStatusFailure {
		return model.UpdateNexoraArchive(ctx, item, model.NexoraArchivePending, item.Attempts, time.Now().Unix()+30, "")
	}
	pass, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	status, reason, err := a.finish(pass, task, item.InputKey)
	next := int64(0)
	attempts := item.Attempts
	if err != nil {
		attempts++
		status = model.NexoraArchiveFailed
		if attempts < 10 {
			status = model.NexoraArchivePending
			next = time.Now().Unix() + min(900, int64(15)<<attempts)
		}
	}
	return model.UpdateNexoraArchive(ctx, item, status, attempts, next, reason)
}

func (a *videoArchive) finish(ctx context.Context, task *model.Task, inputKey string) (string, string, error) {
	day, ok := strings.CutPrefix(inputKey, a.store.Prefix+"/")
	if !ok || len(day) < 10 {
		return model.NexoraArchiveFailed, "invalid_scope", nil
	}
	day = day[:10]
	root, err := a.store.Root(day, task.TaskID)
	if err != nil || inputKey != root+"inputs/index.json" {
		return model.NexoraArchiveFailed, "invalid_scope", nil
	}
	// Never open or modify a failed task's objects. Its index can be missing,
	// unreadable or already replaced, just like any of the numbered inputs.
	if !task.ResultRetrievable() {
		return model.NexoraArchiveCleanupPending, "result_discarded", nil
	}
	if task.Status == model.TaskStatusFailure {
		return model.NexoraArchiveCleanupPending, "not_generated", nil
	}
	m, err := a.store.LoadInput(ctx, task.UserId, task.TaskID, day)
	if err != nil {
		return "", "read_input", err
	}
	if m.ID != task.ID || m.ChannelID != task.ChannelId {
		return model.NexoraArchiveFailed, "invalid_scope", nil
	}
	m.Finished = task.FinishTime
	delivery, err := a.store.DeliveryForTask(task)
	if err != nil || delivery.Day != m.Day {
		return model.NexoraArchiveFailed, "invalid_delivery", nil
	}
	m.Videos, err = a.store.BridgeVideos(ctx, task, delivery, false)
	if errors.Is(err, archive.ErrIncompleteVideos) {
		return "", "incomplete_videos", errArchiveMedia
	}
	if err != nil {
		return "", "video_transfer", err
	}
	if len(m.Videos) == 0 {
		writer := service.NewNexoraOutputStore(a.store, &m, archiveVideoLimit)
		err = archiveTaskVideos(ctx, task, archiveVideoLimit, func(artifact types.TaskArtifact, body io.Reader) error {
			_, persistErr := writer.Persist(ctx, task, artifact, body)
			return persistErr
		})
		if err != nil {
			return "", "video_transfer", err
		}
	}
	if delivery.Count != nil && *delivery.Count != len(m.Videos) {
		return "", "incomplete_videos", errArchiveMedia
	}
	for _, material := range m.Materials {
		if material.Missing != "" {
			return model.NexoraArchiveFailed, "incomplete_references", nil
		}
	}
	bridge := task.Platform == "dreamina-cli" && (delivery.Storage == "oss" || len(delivery.URLs) > 0)
	if err = a.store.Finalize(ctx, m, bridge); err != nil {
		if errors.Is(err, archive.ErrInvalidMedia) {
			return "", "verify_reference", err
		}
		return "", "write_manifest", err
	}
	return model.NexoraArchiveComplete, "", nil
}
