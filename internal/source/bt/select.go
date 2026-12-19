package bt

import (
	"sort"
	"strings"
)

const (
	// DefaultMinSeeders keeps dead torrents out. Indexers estimate seeders, so
	// this is a coarse filter, not a guarantee.
	DefaultMinSeeders = 1

	// DefaultMaxSizeGB is the absolute ceiling for one release. It exists to
	// reject multi-hundred-GB 4K remux packs; an operator who wants those must
	// raise the limit explicitly.
	DefaultMaxSizeGB = 30.0

	// minGBPerEpisode is the per-episode floor. A release that claims 16
	// episodes must be at least 16 × 0.3 GB, which rejects truncated or fake
	// season packs without rejecting a normal 1080p pack.
	minGBPerEpisode = 0.3

	// seederCap limits how much a single seeders number can influence ranking.
	// Indexer seeders are estimates (often stale by hours); a torrent reporting
	// 5000 seeders is not 5000× better than one reporting 5. Beyond this cap,
	// quality tags and size decide, which is the behaviour that survives lying
	// indexers.
	seederCap = 100

	gigabyte = int64(1) << 30
)

// SelectPolicy is the deterministic ranking rule. Zero values are replaced by
// the defaults above, so a caller can start with SelectPolicy{}.
type SelectPolicy struct {
	MinSeeders int      // Hard floor; <= 0 means DefaultMinSeeders.
	MaxSizeGB  float64  // Absolute ceiling in GB; <= 0 means DefaultMaxSizeGB.
	PreferTags []string // Case-insensitive substrings; each hit ranks higher.
}

// withDefaults fills unset fields. MinSeeders is intentionally not allowed to
// be 0: a policy that accepts dead torrents has no practical use here, and 0
// would silently make the zero value of the struct dangerous.
func (p SelectPolicy) withDefaults() SelectPolicy {
	if p.MinSeeders <= 0 {
		p.MinSeeders = DefaultMinSeeders
	}
	if p.MaxSizeGB <= 0 {
		p.MaxSizeGB = DefaultMaxSizeGB
	}
	return p
}

// Select picks the best release and returns the remaining ranked candidates.
//
// Note: this is no longer how a command decides. `rk episode fetch
// --source bt` maps Prowlarr hits with Candidates (candidate.go) and lets
// internal/select apply selection.bt.yaml, so the rule file -- not this
// function -- controls resolution / source / codec / group / size / seeders.
// Select and Rank stay as the pure in-package ranking helper (and are pinned by
// their own tests); do not wire them into a command.
//
// The second return value is not decoration: dead torrents are normal, so the
// caller must be able to fall through to the next candidate when adding the
// first one fails. Both results are nil when nothing passes
// the hard filters.
//
// Ranking order (each step only breaks the previous tie):
//  1. more PreferTags hits (quality before swarm size)
//  2. more seeders, capped at seederCap (indexer numbers are estimates)
//  3. smaller size (a same-quality release wastes less disk)
//  4. title, then indexer (total order, so tests never flake)
func Select(rels []Release, p SelectPolicy) (*Release, []Release) {
	ranked := Rank(rels, p)
	if len(ranked) == 0 {
		return nil, nil
	}
	best := ranked[0]
	return &best, ranked[1:]
}

// Rank filters and sorts releases without choosing one. Select is the usual
// entry point; Rank is exported so a caller can show the whole candidate list
// (for example "rk episode fetch --dry-run").
func Rank(rels []Release, p SelectPolicy) []Release {
	p = p.withDefaults()
	ceiling := int64(p.MaxSizeGB * float64(gigabyte))

	type scored struct {
		release  Release
		tagHits  int
		seeders  int
		original int // preserves input order for exact duplicates
	}

	candidates := make([]scored, 0, len(rels))
	for index, release := range rels {
		if strings.TrimSpace(release.Title) == "" {
			continue
		}
		if release.Seeders < p.MinSeeders {
			continue
		}
		if release.Size <= 0 || release.Size > ceiling {
			continue
		}
		// Minimum size scales with the claimed episode count: 0.3 GB per
		// episode. A pack that fails this is truncated or a fake.
		minimum := int64(minGBPerEpisode * float64(inferEpisodeCount(release.Title)) * float64(gigabyte))
		if release.Size < minimum {
			continue
		}
		candidates = append(candidates, scored{
			release:  release,
			tagHits:  countTagHits(release.Title, p.PreferTags),
			seeders:  release.Seeders,
			original: index,
		})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		left, right := candidates[i], candidates[j]
		if left.tagHits != right.tagHits {
			return left.tagHits > right.tagHits
		}
		leftSeeders, rightSeeders := capSeeders(left.seeders), capSeeders(right.seeders)
		if leftSeeders != rightSeeders {
			return leftSeeders > rightSeeders
		}
		if left.release.Size != right.release.Size {
			return left.release.Size < right.release.Size
		}
		if left.release.Title != right.release.Title {
			return left.release.Title < right.release.Title
		}
		if left.release.Indexer != right.release.Indexer {
			return left.release.Indexer < right.release.Indexer
		}
		return left.original < right.original
	})

	ranked := make([]Release, len(candidates))
	for i, candidate := range candidates {
		ranked[i] = candidate.release
	}
	return ranked
}

// countTagHits counts distinct preferred tags present in the title. A repeated
// tag counts once; otherwise "1080p 1080p" would beat a better release.
func countTagHits(title string, tags []string) int {
	if len(tags) == 0 {
		return 0
	}
	lower := strings.ToLower(title)
	seen := make(map[string]struct{}, len(tags))
	hits := 0
	for _, tag := range tags {
		tag = strings.ToLower(strings.TrimSpace(tag))
		if tag == "" {
			continue
		}
		if _, duplicate := seen[tag]; duplicate {
			continue
		}
		seen[tag] = struct{}{}
		if strings.Contains(lower, tag) {
			hits++
		}
	}
	return hits
}

func capSeeders(seeders int) int {
	if seeders > seederCap {
		return seederCap
	}
	return seeders
}
