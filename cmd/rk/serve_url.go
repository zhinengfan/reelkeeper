package main

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

const serveURLHelp = "Player-accessible rk serve URL for this command (defaults to RK_SERVE_URL then playback.serve_url in sources.yaml)"

type writeSetting struct {
	Value  string `json:"value"`
	Source string `json:"source"`
	Valid  bool   `json:"valid"`
	Reason string `json:"reason,omitempty"`
}

func resolveServeURL(explicit string, playback config.PlaybackRules) writeSetting {
	raw, source := strings.TrimSpace(explicit), "--serve-url"
	if raw == "" {
		raw, source = strings.TrimSpace(os.Getenv("RK_SERVE_URL")), "RK_SERVE_URL"
	}
	if raw == "" {
		raw, source = strings.TrimSpace(playback.ServeURL), "playback.serve_url"
	}
	if raw == "" {
		source = "unset"
	}
	if reason := loopbackServeURLReason(raw); reason != "" {
		return writeSetting{Source: source, Reason: reason}
	}
	return writeSetting{Value: strings.TrimRight(raw, "/"), Source: source, Valid: true}
}

var numericHost = regexp.MustCompile(`^([0-9]+|0x[0-9a-f]*)([.]([0-9]+|0x[0-9a-f]*))*$`)
var domainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func loopbackServeURLReason(raw string) string {
	if raw == "" {
		return "serve_url is empty"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "serve_url must be an absolute HTTP or HTTPS URL with a host"
	}
	if u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(raw, "#") {
		return "serve_url cannot contain credentials, a query or a fragment"
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.ParseUint(p, 10, 16); err != nil || n == 0 {
			return "invalid serve_url port"
		}
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return "serve_url uses localhost and is only accessible locally"
	}
	if host == "" || strings.ContainsAny(host, "*%") || strings.HasSuffix(u.Host, ":") {
		return "invalid serve_url host or port"
	}
	ip := net.ParseIP(host)
	if strings.HasPrefix(u.Host, "[") != strings.Contains(host, ":") {
		return "invalid serve_url host format"
	}
	if ip == nil {
		if len(host) > 253 || numericHost.MatchString(host) {
			return "invalid serve_url hostname or numeric address"
		}
		for _, label := range strings.Split(host, ".") {
			if !domainLabel.MatchString(label) {
				return "invalid serve_url hostname"
			}
		}
	}
	if ip.IsUnspecified() {
		return "serve_url is a wildcard listen address"
	}
	if ip.IsLoopback() {
		return fmt.Sprintf("serve_url uses loopback (%s) and is only accessible locally", ip)
	}
	return ""
}

func (s writeSetting) rejection(command string) string {
	if s.Valid {
		return ""
	}
	hint := "Update playback.serve_url in sources.yaml and run rk " + command
	if s.Source == "RK_SERVE_URL" {
		hint = "Fix or unset RK_SERVE_URL and run rk " + command
	}
	if command != "status" && command != "rules validate" {
		hint = "rk " + command + " --serve-url http://nas.example:7570"
		if command == "episode fetch" {
			hint += " --tmdb-id 123 --dry-run (replace the address and ID)"
		} else {
			hint += " (replace the address)"
		}
	}
	return fmt.Sprintf("%s (source %s). Set a player-accessible rk serve URL. %s. RK_SERVE_URL overrides playback.serve_url", s.Reason, s.Source, hint)
}
