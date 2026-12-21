package relay

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	hosttypes "github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/samber/lo"
	"github.com/shopspring/decimal"
)

// PrepareRequestBilling estimates and reserves one request's charge. Transports
// provide the current request body through BodyStorage or BillingRequestInput;
// channel retries retain the resulting billing session and pricing snapshot.
func PrepareRequestBilling(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	meta := &types.TokenCountMeta{TokenType: types.TokenTypeTokenizer}
	if info.Request != nil && constant.CountToken {
		meta = info.Request.GetTokenCountMeta()
	} else {
		// Avoid building CombineText when only the pricing quantities are needed.
		switch request := info.Request.(type) {
		case *dto.GeneralOpenAIRequest:
			meta.MaxTokens = int(max(lo.FromPtr(request.MaxTokens), lo.FromPtr(request.MaxCompletionTokens)))
		case *dto.OpenAIResponsesRequest:
			meta.MaxTokens = int(lo.FromPtr(request.MaxOutputTokens))
		case *dto.ClaudeRequest:
			meta.MaxTokens = int(lo.FromPtr(request.MaxTokens))
		case *dto.ImageRequest:
			meta = request.GetTokenCountMeta()
		}
	}

	tokens, err := service.EstimateRequestToken(c, meta, info)
	if err != nil {
		if service.IsMediaInputError(err) {
			return types.NewError(err, types.ErrorCodeCountTokenFailed, types.ErrOptionWithStatusCode(http.StatusBadRequest), types.ErrOptionWithSkipRetry())
		}
		return types.NewError(err, types.ErrorCodeCountTokenFailed)
	}
	if info.RelayMode == relayconstant.RelayModeAudioSpeechNative ||
		info.RelayMode == relayconstant.RelayModeVolcTT3VoiceClone {
		// Validation already computed the vendor's billable characters; reuse
		// that quantity so pre-consume stays exact even when CountToken is off.
		// Voice cloning bills its demo text, not the cloned audio.
		if request, ok := info.Request.(*dto.AudioRequest); ok {
			tokens = request.NativeBillingChars
		}
	}
	info.SetEstimatePromptTokens(tokens)

	priceData, err := helper.ModelPriceHelper(c, info, tokens, meta)
	if err != nil {
		return types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
	}
	if apiErr := enforceVolcengineTTS3Pricing(info, priceData); apiErr != nil {
		return apiErr
	}
	if info.RelayMode == relayconstant.RelayModeAudioSpeechNative {
		claimVolcengineVoiceSlot(c, info, &priceData)
	}
	if priceData.FreeModel && info.VolcengineVoiceSlotQuota == 0 {
		logger.LogInfo(c, common.LogText("model %s is free, skipping pre-consume", info.OriginModelName))
		return nil
	}
	apiErr := service.PreConsumeBilling(c, priceData.QuotaToPreConsume, info)
	if apiErr != nil && info.VolcengineVoiceSlotClaimAt > 0 {
		releaseVolcengineVoiceSlot(info)
	}
	return apiErr
}

// RefundFailedRequestBilling applies the common final-failure policy after all
// eligible attempts have ended. A settled BillingSession never refunds again.
func RefundFailedRequestBilling(c *gin.Context, info *relaycommon.RelayInfo, apiErr *types.NewAPIError) *types.NewAPIError {
	if apiErr == nil {
		return nil
	}
	// The failed synthesis did not consume the voice slot, so release the claim
	// and let the next successful synthesis charge the one-time fee.
	releaseVolcengineVoiceSlot(info)
	apiErr = service.NormalizeViolationFeeError(apiErr)
	if info.Billing != nil {
		info.Billing.Refund(c)
	}
	service.ChargeViolationFeeIfNeeded(c, info, apiErr)
	return apiErr
}

// enforceVolcengineTTS3Pricing pins each native endpoint to the vendor's billing
// shape: synthesis and voice cloning bill per character, while voice query and
// voice design are free. A misconfigured price is rejected before pre-consume.
func enforceVolcengineTTS3Pricing(info *relaycommon.RelayInfo, priceData hosttypes.PriceData) *types.NewAPIError {
	switch info.RelayMode {
	case relayconstant.RelayModeAudioSpeechNative, relayconstant.RelayModeVolcTT3VoiceClone:
		perCharacter := !priceData.UsePrice
		if snapshot := info.TieredBillingSnapshot; snapshot != nil {
			perCharacter = snapshot.EstimatedBillingUnit != billingexpr.BillingUnitRequest
		}
		if !priceData.FreeModel && !perCharacter {
			return types.NewError(
				fmt.Errorf("%s must use per-character pricing", info.GetBillingModelName()),
				types.ErrorCodeModelPriceError,
				types.ErrOptionWithStatusCode(http.StatusBadRequest),
				types.ErrOptionWithSkipRetry(),
			)
		}
	case relayconstant.RelayModeVolcTT3VoiceQuery, relayconstant.RelayModeVolcTT3VoiceDesign:
		requestPriced := priceData.UsePrice
		if snapshot := info.TieredBillingSnapshot; snapshot != nil {
			requestPriced = snapshot.EstimatedBillingUnit == billingexpr.BillingUnitRequest
		}
		if !priceData.FreeModel && (!requestPriced || priceData.QuotaToPreConsume != 0) {
			return types.NewError(
				fmt.Errorf("%s must use free per-request pricing (fixed(0))", info.GetBillingModelName()),
				types.ErrorCodeModelPriceError,
				types.ErrOptionWithStatusCode(http.StatusBadRequest),
				types.ErrOptionWithSkipRetry(),
			)
		}
	}
	return nil
}

// claimVolcengineVoiceSlot reserves the vendor's one-time post-paid voice-slot
// fee on the first synthesis with a voice created through the gateway.
func claimVolcengineVoiceSlot(c *gin.Context, info *relaycommon.RelayInfo, priceData *hosttypes.PriceData) {
	request, ok := info.Request.(*dto.AudioRequest)
	if !ok || request == nil || strings.TrimSpace(request.VoiceID) == "" {
		return
	}
	// ChannelMeta is initialized later by the adaptor helper; the distributor
	// already placed the selected channel id on the request context.
	channelId := common.GetContextKeyInt(c, constant.ContextKeyChannelId)
	if channelId <= 0 {
		return
	}
	claimAt, claimed, err := model.ClaimVolcengineTTSVoiceActivation(channelId, request.VoiceID)
	if err != nil {
		logger.LogError(c, common.LogText("failed to claim volcengine voice slot fee for %s: %v", request.VoiceID, err))
		return
	}
	if !claimed {
		return
	}
	surcharge, clamp := common.QuotaFromDecimalChecked(
		decimal.NewFromFloat(relaycommon.VolcengineTTS3VoiceSlotPrice).
			Mul(decimal.NewFromFloat(priceData.GroupRatioInfo.GroupRatio)).
			Mul(decimal.NewFromFloat(common.QuotaPerUnit)),
	)
	noteVolcengineQuotaClamp(info, clamp)
	total, clamp := common.QuotaFromDecimalChecked(
		decimal.NewFromInt(int64(priceData.QuotaToPreConsume)).Add(decimal.NewFromInt(int64(surcharge))),
	)
	noteVolcengineQuotaClamp(info, clamp)
	priceData.QuotaToPreConsume = total
	info.VolcengineVoiceSlotQuota = surcharge
	info.VolcengineVoiceSlotClaimAt = claimAt
	info.VolcengineVoiceSlotSpeakerId = request.VoiceID
	info.VolcengineVoiceSlotChannelId = channelId
}

func releaseVolcengineVoiceSlot(info *relaycommon.RelayInfo) {
	if info == nil || info.VolcengineVoiceSlotClaimAt <= 0 {
		return
	}
	if err := model.ReleaseVolcengineTTSVoiceActivation(info.VolcengineVoiceSlotChannelId, info.VolcengineVoiceSlotSpeakerId, info.VolcengineVoiceSlotClaimAt); err != nil {
		common.SysError(common.LogText("failed to release volcengine voice slot claim for %s: %v", info.VolcengineVoiceSlotSpeakerId, err.Error()))
	}
	info.VolcengineVoiceSlotClaimAt = 0
	info.VolcengineVoiceSlotQuota = 0
	info.VolcengineVoiceSlotSpeakerId = ""
	info.VolcengineVoiceSlotChannelId = 0
}

func noteVolcengineQuotaClamp(info *relaycommon.RelayInfo, clamp *common.QuotaClamp) {
	if clamp == nil || info == nil {
		return
	}
	if info.QuotaClamp == nil {
		info.QuotaClamp = clamp
	}
}

// WaiveEmptyStreamFailure turns a stream the upstream ended without a single
// event into a failed attempt when the channel does not charge such failures,
// so the reserved quota is refunded and the attempt is logged as an error.
// The error carries what the upstream sent instead, if anything. With the
// switch off the stream settles on the estimate as before. When the handler
// already ended the client's stream with its own final chunk, another
// channel's answer would arrive after that end, so the attempt is not
// retried.
func WaiveEmptyStreamFailure(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if !info.ChannelSetting.NoChargeEmptyFailure || !info.StreamStatus.EndedWithoutEvent() {
		return nil
	}
	message := i18n.T(c, i18n.MsgRelayUpstreamNoOutput)
	if text := info.StreamStatus.NonEventText(); text != "" {
		detail := text
		var errResponse dto.GeneralErrorResponse
		if common.UnmarshalJsonStr(text, &errResponse) == nil {
			if msg := errResponse.ToMessage(); msg != "" {
				detail = msg
			}
		}
		message += ": " + detail
	}
	var options []types.NewAPIErrorOptions
	if info.StreamStatus.WroteAfterNoEvent(c.Writer.Size()) {
		options = append(options, types.ErrOptionWithSkipRetry())
	}
	return types.NewErrorWithStatusCode(errors.New(message), types.ErrorCodeEmptyResponse, http.StatusBadGateway, options...)
}
