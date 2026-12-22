package controller

import (
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

func volcenginePrivateAssetChannel(c *gin.Context) (int, bool) {
	channelID, err := strconv.Atoi(c.Param("id"))
	if err != nil || channelID <= 0 {
		common.ApiErrorT(c, "Channel does not exist")
		return 0, false
	}
	channel, err := model.GetChannelById(channelID, false)
	if err != nil {
		common.ApiErrorT(c, "Channel does not exist")
		return 0, false
	}
	if channel.Type != constant.ChannelTypeVolcEngine && channel.Type != constant.ChannelTypeDoubaoVideo {
		common.ApiErrorT(c, "This channel does not support Volcengine private assets")
		return 0, false
	}
	return channelID, true
}

// The route accepts either the local numeric ID returned as id or Ark's
// upstream asset ID returned as asset_id.
func volcenginePrivateAssetID(c *gin.Context) (string, bool) {
	assetID := c.Param("asset_id")
	if assetID == "" {
		common.ApiErrorT(c, "Invalid asset ID")
		return "", false
	}
	return assetID, true
}

// CreateVolcenginePrivateAsset submits a public URL to Ark's asynchronous
// CreateAsset API and stores the returned asset ID locally.
func CreateVolcenginePrivateAsset(c *gin.Context) {
	channelID, ok := volcenginePrivateAssetChannel(c)
	if !ok {
		return
	}
	var request service.VolcenginePrivateAssetCreateRequest
	if err := common.DecodeJson(c.Request.Body, &request); err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	asset, err := service.CreateVolcenginePrivateAsset(c.Request.Context(), channelID, request)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, asset)
}

// GetVolcenginePrivateAsset refreshes the asset status from Ark. Callers should
// repeat this request while the returned status is processing.
func GetVolcenginePrivateAsset(c *gin.Context) {
	channelID, ok := volcenginePrivateAssetChannel(c)
	if !ok {
		return
	}
	assetID, ok := volcenginePrivateAssetID(c)
	if !ok {
		return
	}
	asset, err := service.GetVolcenginePrivateAsset(c.Request.Context(), channelID, assetID)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, asset)
}

// DeleteVolcenginePrivateAsset deletes the upstream asset. Repeating a delete
// after a successful deletion is idempotent and returns the deleted record.
func DeleteVolcenginePrivateAsset(c *gin.Context) {
	channelID, ok := volcenginePrivateAssetChannel(c)
	if !ok {
		return
	}
	assetID, ok := volcenginePrivateAssetID(c)
	if !ok {
		return
	}
	asset, err := service.DeleteVolcenginePrivateAsset(c.Request.Context(), channelID, assetID)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	common.ApiSuccess(c, asset)
}
