package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/discover"
)

// discoverPlan is the ordered source list of one automatic discovery round,
// built from the sources.yaml `discover:` section.
//
// A nil *discoverPlan means "the document has no discover: section": callers
// must then rebuild the built-in `all` order.
type discoverPlan struct {
	entries []discoverPlanEntry
}

// discoverPlanEntry is one configured row: the built source plus the exact
// Options its Pull must receive (and that its discovered_from label must show).
type discoverPlanEntry struct {
	source  discover.Source
	options discover.Options
	// label is the secret-free rendering used by startup logs and --dry-run.
	label string
}

// discoverSourceEntry binds a configured source to its own options. It
// implements discover.PullOptionser, which Pipeline.Run honours, so two rows of
// the same source kind (tmdb KR and tmdb JP) cannot overwrite each other's
// parameters or discovered_from labels.
type discoverSourceEntry struct {
	discover.Source
	options discover.Options
}

// PullOptions implements discover.PullOptionser.
func (e discoverSourceEntry) PullOptions() discover.Options { return e.options }

// errNoRunnableDiscoverSource is what a round that really discovers reports
// when sources.yaml configured discover: rows but every one of them is
// switched off. It lives here, not in buildDiscoverPlan, so a
// process that does not discover (the `rk serve` HTTP/timer and a plain
// `rk auto`) is never killed by a legal alive: false row.
var errNoRunnableDiscoverSource = errors.New(
	"No discovery sources available. Check cms[].alive.")

// buildDiscoverPlan turns discover: rows into sources in document order.
//
// entries nil/empty returns (nil, nil): the caller keeps the built-in order.
// A cms row whose site is alive: false is skipped with a warning (alive is the
// operator switch). When every row was skipped the plan keeps zero entries and
// still returns (plan, nil): "configured but nothing runs" must
// not take `rk serve` down, because /hls and /seg.ts are the TV's only entry,
// and it must not fail a round that was not asked to discover. DiscoverBuilder
// .sources turns the empty plan into errNoRunnableDiscoverSource, so only a
// round that actually discovers fails, and pipeline.RunOnce records that in
// RunReport.Errors.
func buildDiscoverPlan(
	entries []config.DiscoverSource,
	sites []config.CMSSource,
	opts *discoverPullOptions,
	warnf func(format string, args ...any),
) (*discoverPlan, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	if warnf == nil {
		warnf = func(string, ...any) {}
	}
	plan := &discoverPlan{entries: make([]discoverPlanEntry, 0, len(entries))}
	for i, entry := range entries {
		source, err := newConfiguredDiscoverSource(entry, sites, opts)
		if err != nil {
			return nil, fmt.Errorf("discover[%d]: %w", i, err)
		}
		if source == nil {
			warnf("discover[%d] (cms:%s): skipped (alive: false in sources.yaml)", i, entry.Site)
			continue
		}
		limit := entry.Limit
		if limit <= 0 {
			limit = autoDiscoverLimit
		}
		plan.entries = append(plan.entries, discoverPlanEntry{
			source: source,
			// Every field of the row is passed to the source; each source reads
			// the ones it understands (see discover.Options).
			options: discover.Options{
				Limit:  limit,
				Region: entry.Region,
				Class:  entry.Class,
				Tag:    entry.Tag,
			},
			label: discoverEntryLabel(entry, limit),
		})
	}
	if len(plan.entries) == 0 {
		// Every row was skipped: the plan stays empty on purpose (falling back to
		// the built-in `all` order would run rankings the operator never asked for).
		warnf("discover: skipped all %d entries. Check cms[].alive. "+
			"The service will start, but discovery will report this failure.", len(entries))
	}
	return plan, nil
}

// newConfiguredDiscoverSource builds one source from a discover: row. It returns
// (nil, nil) for a cms row whose site exists but is switched off; the caller
// reports the skip.
func newConfiguredDiscoverSource(
	entry config.DiscoverSource,
	sites []config.CMSSource,
	opts *discoverPullOptions,
) (discover.Source, error) {
	if opts == nil {
		opts = &discoverPullOptions{}
	}
	mediaType := strings.TrimSpace(opts.mediaType)
	if mediaType == "" {
		mediaType = discover.MediaTV
	}
	switch entry.Source {
	case discoverSourceTMDB:
		return discover.NewTMDB(discover.TMDBConfig{
			BaseURL:   opts.tmdbBase,
			APIKey:    opts.tmdbKey,
			MediaType: mediaType,
		}), nil
	case discoverSourceDouban:
		return discover.NewDouban(discover.DoubanConfig{
			BaseURL:   opts.doubanBase,
			MediaType: mediaType,
		}), nil
	case discoverSourceBangumi:
		return discover.NewBangumi(discover.BangumiConfig{BaseURL: opts.bangumiBase}), nil
	case discoverSourceMikan:
		return discover.NewMikan(discover.MikanConfig{BaseURL: opts.mikanURL()}), nil
	case discoverSourceCMS:
		for _, site := range sites {
			if site.Key != entry.Site {
				continue
			}
			if !site.Alive {
				return nil, nil
			}
			// No MediaType override: the CMS source infers tv/movie/anime from
			// the category name, exactly like `rk auto` does.
			return discover.NewCMS(discover.CMSConfig{Site: cmsConfigFromSite(site)}), nil
		}
		return nil, fmt.Errorf("cms site %q is not a cms[].key of sources.yaml", entry.Site)
	default:
		return nil, fmt.Errorf("unknown discover source %q", entry.Source)
	}
}

// discoverEntryLabel renders one row for logs: source name plus only the fields
// the operator actually set. It never contains secrets (TMDB_API_KEY is read
// from the environment, never from this document).
func discoverEntryLabel(entry config.DiscoverSource, limit int) string {
	name := entry.Source
	if entry.Source == discoverSourceCMS {
		name = discoverSourceCMS + ":" + entry.Site
	}
	parts := []string{name}
	if entry.Region != "" {
		parts = append(parts, "region="+entry.Region)
	}
	if entry.Class != "" {
		parts = append(parts, "class="+entry.Class)
	}
	if entry.Tag != "" {
		parts = append(parts, "tag="+entry.Tag)
	}
	parts = append(parts, fmt.Sprintf("limit=%d", limit))
	return strings.Join(parts, " ")
}

// summary renders the whole plan on one line, in execution order.
func (p *discoverPlan) summary() string {
	if p == nil || len(p.entries) == 0 {
		return "none"
	}
	labels := make([]string, 0, len(p.entries))
	for _, entry := range p.entries {
		labels = append(labels, entry.label)
	}
	return strings.Join(labels, " → ")
}
