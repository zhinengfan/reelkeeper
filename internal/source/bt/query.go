package bt

import (
	"context"
	"fmt"
	"slices"
	"strings"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
)

// MaxQueries bounds how many Prowlarr searches one `rk episode fetch --source
// bt` runs. The trusted names come from metadata (title + name_zh + name_en +
// operator aliases); a work with a long alias list must not turn one fetch into
// ten indexer searches.
const MaxQueries = 4

// SearchQueries merges duplicate hashes and returns partial query failures.
func (c *ProwlarrClient) SearchQueries(ctx context.Context, queries []string, categories []int, observe func(string, int, error)) ([]Release, []error) {
	queries = normalizeQueries(queries)
	if len(queries) == 0 {
		return nil, nil
	}

	var groups [][]Release
	var failures []error
	for _, query := range queries {
		releases, err := c.Search(ctx, query, categories)
		if observe != nil {
			observe(query, len(releases), err)
		}
		if err != nil {
			if len(query) <= 256 && !strings.ContainsAny(query, ":/=?&%\r\n") && !strings.Contains(query, c.cfg.APIKey) {
				err = fmt.Errorf("query %q: %w", query, err)
			}
			failures = append(failures, err)
			continue
		}
		groups = append(groups, releases)
	}
	return mergeReleases(groups), failures
}

func mergeReleases(groups [][]Release) []Release {
	merged := make([]Release, 0, 32)
	seenHash := make(map[string]int, 32)
	hashedNames := make(map[string]bool, 32)
	seenHashlessNames := make(map[string]int, 32)
	for _, releases := range groups {
		for _, release := range releases {
			key := releaseNameKey(release)
			if hash := releaseInfoHash(release); hash != "" {
				hashedNames[key] = true
				if previous, duplicate := seenHash[hash]; duplicate {
					if merged[previous].DownloadURL == "" && release.DownloadURL != "" {
						merged[previous].DownloadURL = release.DownloadURL
					}
					continue
				}
				seenHash[hash] = len(merged)
				merged = append(merged, release)
				continue
			}
			if previous, duplicate := seenHashlessNames[key]; duplicate {
				if merged[previous].DownloadURL == "" && release.DownloadURL != "" {
					merged[previous] = release
				}
				continue
			}
			seenHashlessNames[key] = len(merged)
			merged = append(merged, release)
		}
	}
	// A same-name proxy may be the only usable manifest. Its hash is
	// unknown until hydration, so never graft it onto an unrelated magnet.
	if len(hashedNames) > 0 && len(seenHashlessNames) > 0 {
		merged = slices.DeleteFunc(merged, func(r Release) bool {
			return r.DownloadURL == "" && releaseInfoHash(r) == "" && hashedNames[releaseNameKey(r)]
		})
	}
	return merged
}

// releaseInfoHash is the release's infohash, or "" when it cannot be known from
// the search answer (no magnet: only a /download proxy URL).
func releaseInfoHash(release Release) string {
	if release.MagnetURL == "" {
		return ""
	}
	hash, err := MagnetInfoHash(release.MagnetURL)
	if err != nil {
		return ""
	}
	return hash
}

// releaseNameKey is the degraded duplicate identity: the same release name from
// the same indexer. It is only a stand-in for a hash that cannot be determined,
// never a stronger fact than a hash.
func releaseNameKey(release Release) string {
	if release.IndexerID > 0 {
		return fmt.Sprintf("%s|id:%d", selector.Normalize(release.Title), release.IndexerID)
	}
	return selector.Normalize(release.Title) + "|name:" + strings.ToLower(strings.TrimSpace(release.Indexer))
}

// normalizeQueries trims, drops empties, de-duplicates case-insensitively and
// applies the MaxQueries cap, keeping the caller's order (the primary title
// first).
func normalizeQueries(queries []string) []string {
	normalized := make([]string, 0, len(queries))
	seen := make(map[string]struct{}, len(queries))
	for _, query := range queries {
		query = strings.TrimSpace(query)
		if query == "" {
			continue
		}
		key := strings.ToLower(query)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, query)
		if len(normalized) == MaxQueries {
			break
		}
	}
	return normalized
}
