package model

import "github.com/QuantumNous/new-api/common"

type VolcenginePrivateAssetStatus string

const (
	VolcenginePrivateAssetStatusProcessing   VolcenginePrivateAssetStatus = "processing"
	VolcenginePrivateAssetStatusActive       VolcenginePrivateAssetStatus = "active"
	VolcenginePrivateAssetStatusFailed       VolcenginePrivateAssetStatus = "failed"
	VolcenginePrivateAssetStatusDeleting     VolcenginePrivateAssetStatus = "deleting"
	VolcenginePrivateAssetStatusDeleted      VolcenginePrivateAssetStatus = "deleted"
	VolcenginePrivateAssetStatusDeleteFailed VolcenginePrivateAssetStatus = "delete_failed"
)

type VolcenginePrivateAssetSourceMode string

const (
	VolcenginePrivateAssetSourceModeURL VolcenginePrivateAssetSourceMode = "url"
	VolcenginePrivateAssetSourceModeTOS VolcenginePrivateAssetSourceMode = "tos"
	VolcenginePrivateAssetSourceModeS3  VolcenginePrivateAssetSourceMode = "s3"
)

// VolcenginePrivateAsset tracks the local ownership of a Volcano Ark asset.
// SourceMode and SourceRef preserve the internal source abstraction. Empty
// SourceMode on an older row means URL. SourceURL is retained in sanitized form
// (query parameters stripped, cleared upon deletion) for operational diagnosis
// and is never serialized.
type VolcenginePrivateAsset struct {
	ID           int64                            `json:"id" gorm:"primaryKey"`
	ChannelID    int                              `json:"channel_id" gorm:"index;not null"`
	AssetID      string                           `json:"asset_id" gorm:"uniqueIndex;size:191;not null"`
	AssetType    string                           `json:"asset_type" gorm:"size:16;not null"`
	Name         string                           `json:"name,omitempty" gorm:"size:191"`
	SourceMode   VolcenginePrivateAssetSourceMode `json:"-" gorm:"size:16;index"`
	SourceRef    string                           `json:"-" gorm:"type:text"`
	ProjectName  string                           `json:"project_name" gorm:"size:191;not null"`
	GroupID      string                           `json:"group_id" gorm:"size:191;not null"`
	Status       VolcenginePrivateAssetStatus     `json:"status" gorm:"size:32;index;not null"`
	ErrorCode    string                           `json:"error_code,omitempty" gorm:"size:191"`
	ErrorMessage string                           `json:"error_message,omitempty" gorm:"type:text"`
	SourceURL    string                           `json:"-" gorm:"type:text;not null"`
	CreatedAt    int64                            `json:"created_at" gorm:"index"`
	UpdatedAt    int64                            `json:"updated_at"`
	DeletedAt    int64                            `json:"deleted_at,omitempty" gorm:"index"`
}

func (VolcenginePrivateAsset) TableName() string {
	return "volcengine_private_assets"
}

func (asset *VolcenginePrivateAsset) AssetURI() string {
	if asset == nil || asset.AssetID == "" {
		return ""
	}
	return "asset://" + asset.AssetID
}

func (asset *VolcenginePrivateAsset) TouchUpdatedAt() {
	if asset != nil {
		asset.UpdatedAt = common.GetTimestamp()
	}
}
