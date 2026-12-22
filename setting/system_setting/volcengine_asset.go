package system_setting

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/QuantumNous/new-api/common"
)

const (
	DefaultVolcengineAssetEndpoint = "https://ark.cn-beijing.volcengineapi.com"
	DefaultVolcengineAssetRegion   = "cn-beijing"
	DefaultVolcengineAssetProject  = "default"
	DefaultVolcengineAssetService  = "ark"
)

const (
	VolcengineAssetAccessKeyEnv = "VOLCENGINE_ASSET_ACCESS_KEY"
	VolcengineAssetSecretKeyEnv = "VOLCENGINE_ASSET_SECRET_KEY"
	VolcengineAssetEndpointEnv  = "VOLCENGINE_ASSET_ENDPOINT"
	VolcengineAssetRegionEnv    = "VOLCENGINE_ASSET_REGION"
	VolcengineAssetProjectEnv   = "VOLCENGINE_ASSET_PROJECT_NAME"
	VolcengineAssetGroupEnv     = "VOLCENGINE_ASSET_GROUP_ID"
)

// VolcengineAssetConfig contains the credentials and fixed asset scope used by
// the private asset API. The group is intentionally configured server-side so
// callers cannot move an asset into an unrelated asset group.
type VolcengineAssetConfig struct {
	AccessKey   string
	SecretKey   string
	Endpoint    string
	Region      string
	Service     string
	ProjectName string
	GroupID     string
}

// LoadVolcengineAssetConfig reads process configuration. Missing credentials or
// group configuration are left for the request path to report as a disabled
// capability, so a deployment that does not use private assets still starts.
func LoadVolcengineAssetConfig() VolcengineAssetConfig {
	return VolcengineAssetConfig{
		AccessKey:   common.GetEnvOrDefaultString(VolcengineAssetAccessKeyEnv, ""),
		SecretKey:   common.GetEnvOrDefaultString(VolcengineAssetSecretKeyEnv, ""),
		Endpoint:    common.GetEnvOrDefaultString(VolcengineAssetEndpointEnv, DefaultVolcengineAssetEndpoint),
		Region:      common.GetEnvOrDefaultString(VolcengineAssetRegionEnv, DefaultVolcengineAssetRegion),
		Service:     DefaultVolcengineAssetService,
		ProjectName: common.GetEnvOrDefaultString(VolcengineAssetProjectEnv, DefaultVolcengineAssetProject),
		GroupID:     common.GetEnvOrDefaultString(VolcengineAssetGroupEnv, ""),
	}
}

// ValidateVolcengineAssetConfig checks syntax without contacting Volcano
// Engine. It is deliberately safe to call for every request.
func ValidateVolcengineAssetConfig(config VolcengineAssetConfig) error {
	if err := validateVolcengineAssetCredential("access key", config.AccessKey, 256); err != nil {
		return err
	}
	if err := validateVolcengineAssetCredential("secret key", config.SecretKey, 1024); err != nil {
		return err
	}
	if config.AccessKey == "" || config.SecretKey == "" {
		return errors.New("Volcengine asset Access Key credentials are required")
	}
	if config.GroupID == "" {
		return errors.New("Volcengine asset group ID is required")
	}
	if err := validateVolcengineAssetText("group ID", config.GroupID, 191); err != nil {
		return err
	}
	if err := validateVolcengineAssetText("project name", config.ProjectName, 191); err != nil {
		return err
	}
	if err := validateVolcengineAssetText("region", config.Region, 128); err != nil {
		return err
	}
	if err := validateVolcengineAssetText("service", config.Service, 64); err != nil {
		return err
	}
	if config.Endpoint != strings.TrimSpace(config.Endpoint) {
		return errors.New("Volcengine asset endpoint must not contain surrounding whitespace")
	}
	parsed, err := url.Parse(config.Endpoint)
	if err != nil || parsed == nil || parsed.Host == "" || parsed.User != nil || parsed.Opaque != "" {
		return errors.New("Volcengine asset endpoint must be an absolute URL without userinfo")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return errors.New("Volcengine asset endpoint must use http or https")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
		return errors.New("Volcengine asset endpoint must not contain a query or fragment")
	}
	return nil
}

func validateVolcengineAssetCredential(name, value string, maxLength int) error {
	if value == "" {
		return nil
	}
	if value != strings.TrimSpace(value) || len(value) > maxLength {
		return fmt.Errorf("Volcengine asset %s syntax is invalid", name)
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return fmt.Errorf("Volcengine asset %s syntax is invalid", name)
		}
	}
	return nil
}

func validateVolcengineAssetText(name, value string, maxLength int) error {
	if value == "" || value != strings.TrimSpace(value) || len(value) > maxLength {
		return fmt.Errorf("Volcengine asset %s syntax is invalid", name)
	}
	for _, character := range value {
		if unicode.IsControl(character) {
			return fmt.Errorf("Volcengine asset %s syntax is invalid", name)
		}
	}
	return nil
}
