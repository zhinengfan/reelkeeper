package panwire

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"time"
)

const (
	MaxRequest    = 16 << 10
	MaxResponse   = 8 << 20
	MaxBody       = 2 << 20
	MaxSources    = 4
	MaxHits       = 512
	SourceTimeout = 4 * time.Second
	RoundTimeout  = 12 * time.Second
)

// The same upstream commit can be shipped with different access decisions.
// Reject a stale sibling before any network request.
func Protocol() string {
	return fmt.Sprintf("rk-pansearch/1/%x", sha256.Sum256([]byte(inventory)))
}

type Request struct {
	Protocol string   `json:"protocol"`
	Commit   string   `json:"commit"`
	Query    string   `json:"query"`
	Types    []string `json:"types"`
	Sources  []string `json:"sources"`
}

func (r Request) Valid(commit string) bool {
	if r.Protocol != Protocol() || r.Commit != commit || commit == "" || len(r.Query) > 1024 || strings.TrimSpace(r.Query) == "" {
		return false
	}
	if len(r.Sources) == 0 || len(r.Sources) > MaxSources || len(r.Types) == 0 || len(r.Types) > 32 {
		return false
	}
	for _, t := range r.Types {
		if len(t) == 0 || len(t) > 32 {
			return false
		}
		for _, c := range t {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
				return false
			}
		}
	}
	return true
}

type Response struct {
	Protocol string    `json:"protocol"`
	Commit   string    `json:"commit"`
	Sources  []Outcome `json:"sources"`
}

type Outcome struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Hits   []Hit  `json:"hits,omitempty"`
}

type Hit struct {
	Type     string `json:"type"`
	URL      string `json:"url,omitempty"`
	Password string `json:"password,omitempty"`
	Note     string `json:"note,omitempty"`
	DateTime string `json:"datetime,omitempty"`
}

const (
	OK          = "ok"
	Timeout     = "timeout"
	RateLimited = "rate_limited"
	Unavailable = "unavailable"
	Restricted  = "network_restricted"
	Invalid     = "invalid"
	Limit       = "limit"
	Crashed     = "crashed"
)

func ValidStatus(s string) bool {
	switch s {
	case OK, Timeout, RateLimited, Unavailable, Restricted, Invalid, Limit, Crashed:
		return true
	default:
		return false
	}
}
