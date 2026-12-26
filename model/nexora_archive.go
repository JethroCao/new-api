package model

import (
	"context"
	"errors"

	"gorm.io/gorm/clause"
)

const (
	NexoraArchivePending  = "pending"
	NexoraArchiveComplete = "complete"
	NexoraArchiveFailed   = "failed"
	NexoraArchiveSkipped  = "skipped"
	// Terminal for the scheduler. The input directory needs manual review.
	NexoraArchiveCleanupPending = "cleanup_pending"
)

// NexoraArchive tracks one task's archive independently of the generation
// status. InputKey is the expected private index path. An interrupted upload
// may have left numbered inputs without writing the index itself.
type NexoraArchive struct {
	ID          int64  `gorm:"primaryKey;index:,composite:due,priority:3"`
	TaskRowID   int64  `gorm:"not null;uniqueIndex"`
	TaskID      string `gorm:"size:191;not null"`
	UserID      int    `gorm:"not null"`
	ChannelID   int    `gorm:"not null"`
	Status      string `gorm:"size:16;not null;index:,composite:due,priority:1"`
	InputKey    string `gorm:"type:text;not null"`
	Attempts    int
	NextAttempt int64  `gorm:"not null;index:,composite:due,priority:2"`
	LastError   string `gorm:"size:255"`
	CreatedAt   int64
	UpdatedAt   int64
}

// CreateNexoraArchive is safe to repeat after a manifest upload. Replaying a
// submission must never reset a retry schedule or reopen a finished archive.
func CreateNexoraArchive(ctx context.Context, item *NexoraArchive) error {
	if item == nil || item.TaskRowID <= 0 || item.TaskID == "" || item.UserID <= 0 || item.ChannelID <= 0 || item.InputKey == "" {
		return errors.New("invalid archive task or input manifest")
	}
	if item.Status != NexoraArchiveCleanupPending {
		item.Status = NexoraArchivePending
	}
	return DB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "task_row_id"}},
		DoNothing: true,
	}).Create(item).Error
}

func PendingNexoraArchives(ctx context.Context, now int64, limit int) ([]NexoraArchive, error) {
	if limit <= 0 {
		return nil, nil
	}
	var items []NexoraArchive
	err := DB.WithContext(ctx).
		Where("status = ? AND next_attempt <= ?", NexoraArchivePending, now).
		Order("next_attempt, id").Limit(limit).Find(&items).Error
	return items, err
}

func NexoraArchiveTask(ctx context.Context, item NexoraArchive) (*Task, error) {
	var task Task
	err := DB.WithContext(ctx).
		Where("id = ? AND user_id = ? AND channel_id = ?", item.TaskRowID, item.UserID, item.ChannelID).
		First(&task).Error
	found, err := RecordExist(err)
	// Public task IDs are case-sensitive even on a case-insensitive collation.
	if err != nil || !found || task.TaskID != item.TaskID {
		return nil, err
	}
	return &task, nil
}

// UpdateNexoraArchive ignores stale attempts after a scheduler handover.
// reason is a fixed diagnostic code, never a raw URL or provider response.
func UpdateNexoraArchive(ctx context.Context, item NexoraArchive, status string, attempts int, nextAttempt int64, reason string) error {
	switch status {
	case NexoraArchivePending, NexoraArchiveComplete, NexoraArchiveFailed, NexoraArchiveSkipped, NexoraArchiveCleanupPending:
	default:
		return errors.New("invalid archive status")
	}
	return DB.WithContext(ctx).Model(&NexoraArchive{}).
		Where("id = ? AND task_row_id = ? AND status = ?", item.ID, item.TaskRowID, NexoraArchivePending).
		Where("attempts = ? AND next_attempt = ?", item.Attempts, item.NextAttempt).
		Updates(map[string]any{
			"status": status, "attempts": attempts, "next_attempt": nextAttempt, "last_error": reason,
		}).Error
}
