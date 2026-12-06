package model

import (
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"

	"gorm.io/gorm/clause"
)

// VolcengineTTSVoice records a post-paid speaker created through the gateway.
// Volcengine charges the voice-slot fee once, when a post-paid voice is first
// used for synthesis, so the gateway keeps the activation state here and adds
// the fee to that first synthesis.
type VolcengineTTSVoice struct {
	Id          int    `json:"id" gorm:"primaryKey"`
	ChannelId   int    `json:"channel_id" gorm:"uniqueIndex:idx_volcengine_tts_voice;not null"`
	SpeakerId   string `json:"speaker_id" gorm:"uniqueIndex:idx_volcengine_tts_voice;size:191;not null"`
	CreatedAt   int64  `json:"created_at"`
	ActivatedAt int64  `json:"activated_at"` // 0 means the slot fee has not been charged yet.
}

func (VolcengineTTSVoice) TableName() string {
	return "volcengine_tts_voices"
}

// EnsureVolcengineTTSVoice records a voice created through the gateway. It is
// idempotent so retries and duplicate registrations are safe.
func EnsureVolcengineTTSVoice(channelId int, speakerId string) error {
	speakerId = strings.TrimSpace(speakerId)
	if channelId <= 0 || speakerId == "" {
		return nil
	}
	return DB.Clauses(clause.OnConflict{DoNothing: true}).Create(&VolcengineTTSVoice{
		ChannelId: channelId,
		SpeakerId: speakerId,
		CreatedAt: common.GetTimestamp(),
	}).Error
}

// ClaimVolcengineTTSVoiceActivation atomically claims the one-time slot fee for
// a voice. It returns the claim timestamp when this request won the claim, so a
// failed synthesis can release exactly this claim.
func ClaimVolcengineTTSVoiceActivation(channelId int, speakerId string) (int64, bool, error) {
	speakerId = strings.TrimSpace(speakerId)
	if channelId <= 0 || speakerId == "" {
		return 0, false, nil
	}
	claimAt := time.Now().UnixNano()
	result := DB.Model(&VolcengineTTSVoice{}).
		Where("channel_id = ? AND speaker_id = ? AND activated_at = 0", channelId, speakerId).
		Update("activated_at", claimAt)
	if result.Error != nil {
		return 0, false, result.Error
	}
	return claimAt, result.RowsAffected == 1, nil
}

// ReleaseVolcengineTTSVoiceActivation returns a claimed voice to the
// unactivated state after the synthesis that claimed it failed, so the next
// successful synthesis charges the slot fee.
func ReleaseVolcengineTTSVoiceActivation(channelId int, speakerId string, claimAt int64) error {
	speakerId = strings.TrimSpace(speakerId)
	if channelId <= 0 || speakerId == "" || claimAt <= 0 {
		return nil
	}
	return DB.Model(&VolcengineTTSVoice{}).
		Where("channel_id = ? AND speaker_id = ? AND activated_at = ?", channelId, speakerId, claimAt).
		Update("activated_at", 0).Error
}
