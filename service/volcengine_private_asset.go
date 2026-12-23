package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"gorm.io/gorm"
)

const (
	volcenginePrivateAssetMaxURLLength         = 4096
	volcenginePrivateAssetMaxNameLength        = 64
	volcenginePrivateAssetMaxResponse          = 4 << 20
	volcenginePrivateAssetHTTPTimeout          = 60 * time.Second
	volcenginePrivateAssetRollbackTimeout      = 15 * time.Second
	volcenginePrivateAssetDeletingLeaseSeconds = int64(65)
	volcengineDoubaoTaskPluginKey              = "doubao"
)

// ChannelSupportsVolcenginePrivateAssets reports whether a channel serves
// Volcengine/BytePlus Ark models that can reference Volcengine private assets.
func ChannelSupportsVolcenginePrivateAssets(channel *model.Channel) bool {
	if channel == nil {
		return false
	}
	if channel.Type == constant.ChannelTypeVolcEngine || channel.Type == constant.ChannelTypeDoubaoVideo {
		return true
	}
	return channel.Type == constant.ChannelTypeTaskPlugin && channel.GetSetting().BindsTaskPlugin(volcengineDoubaoTaskPluginKey)
}

type VolcenginePrivateAssetCreateRequest struct {
	URL       string `json:"url"`
	AssetType string `json:"asset_type"`
	Name      string `json:"name,omitempty"`
}

// VolcenginePrivateAssetSource is the internal source contract for private
// asset submission. The public API currently constructs only URL sources. TOS
// and S3 callers must provide a resolved public URL until their resolvers are
// introduced.
type VolcenginePrivateAssetSource struct {
	Mode      model.VolcenginePrivateAssetSourceMode
	Reference string
	URL       string
}

type VolcenginePrivateAssetView struct {
	ID           int64                              `json:"id"`
	ChannelID    int                                `json:"channel_id"`
	AssetID      string                             `json:"asset_id"`
	AssetURI     string                             `json:"asset_uri"`
	AssetType    string                             `json:"asset_type"`
	Name         string                             `json:"name,omitempty"`
	Status       model.VolcenginePrivateAssetStatus `json:"status"`
	ErrorCode    string                             `json:"error_code,omitempty"`
	ErrorMessage string                             `json:"error_message,omitempty"`
	CreatedAt    int64                              `json:"created_at"`
	UpdatedAt    int64                              `json:"updated_at"`
	DeletedAt    int64                              `json:"deleted_at,omitempty"`
}

func volcenginePrivateAssetView(asset *model.VolcenginePrivateAsset) VolcenginePrivateAssetView {
	return VolcenginePrivateAssetView{
		ID:           asset.ID,
		ChannelID:    asset.ChannelID,
		AssetID:      asset.AssetID,
		AssetURI:     asset.AssetURI(),
		AssetType:    strings.ToLower(asset.AssetType),
		Name:         asset.Name,
		Status:       asset.Status,
		ErrorCode:    asset.ErrorCode,
		ErrorMessage: common.PublicErrorText(asset.ErrorMessage),
		CreatedAt:    asset.CreatedAt,
		UpdatedAt:    asset.UpdatedAt,
		DeletedAt:    asset.DeletedAt,
	}
}

type volcengineAssetAPIError struct {
	Action     string
	HTTPStatus int
	Code       string
	Message    string
	RequestID  string
}

func (e *volcengineAssetAPIError) Error() string {
	detail := strings.TrimSpace(strings.Trim(e.Code+": "+e.Message, ": "))
	if detail == "" {
		detail = "upstream returned an invalid error response"
	}
	if e.HTTPStatus != 0 && (e.HTTPStatus < http.StatusOK || e.HTTPStatus >= http.StatusMultipleChoices) {
		return fmt.Sprintf("%s failed with HTTP %d: %s", e.Action, e.HTTPStatus, detail)
	}
	return fmt.Sprintf("%s failed: %s", e.Action, detail)
}

func (e *volcengineAssetAPIError) isNotFound() bool {
	if e == nil {
		return false
	}
	if e.HTTPStatus == http.StatusNotFound {
		return true
	}
	code := strings.ToLower(strings.TrimSpace(e.Code))
	return code == "notfound" || code == "resourcenotfound" || strings.HasSuffix(code, ".notfound")
}

func isVolcengineAssetNotFoundError(err error) bool {
	var apiErr *volcengineAssetAPIError
	return errors.As(err, &apiErr) && apiErr.isNotFound()
}

type volcenginePrivateAssetClient struct {
	config     system_setting.VolcengineAssetConfig
	httpClient *http.Client
	now        func() time.Time
}

var newVolcenginePrivateAssetClient = defaultNewVolcenginePrivateAssetClient

func defaultNewVolcenginePrivateAssetClient(ctx context.Context, channelID int, config system_setting.VolcengineAssetConfig) (*volcenginePrivateAssetClient, error) {
	var baseClient *http.Client
	if channelID > 0 && model.DB != nil {
		if channel, err := model.GetChannelById(channelID, false); err == nil && channel != nil {
			channelSetting := channel.GetSetting()
			if proxy := strings.TrimSpace(channelSetting.Proxy); proxy != "" {
				proxyClient, proxyErr := GetHttpClientWithProxySettings(proxy, channelSetting)
				if proxyErr != nil {
					logger.LogError(ctx, fmt.Sprintf("Failed to create proxy HTTP client for Volcengine asset channel %d: %v", channelID, proxyErr))
					return nil, common.NewMessage("Failed to initialize Volcengine asset client")
				}
				baseClient = proxyClient
			}
		}
	}
	return NewVolcenginePrivateAssetClient(config, baseClient)
}

func NewVolcenginePrivateAssetClient(config system_setting.VolcengineAssetConfig, httpClient *http.Client) (*volcenginePrivateAssetClient, error) {
	if err := system_setting.ValidateVolcengineAssetConfig(config); err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = GetHttpClient()
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	clonedClient := *httpClient
	if clonedClient.Timeout == 0 {
		clonedClient.Timeout = volcenginePrivateAssetHTTPTimeout
	}
	clonedClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &volcenginePrivateAssetClient{
		config:     config,
		httpClient: &clonedClient,
		now:        time.Now,
	}, nil
}

func (client *volcenginePrivateAssetClient) Create(ctx context.Context, request VolcenginePrivateAssetCreateRequest) (string, error) {
	payload := struct {
		GroupID     string `json:"GroupId"`
		URL         string `json:"URL"`
		Name        string `json:"Name,omitempty"`
		AssetType   string `json:"AssetType"`
		ProjectName string `json:"ProjectName"`
	}{
		GroupID:     client.config.GroupID,
		URL:         request.URL,
		Name:        request.Name,
		AssetType:   request.AssetType,
		ProjectName: client.config.ProjectName,
	}
	body, err := client.do(ctx, "CreateAsset", payload)
	if err != nil {
		return "", err
	}
	var response struct {
		ID     string `json:"Id"`
		Result struct {
			ID string `json:"Id"`
		} `json:"Result"`
	}
	if err = common.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("decode CreateAsset response: %w", err)
	}
	if response.ID == "" {
		response.ID = response.Result.ID
	}
	if response.ID == "" {
		return "", errors.New("CreateAsset response did not include an asset ID")
	}
	return response.ID, nil
}

type volcenginePrivateAssetInfo struct {
	ID          string `json:"Id"`
	AssetType   string `json:"AssetType"`
	Name        string `json:"Name"`
	ProjectName string `json:"ProjectName"`
	GroupID     string `json:"GroupId"`
	Status      string `json:"Status"`
	Error       *struct {
		Code    string `json:"Code"`
		Message string `json:"Message"`
	} `json:"Error,omitempty"`
}

func (client *volcenginePrivateAssetClient) resolveProjectName(projectName string) string {
	projectName = strings.TrimSpace(projectName)
	if projectName != "" {
		return projectName
	}
	return client.config.ProjectName
}

func (client *volcenginePrivateAssetClient) Get(ctx context.Context, assetID, projectName string) (volcenginePrivateAssetInfo, error) {
	payload := struct {
		ID          string `json:"Id"`
		ProjectName string `json:"ProjectName"`
	}{ID: assetID, ProjectName: client.resolveProjectName(projectName)}
	body, err := client.do(ctx, "GetAsset", payload)
	if err != nil {
		return volcenginePrivateAssetInfo{}, err
	}
	var response struct {
		volcenginePrivateAssetInfo
		Result *volcenginePrivateAssetInfo `json:"Result"`
	}
	if err = common.Unmarshal(body, &response); err != nil {
		return volcenginePrivateAssetInfo{}, fmt.Errorf("decode GetAsset response: %w", err)
	}
	if response.Result != nil {
		return *response.Result, nil
	}
	return response.volcenginePrivateAssetInfo, nil
}

func (client *volcenginePrivateAssetClient) Delete(ctx context.Context, assetID, projectName string) error {
	payload := struct {
		ID          string `json:"Id"`
		ProjectName string `json:"ProjectName"`
	}{ID: assetID, ProjectName: client.resolveProjectName(projectName)}
	_, err := client.do(ctx, "DeleteAsset", payload)
	return err
}

func mapVolcenginePrivateAssetStatus(status string) (model.VolcenginePrivateAssetStatus, error) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "processing":
		return model.VolcenginePrivateAssetStatusProcessing, nil
	case "active":
		return model.VolcenginePrivateAssetStatusActive, nil
	case "failed":
		return model.VolcenginePrivateAssetStatusFailed, nil
	default:
		return "", fmt.Errorf("unknown Volcengine asset status %q", status)
	}
}

func (client *volcenginePrivateAssetClient) do(ctx context.Context, action string, payload any) ([]byte, error) {
	body, err := common.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode %s request: %w", action, err)
	}
	endpoint, err := url.Parse(strings.TrimRight(client.config.Endpoint, "/"))
	if err != nil {
		return nil, fmt.Errorf("parse Volcengine asset endpoint: %w", err)
	}
	query := endpoint.Query()
	query.Set("Action", action)
	query.Set("Version", "2024-01-01")
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build %s request: %w", action, err)
	}
	request.Header.Set("Content-Type", "application/json")
	if err := signVolcengineAssetRequest(request, body, client.config, client.now()); err != nil {
		return nil, err
	}
	response, err := client.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("call %s: %w", action, err)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(response.Body, volcenginePrivateAssetMaxResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read %s response: %w", action, err)
	}
	if len(responseBody) > volcenginePrivateAssetMaxResponse {
		return nil, fmt.Errorf("%s response exceeds %d bytes", action, volcenginePrivateAssetMaxResponse)
	}
	requestID, parsedErr, unmarshalErr := parseVolcengineAssetEnvelopeError(responseBody)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		apiErr := &volcengineAssetAPIError{
			Action:     action,
			HTTPStatus: response.StatusCode,
			RequestID:  requestID,
		}
		if parsedErr != nil {
			apiErr.Code = parsedErr.Code
			apiErr.Message = parsedErr.Message
		}
		logVolcengineAssetUpstreamError(ctx, apiErr, responseBody)
		return nil, apiErr
	}
	if unmarshalErr != nil {
		return nil, fmt.Errorf("decode %s response: %w", action, unmarshalErr)
	}
	if parsedErr != nil {
		apiErr := &volcengineAssetAPIError{
			Action:     action,
			HTTPStatus: response.StatusCode,
			Code:       parsedErr.Code,
			Message:    parsedErr.Message,
			RequestID:  requestID,
		}
		logVolcengineAssetUpstreamError(ctx, apiErr, responseBody)
		return nil, apiErr
	}
	return responseBody, nil
}

type volcengineAssetErrorDetail struct {
	Code    string `json:"Code"`
	Message string `json:"Message"`
}

func parseVolcengineAssetEnvelopeError(body []byte) (string, *volcengineAssetErrorDetail, error) {
	var envelope struct {
		ResponseMetadata struct {
			RequestID string                      `json:"RequestId"`
			Error     *volcengineAssetErrorDetail `json:"Error,omitempty"`
		} `json:"ResponseMetadata"`
		Error *volcengineAssetErrorDetail `json:"Error,omitempty"`
	}
	if err := common.Unmarshal(body, &envelope); err != nil {
		return "", nil, err
	}
	if envelope.ResponseMetadata.Error != nil {
		return envelope.ResponseMetadata.RequestID, envelope.ResponseMetadata.Error, nil
	}
	if envelope.Error != nil {
		return envelope.ResponseMetadata.RequestID, envelope.Error, nil
	}
	return envelope.ResponseMetadata.RequestID, nil, nil
}

func logVolcengineAssetUpstreamError(ctx context.Context, apiErr *volcengineAssetAPIError, rawBody []byte) {
	if apiErr.Code != "" || apiErr.Message != "" {
		logger.LogWarn(ctx, fmt.Sprintf("Volcengine %s failed (http=%d request_id=%s code=%s): %s",
			apiErr.Action, apiErr.HTTPStatus, apiErr.RequestID, apiErr.Code, apiErr.Message))
		return
	}
	snippet := strings.TrimSpace(string(rawBody))
	if len(snippet) > 256 {
		snippet = snippet[:256]
	}
	logger.LogWarn(ctx, fmt.Sprintf("Volcengine %s failed with unrecognized response (http=%d request_id=%s): %s",
		apiErr.Action, apiErr.HTTPStatus, apiErr.RequestID, snippet))
}

func volcengineHMACSHA256(key []byte, value string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(value))
	return mac.Sum(nil)
}

func signVolcengineAssetRequest(request *http.Request, body []byte, config system_setting.VolcengineAssetConfig, now time.Time) error {
	if request == nil || request.URL == nil {
		return errors.New("Volcengine asset request is invalid")
	}
	xDate := now.UTC().Format("20060102T150405Z")
	shortDate := now.UTC().Format("20060102")
	payloadHash := sha256.Sum256(body)
	hexPayloadHash := hex.EncodeToString(payloadHash[:])
	host := request.URL.Host
	request.Host = host
	request.Header.Set("X-Date", xDate)
	request.Header.Set("X-Content-Sha256", hexPayloadHash)

	headers := map[string]string{
		"content-type":     strings.TrimSpace(request.Header.Get("Content-Type")),
		"host":             host,
		"x-content-sha256": hexPayloadHash,
		"x-date":           xDate,
	}
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var canonicalHeaders strings.Builder
	for _, key := range keys {
		canonicalHeaders.WriteString(key)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(headers[key])
		canonicalHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")
	requestPath := request.URL.EscapedPath()
	if requestPath == "" {
		requestPath = "/"
	}
	canonicalQuery := strings.ReplaceAll(request.URL.Query().Encode(), "+", "%20")
	canonicalRequest := strings.Join([]string{
		request.Method,
		requestPath,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		hexPayloadHash,
	}, "\n")
	canonicalHash := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/%s/request", shortDate, config.Region, config.Service)
	stringToSign := fmt.Sprintf("HMAC-SHA256\n%s\n%s\n%s", xDate, scope, hex.EncodeToString(canonicalHash[:]))
	signingKey := volcengineHMACSHA256([]byte(config.SecretKey), shortDate)
	signingKey = volcengineHMACSHA256(signingKey, config.Region)
	signingKey = volcengineHMACSHA256(signingKey, config.Service)
	signingKey = volcengineHMACSHA256(signingKey, "request")
	signature := hex.EncodeToString(volcengineHMACSHA256(signingKey, stringToSign))
	request.Header.Set("Authorization", fmt.Sprintf(
		"HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		config.AccessKey, scope, signedHeaders, signature,
	))
	return nil
}

func CreateVolcenginePrivateAsset(ctx context.Context, channelID int, request VolcenginePrivateAssetCreateRequest) (*VolcenginePrivateAssetView, error) {
	request, err := normalizeVolcenginePrivateAssetCreateRequest(request)
	if err != nil {
		return nil, err
	}
	return CreateVolcenginePrivateAssetFromSource(ctx, channelID, VolcenginePrivateAssetSource{
		Mode:      model.VolcenginePrivateAssetSourceModeURL,
		Reference: request.URL,
		URL:       request.URL,
	}, request.AssetType, request.Name)
}

// CreateVolcenginePrivateAssetFromSource keeps source resolution separate from
// the Ark asset lifecycle. This is intentionally internal-facing so a future
// TOS or S3 resolver can supply a public URL without changing the API route.
func CreateVolcenginePrivateAssetFromSource(ctx context.Context, channelID int, source VolcenginePrivateAssetSource, assetType, name string) (*VolcenginePrivateAssetView, error) {
	if channelID <= 0 {
		return nil, common.NewMessage("Channel does not exist")
	}
	source, err := normalizeVolcenginePrivateAssetSource(source)
	if err != nil {
		return nil, err
	}
	assetType, name, err = normalizeVolcenginePrivateAssetMetadata(assetType, name)
	if err != nil {
		return nil, err
	}
	config := system_setting.LoadVolcengineAssetConfig()
	client, err := newVolcenginePrivateAssetClient(ctx, channelID, config)
	if err != nil {
		return nil, err
	}
	assetID, err := client.Create(ctx, VolcenginePrivateAssetCreateRequest{
		URL:       source.URL,
		AssetType: assetType,
		Name:      name,
	})
	if err != nil {
		return nil, err
	}
	persistedURL := sanitizeVolcengineAssetURL(source.URL)
	persistedRef := source.Reference
	if source.Mode == model.VolcenginePrivateAssetSourceModeURL || source.Reference == source.URL {
		persistedRef = persistedURL
	}
	now := common.GetTimestamp()
	asset := &model.VolcenginePrivateAsset{
		ChannelID:   channelID,
		AssetID:     assetID,
		AssetType:   assetType,
		Name:        name,
		SourceMode:  source.Mode,
		SourceRef:   persistedRef,
		ProjectName: config.ProjectName,
		GroupID:     config.GroupID,
		Status:      model.VolcenginePrivateAssetStatusProcessing,
		SourceURL:   persistedURL,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := model.DB.Create(asset).Error; err != nil {
		logger.LogError(ctx, fmt.Sprintf("Failed to save Volcengine asset %s for channel %d: %v", assetID, channelID, err))
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), volcenginePrivateAssetRollbackTimeout)
		defer cancel()
		if cleanupErr := client.Delete(cleanupCtx, assetID, asset.ProjectName); cleanupErr != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to roll back upstream Volcengine asset %s for channel %d after DB save failure: %v", assetID, channelID, cleanupErr))
		}
		return nil, common.NewMessage("Failed to save Volcengine asset")
	}
	view := volcenginePrivateAssetView(asset)
	return &view, nil
}

func GetVolcenginePrivateAsset(ctx context.Context, channelID int, assetIdentifier string) (*VolcenginePrivateAssetView, error) {
	asset, err := loadVolcenginePrivateAsset(ctx, channelID, assetIdentifier)
	if err != nil {
		return nil, err
	}
	if asset.Status == model.VolcenginePrivateAssetStatusDeleted || asset.Status == model.VolcenginePrivateAssetStatusDeleting {
		view := volcenginePrivateAssetView(asset)
		return &view, nil
	}
	config := system_setting.LoadVolcengineAssetConfig()
	client, err := newVolcenginePrivateAssetClient(ctx, channelID, config)
	if err != nil {
		return nil, err
	}
	info, err := client.Get(ctx, asset.AssetID, asset.ProjectName)
	if err != nil {
		return nil, err
	}
	status, err := mapVolcenginePrivateAssetStatus(info.Status)
	if err != nil {
		return nil, err
	}
	nextErrorCode := ""
	nextErrorMessage := ""
	if info.Error != nil {
		nextErrorCode = info.Error.Code
		nextErrorMessage = common.PublicErrorText(info.Error.Message)
	}
	nextName := asset.Name
	if info.Name != "" {
		nextName = info.Name
	}
	if status == asset.Status && nextErrorCode == asset.ErrorCode && nextErrorMessage == asset.ErrorMessage && nextName == asset.Name {
		view := volcenginePrivateAssetView(asset)
		return &view, nil
	}
	updatedAt := common.GetTimestamp()
	result := model.DB.Model(&model.VolcenginePrivateAsset{}).
		Where("id = ? AND status NOT IN (?, ?)",
			asset.ID,
			model.VolcenginePrivateAssetStatusDeleting,
			model.VolcenginePrivateAssetStatusDeleted,
		).
		Updates(map[string]any{
			"status":        status,
			"error_code":    nextErrorCode,
			"error_message": nextErrorMessage,
			"name":          nextName,
			"updated_at":    updatedAt,
		})
	if result.Error != nil {
		logger.LogError(ctx, fmt.Sprintf("Failed to update Volcengine asset %s status: %v", asset.AssetID, result.Error))
		return nil, common.NewMessage("Failed to update Volcengine asset status")
	}
	if result.RowsAffected == 0 {
		latest, reloadErr := loadVolcenginePrivateAssetByID(ctx, channelID, asset.ID)
		if reloadErr != nil {
			return nil, reloadErr
		}
		view := volcenginePrivateAssetView(latest)
		return &view, nil
	}
	asset.Status = status
	asset.ErrorCode = nextErrorCode
	asset.ErrorMessage = nextErrorMessage
	asset.Name = nextName
	asset.UpdatedAt = updatedAt
	view := volcenginePrivateAssetView(asset)
	return &view, nil
}

func DeleteVolcenginePrivateAsset(ctx context.Context, channelID int, assetIdentifier string) (*VolcenginePrivateAssetView, error) {
	asset, err := loadVolcenginePrivateAsset(ctx, channelID, assetIdentifier)
	if err != nil {
		return nil, err
	}
	if asset.Status == model.VolcenginePrivateAssetStatusDeleted {
		view := volcenginePrivateAssetView(asset)
		return &view, nil
	}
	config := system_setting.LoadVolcengineAssetConfig()
	client, err := newVolcenginePrivateAssetClient(ctx, channelID, config)
	if err != nil {
		return nil, err
	}
	deletingAt := common.GetTimestamp()
	staleBefore := deletingAt - volcenginePrivateAssetDeletingLeaseSeconds
	claim := model.DB.Model(&model.VolcenginePrivateAsset{}).
		Where("id = ? AND (status NOT IN (?, ?) OR (status = ? AND updated_at <= ?))",
			asset.ID,
			model.VolcenginePrivateAssetStatusDeleting,
			model.VolcenginePrivateAssetStatusDeleted,
			model.VolcenginePrivateAssetStatusDeleting,
			staleBefore,
		).
		Updates(map[string]any{
			"status":     model.VolcenginePrivateAssetStatusDeleting,
			"updated_at": deletingAt,
		})
	if claim.Error != nil {
		logger.LogError(ctx, fmt.Sprintf("Failed to mark Volcengine asset %s deleting: %v", asset.AssetID, claim.Error))
		return nil, common.NewMessage("Failed to update Volcengine asset status")
	}
	if claim.RowsAffected == 0 {
		latest, reloadErr := loadVolcenginePrivateAssetByID(ctx, channelID, asset.ID)
		if reloadErr != nil {
			return nil, reloadErr
		}
		if latest.Status == model.VolcenginePrivateAssetStatusDeleted {
			view := volcenginePrivateAssetView(latest)
			return &view, nil
		}
		return nil, common.NewMessage("Volcengine asset deletion is already in progress")
	}
	if err := client.Delete(ctx, asset.AssetID, asset.ProjectName); err != nil && !isVolcengineAssetNotFoundError(err) {
		errCode := ""
		var apiErr *volcengineAssetAPIError
		if errors.As(err, &apiErr) {
			errCode = apiErr.Code
		}
		publicMessage := common.PublicErrorText(err.Error())
		failedAt := common.GetTimestamp()
		if updateErr := model.DB.Model(&model.VolcenginePrivateAsset{}).
			Where("id = ? AND status = ?", asset.ID, model.VolcenginePrivateAssetStatusDeleting).
			Updates(map[string]any{
				"status":        model.VolcenginePrivateAssetStatusDeleteFailed,
				"error_code":    errCode,
				"error_message": publicMessage,
				"updated_at":    failedAt,
			}).Error; updateErr != nil {
			logger.LogError(ctx, fmt.Sprintf("Failed to record delete_failed for Volcengine asset %s: %v", asset.AssetID, updateErr))
		}
		return nil, err
	}
	deletedAt := common.GetTimestamp()
	if err := model.DB.Model(&model.VolcenginePrivateAsset{}).
		Where("id = ? AND status != ?", asset.ID, model.VolcenginePrivateAssetStatusDeleted).
		Updates(map[string]any{
			"status":        model.VolcenginePrivateAssetStatusDeleted,
			"error_code":    "",
			"error_message": "",
			"source_url":    "",
			"source_ref":    "",
			"deleted_at":    deletedAt,
			"updated_at":    deletedAt,
		}).Error; err != nil {
		logger.LogError(ctx, fmt.Sprintf("Failed to mark Volcengine asset %s deleted: %v", asset.AssetID, err))
		return nil, common.NewMessage("Failed to update Volcengine asset status")
	}
	asset.Status = model.VolcenginePrivateAssetStatusDeleted
	asset.ErrorCode = ""
	asset.ErrorMessage = ""
	asset.SourceURL = ""
	asset.SourceRef = ""
	asset.DeletedAt = deletedAt
	asset.UpdatedAt = deletedAt
	view := volcenginePrivateAssetView(asset)
	return &view, nil
}

func loadVolcenginePrivateAsset(ctx context.Context, channelID int, assetIdentifier string) (*model.VolcenginePrivateAsset, error) {
	assetIdentifier = strings.TrimSpace(assetIdentifier)
	assetIdentifier = strings.TrimPrefix(assetIdentifier, "asset://")
	if channelID <= 0 || assetIdentifier == "" || len(assetIdentifier) > 191 || strings.IndexFunc(assetIdentifier, unicode.IsControl) >= 0 {
		return nil, common.NewMessage("Invalid asset ID")
	}
	asset := &model.VolcenginePrivateAsset{}
	query := model.DB.Where("channel_id = ?", channelID)
	if localID, parseErr := strconv.ParseInt(assetIdentifier, 10, 64); parseErr == nil && localID > 0 {
		query = query.Where("id = ? OR asset_id = ?", localID, assetIdentifier)
	} else {
		query = query.Where("asset_id = ?", assetIdentifier)
	}
	if err := query.First(asset).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, common.NewMessage("Volcengine asset does not exist")
		}
		logger.LogError(ctx, fmt.Sprintf("Failed to load Volcengine asset %q for channel %d: %v", assetIdentifier, channelID, err))
		return nil, common.NewMessage("Failed to load Volcengine asset")
	}
	return asset, nil
}

func loadVolcenginePrivateAssetByID(ctx context.Context, channelID int, id int64) (*model.VolcenginePrivateAsset, error) {
	asset := &model.VolcenginePrivateAsset{}
	if err := model.DB.Where("channel_id = ? AND id = ?", channelID, id).First(asset).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, common.NewMessage("Volcengine asset does not exist")
		}
		logger.LogError(ctx, fmt.Sprintf("Failed to reload Volcengine asset %d for channel %d: %v", id, channelID, err))
		return nil, common.NewMessage("Failed to load Volcengine asset")
	}
	return asset, nil
}

func sanitizeVolcengineAssetURL(rawURL string) string {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed == nil {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return parsed.String()
}

func normalizeVolcenginePrivateAssetCreateRequest(request VolcenginePrivateAssetCreateRequest) (VolcenginePrivateAssetCreateRequest, error) {
	request.URL = strings.TrimSpace(request.URL)
	var err error
	if _, err = normalizeVolcenginePrivateAssetSource(VolcenginePrivateAssetSource{
		Mode:      model.VolcenginePrivateAssetSourceModeURL,
		Reference: request.URL,
		URL:       request.URL,
	}); err != nil {
		return request, err
	}
	request.AssetType, request.Name, err = normalizeVolcenginePrivateAssetMetadata(request.AssetType, request.Name)
	if err != nil {
		return request, err
	}
	return request, nil
}

func normalizeVolcenginePrivateAssetSource(source VolcenginePrivateAssetSource) (VolcenginePrivateAssetSource, error) {
	source.Mode = model.VolcenginePrivateAssetSourceMode(strings.ToLower(strings.TrimSpace(string(source.Mode))))
	if source.Mode == "" {
		source.Mode = model.VolcenginePrivateAssetSourceModeURL
	}
	switch source.Mode {
	case model.VolcenginePrivateAssetSourceModeURL, model.VolcenginePrivateAssetSourceModeTOS, model.VolcenginePrivateAssetSourceModeS3:
	default:
		return source, errors.New("asset source mode must be url, tos, or s3")
	}
	source.Reference = strings.TrimSpace(source.Reference)
	source.URL = strings.TrimSpace(source.URL)
	if source.Reference == "" {
		source.Reference = source.URL
	}
	if source.Reference == "" || len(source.Reference) > volcenginePrivateAssetMaxURLLength {
		return source, errors.New("asset source reference is required and must be at most 4096 bytes")
	}
	if source.URL == "" || len(source.URL) > volcenginePrivateAssetMaxURLLength {
		return source, errors.New("asset source url is required and must be at most 4096 bytes")
	}
	if strings.IndexFunc(source.Reference, unicode.IsControl) >= 0 {
		return source, errors.New("asset source reference must contain no control characters")
	}
	if strings.IndexFunc(source.URL, unicode.IsControl) >= 0 {
		return source, errors.New("asset source url must contain no control characters")
	}
	parsedURL, err := url.Parse(source.URL)
	if err != nil || parsedURL == nil || parsedURL.Host == "" || parsedURL.User != nil || parsedURL.Opaque != "" || parsedURL.Fragment != "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return source, errors.New("asset source url must be an absolute http or https URL")
	}
	return source, nil
}

func normalizeVolcenginePrivateAssetMetadata(assetType, name string) (string, string, error) {
	assetType = strings.ToLower(strings.TrimSpace(assetType))
	name = strings.TrimSpace(name)
	assetTypes := map[string]string{"image": "Image", "video": "Video", "audio": "Audio"}
	canonicalType, ok := assetTypes[assetType]
	if !ok {
		return "", name, errors.New("asset_type must be image, video, or audio")
	}
	if name != "" && (utf8.RuneCountInString(name) > volcenginePrivateAssetMaxNameLength || strings.IndexFunc(name, unicode.IsControl) >= 0) {
		return "", name, errors.New("asset name must be at most 64 characters and contain no control characters")
	}
	return canonicalType, name, nil
}
