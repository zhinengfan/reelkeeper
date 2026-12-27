package main

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

func sourceDocument(path string) *config.Sources {
	if path != "" {
		if doc, err := config.LoadSources(path); err == nil {
			return doc
		}
	}
	return &config.Sources{}
}

func fntvBase(explicit string, doc *config.Sources) string {
	if override := strings.TrimSpace(explicit); override != "" {
		return override
	}
	var cfg config.FNTVConfig
	if doc != nil {
		cfg = doc.FNTv
	}
	cfg, _ = cfg.Deployed()
	return strings.TrimSpace(cfg.Base)
}

func fntvSettings(dir string, doc *config.Sources, base string) (fntv.Config, error) {
	return fntvWithCredentials(config.Credentials{DataDir: dir}, doc, base)
}

func fntvWithCredentials(vault config.Credentials, doc *config.Sources, base string) (fntv.Config, error) {
	var cfg config.FNTVConfig
	if doc != nil {
		cfg = doc.FNTv
	}
	cfg.Base = strings.TrimRight(strings.TrimSpace(base), "/")
	read := func(field, env string) (string, error) {
		v, err := vault.Value(cfg.Scope(), cfg.Credential, field, env)
		if err != nil {
			return "", errors.New("FNTV credentials unavailable for this address. Authorize this server again")
		}
		return strings.TrimSpace(v), nil
	}
	token, err := read("token", fntv.TokenEnv)
	if err != nil {
		return fntv.Config{}, err
	}
	salt, err := read("salt", fntv.AuthXSaltEnv)
	if err != nil {
		return fntv.Config{}, err
	}
	key, err := read("api_key", fntv.AuthXAPIKeyEnv)
	if err != nil {
		return fntv.Config{}, err
	}
	return fntv.Config{BaseURL: base, Token: token, Signing: &fntv.SigningConfig{Salt: salt, APIKey: key}}, nil
}

func scanSettings(path, base string) (fntv.Config, error) {
	return fntvSettings(filepath.Dir(path), sourceDocument(path), base)
}

func tmdbKey(dir string, doc *config.Sources, base string) string {
	if doc == nil || base != "" && strings.TrimRight(base, "/") != tmdb.DefaultBaseURL {
		return ""
	}
	value, _ := (config.Credentials{DataDir: dir}).Value("tmdb", doc.TMDBCredential, "api_key", "TMDB_API_KEY")
	return strings.TrimSpace(value)
}

func metadataConfig(global *globalOptions, base string) tmdb.Config {
	doc := sourceDocument(resolveSourcesPath(global, ""))
	return tmdb.Config{BaseURL: base, APIKey: tmdbKey(resolveDataDir(global), doc, base)}
}
