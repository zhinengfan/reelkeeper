package fntv

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Environment variables that hold the 飞牛影视 API settings.
const (
	// TokenEnv holds the login token.
	TokenEnv = "FNTV_TOKEN"
	// BaseEnv overrides the API base URL.
	BaseEnv = "FNTV_BASE"
	// AuthXSaltEnv and AuthXAPIKeyEnv configure signed management requests.
	AuthXSaltEnv   = "FNTV_AUTHX_SALT"
	AuthXAPIKeyEnv = "FNTV_AUTHX_API_KEY"
)

var ErrSigningConfigMissing = errors.New("FNTV AuthX signing is not configured")

type SigningConfig struct {
	Salt   string
	APIKey string
}

func SigningFromEnv() SigningConfig {
	return SigningConfig{
		Salt:   strings.TrimSpace(os.Getenv(AuthXSaltEnv)),
		APIKey: strings.TrimSpace(os.Getenv(AuthXAPIKeyEnv)),
	}
}

func (cfg SigningConfig) Err() error {
	var missing []string
	if cfg.Salt == "" {
		missing = append(missing, AuthXSaltEnv)
	}
	if cfg.APIKey == "" {
		missing = append(missing, AuthXAPIKeyEnv)
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: set %s", ErrSigningConfigMissing, strings.Join(missing, " and "))
	}
	return nil
}

func TokenFromEnv() string { return strings.TrimSpace(os.Getenv(TokenEnv)) }

func BaseFromEnv() string { return strings.TrimSpace(os.Getenv(BaseEnv)) }
