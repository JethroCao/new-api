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
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"gorm.io/gorm"
)

const (
	volcenginePrivateAssetMaxURLLength  = 4096
	volcenginePrivateAssetMaxNameLength = 64
	volcenginePrivateAssetMaxResponse   = 4 << 20
)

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
		ErrorMessage: asset.ErrorMessage,
		CreatedAt:    asset.CreatedAt,
		UpdatedAt:    asset.UpdatedAt,
		DeletedAt:    asset.DeletedAt,
	}
}

type volcenginePrivateAssetClient struct {
	config     system_setting.VolcengineAssetConfig
	httpClient *http.Client
	now        func() time.Time
}

func NewVolcenginePrivateAssetClient(config system_setting.VolcengineAssetConfig, httpClient *http.Client) (*volcenginePrivateAssetClient, error) {
	if err := system_setting.ValidateVolcengineAssetConfig(config); err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 60 * time.Second}
	}
	return &volcenginePrivateAssetClient{
		config:     config,
		httpClient: httpClient,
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

func (client *volcenginePrivateAssetClient) Get(ctx context.Context, assetID string) (volcenginePrivateAssetInfo, error) {
	payload := struct {
		ID          string `json:"Id"`
		ProjectName string `json:"ProjectName"`
	}{ID: assetID, ProjectName: client.config.ProjectName}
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

func (client *volcenginePrivateAssetClient) Delete(ctx context.Context, assetID string) error {
	payload := struct {
		ID          string `json:"Id"`
		ProjectName string `json:"ProjectName"`
	}{ID: assetID, ProjectName: client.config.ProjectName}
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
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return nil, fmt.Errorf("%s failed with HTTP %d: %s", action, response.StatusCode, volcengineAssetResponseError(responseBody))
	}
	var envelope struct {
		ResponseMetadata struct {
			Error *struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error,omitempty"`
		} `json:"ResponseMetadata"`
	}
	if err := common.Unmarshal(responseBody, &envelope); err != nil {
		return nil, fmt.Errorf("decode %s response: %w", action, err)
	}
	if envelope.ResponseMetadata.Error != nil {
		apiError := envelope.ResponseMetadata.Error
		return nil, fmt.Errorf("%s failed: %s: %s", action, apiError.Code, apiError.Message)
	}
	return responseBody, nil
}

func volcengineAssetResponseError(body []byte) string {
	var envelope struct {
		ResponseMetadata struct {
			Error *struct {
				Code    string `json:"Code"`
				Message string `json:"Message"`
			} `json:"Error,omitempty"`
		} `json:"ResponseMetadata"`
	}
	if err := common.Unmarshal(body, &envelope); err == nil && envelope.ResponseMetadata.Error != nil {
		return strings.TrimSpace(strings.Trim(envelope.ResponseMetadata.Error.Code+": "+envelope.ResponseMetadata.Error.Message, ": "))
	}
	return "upstream returned an invalid error response"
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
	sort.Strings(keys)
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
	canonicalRequest := strings.Join([]string{
		request.Method,
		requestPath,
		request.URL.Query().Encode(),
		canonicalHeaders.String(),
		signedHeaders,
		hexPayloadHash,
	}, "\n")
	canonicalHash := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/%s/request", shortDate, config.Region, config.Service)
	stringToSign := fmt.Sprintf("HMAC-SHA256\n%s\n%s\n%s", xDate, scope, hex.EncodeToString(canonicalHash[:]))
	hmacSHA256 := func(key []byte, value string) []byte {
		h := hmac.New(sha256.New, key)
		_, _ = h.Write([]byte(value))
		return h.Sum(nil)
	}
	signingKey := hmacSHA256([]byte(config.SecretKey), shortDate)
	signingKey = hmacSHA256(signingKey, config.Region)
	signingKey = hmacSHA256(signingKey, config.Service)
	signingKey = hmacSHA256(signingKey, "request")
	signature := hex.EncodeToString(hmacSHA256(signingKey, stringToSign))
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
	source, err := normalizeVolcenginePrivateAssetSource(source)
	if err != nil {
		return nil, err
	}
	assetType, name, err = normalizeVolcenginePrivateAssetMetadata(assetType, name)
	if err != nil {
		return nil, err
	}
	config := system_setting.LoadVolcengineAssetConfig()
	client, err := NewVolcenginePrivateAssetClient(config, nil)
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
	now := common.GetTimestamp()
	asset := &model.VolcenginePrivateAsset{
		ChannelID:   channelID,
		AssetID:     assetID,
		AssetType:   assetType,
		Name:        name,
		SourceMode:  source.Mode,
		SourceRef:   source.Reference,
		ProjectName: config.ProjectName,
		GroupID:     config.GroupID,
		Status:      model.VolcenginePrivateAssetStatusProcessing,
		SourceURL:   source.URL,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := model.DB.Create(asset).Error; err != nil {
		_ = client.Delete(ctx, assetID)
		return nil, fmt.Errorf("save Volcengine asset: %w", err)
	}
	view := volcenginePrivateAssetView(asset)
	return &view, nil
}

func GetVolcenginePrivateAsset(ctx context.Context, channelID int, assetIdentifier string) (*VolcenginePrivateAssetView, error) {
	asset, err := loadVolcenginePrivateAsset(channelID, assetIdentifier)
	if err != nil {
		return nil, err
	}
	if asset.Status == model.VolcenginePrivateAssetStatusDeleted {
		view := volcenginePrivateAssetView(asset)
		return &view, nil
	}
	config := system_setting.LoadVolcengineAssetConfig()
	client, err := NewVolcenginePrivateAssetClient(config, nil)
	if err != nil {
		return nil, err
	}
	info, err := client.Get(ctx, asset.AssetID)
	if err != nil {
		return nil, err
	}
	status, err := mapVolcenginePrivateAssetStatus(info.Status)
	if err != nil {
		return nil, err
	}
	asset.Status = status
	asset.ErrorCode = ""
	asset.ErrorMessage = ""
	if info.Error != nil {
		asset.ErrorCode = info.Error.Code
		asset.ErrorMessage = info.Error.Message
	}
	if info.Name != "" {
		asset.Name = info.Name
	}
	asset.TouchUpdatedAt()
	if err := model.DB.Model(asset).Updates(map[string]any{
		"status":        asset.Status,
		"error_code":    asset.ErrorCode,
		"error_message": asset.ErrorMessage,
		"name":          asset.Name,
		"updated_at":    asset.UpdatedAt,
	}).Error; err != nil {
		return nil, fmt.Errorf("update Volcengine asset status: %w", err)
	}
	view := volcenginePrivateAssetView(asset)
	return &view, nil
}

func DeleteVolcenginePrivateAsset(ctx context.Context, channelID int, assetIdentifier string) (*VolcenginePrivateAssetView, error) {
	asset, err := loadVolcenginePrivateAsset(channelID, assetIdentifier)
	if err != nil {
		return nil, err
	}
	if asset.Status == model.VolcenginePrivateAssetStatusDeleted {
		view := volcenginePrivateAssetView(asset)
		return &view, nil
	}
	config := system_setting.LoadVolcengineAssetConfig()
	client, err := NewVolcenginePrivateAssetClient(config, nil)
	if err != nil {
		return nil, err
	}
	asset.Status = model.VolcenginePrivateAssetStatusDeleting
	asset.TouchUpdatedAt()
	if err := model.DB.Model(asset).Updates(map[string]any{
		"status":     asset.Status,
		"updated_at": asset.UpdatedAt,
	}).Error; err != nil {
		return nil, fmt.Errorf("mark Volcengine asset deleting: %w", err)
	}
	if err := client.Delete(ctx, asset.AssetID); err != nil {
		asset.Status = model.VolcenginePrivateAssetStatusDeleteFailed
		asset.ErrorMessage = err.Error()
		asset.TouchUpdatedAt()
		_ = model.DB.Model(asset).Updates(map[string]any{
			"status":        asset.Status,
			"error_message": asset.ErrorMessage,
			"updated_at":    asset.UpdatedAt,
		}).Error
		return nil, err
	}
	asset.Status = model.VolcenginePrivateAssetStatusDeleted
	asset.ErrorCode = ""
	asset.ErrorMessage = ""
	asset.DeletedAt = common.GetTimestamp()
	asset.TouchUpdatedAt()
	if err := model.DB.Model(asset).Updates(map[string]any{
		"status":        asset.Status,
		"error_code":    asset.ErrorCode,
		"error_message": asset.ErrorMessage,
		"deleted_at":    asset.DeletedAt,
		"updated_at":    asset.UpdatedAt,
	}).Error; err != nil {
		return nil, fmt.Errorf("mark Volcengine asset deleted: %w", err)
	}
	view := volcenginePrivateAssetView(asset)
	return &view, nil
}

func loadVolcenginePrivateAsset(channelID int, assetIdentifier string) (*model.VolcenginePrivateAsset, error) {
	assetIdentifier = strings.TrimSpace(assetIdentifier)
	if channelID <= 0 || assetIdentifier == "" || len(assetIdentifier) > 191 || strings.IndexFunc(assetIdentifier, func(r rune) bool { return r < 0x20 }) >= 0 {
		return nil, errors.New("invalid Volcengine asset identifier")
	}
	assetIdentifier = strings.TrimPrefix(assetIdentifier, "asset://")
	if assetIdentifier == "" {
		return nil, errors.New("invalid Volcengine asset identifier")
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
			return nil, errors.New("Volcengine asset does not exist")
		}
		return nil, fmt.Errorf("load Volcengine asset: %w", err)
	}
	return asset, nil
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
	parsedURL, err := url.Parse(source.URL)
	if err != nil || parsedURL.Host == "" || parsedURL.User != nil || parsedURL.Fragment != "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
		return source, errors.New("asset source url must be an absolute http or https URL")
	}
	if strings.IndexFunc(source.Reference, func(r rune) bool { return r < 0x20 }) >= 0 {
		return source, errors.New("asset source reference must contain no control characters")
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
	if name != "" && (utf8.RuneCountInString(name) > volcenginePrivateAssetMaxNameLength || strings.IndexFunc(name, func(r rune) bool { return r < 0x20 }) >= 0) {
		return "", name, errors.New("asset name must be at most 64 characters and contain no control characters")
	}
	return canonicalType, name, nil
}
