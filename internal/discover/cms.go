package discover

// CMS category source: an AppleCMS site's category list as one discovery source.
// Unlike search (ac=detail&wd=), a category list is itself a chart and it proves
// availability: an entry here means this site carries the work, so the site key
// goes into Source ("cms:<key>") and Remark (site=<key>) for later source choice.
// Category parameters differ per site: some accept only a
// numeric type id (?ac=detail&t=<n>), some only a category name (?ac=detail&class=<name>).
// Pull tries t first (only when purely numeric), then class; if neither yields
// items it errors explicitly — never degrading to a wd= search, never faking an
// empty result as "nothing today". Requests go through internal/source/cms's
// Client.ListClass, sharing endpoint order, cooldown and Referer with search.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	selector "github.com/zhinengfan/reelkeeper/internal/select"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
)

// cmsDefaultLimit is the item count when Options.Limit is 0 (AppleCMS's default page).
const cmsDefaultLimit = 20

// CMSConfig configures one CMS category source.
type CMSConfig struct {
	// Site is one cms[] entry of sources.yaml (Key/Name/API/Referer/Timeout/
	// Endpoints). Requests are issued by internal/source/cms's Client, sharing
	// endpoint order, cooldown and Referer with search.
	Site cms.Config
	// MediaType optionally overrides: "tv" | "movie" | "anime"; empty = infer from the category name.
	MediaType string
}

// CMSSource is the category discovery source of one AppleCMS site.
type CMSSource struct {
	site      cms.Config
	mediaType string
	client    *cms.Client
}

// NewCMS builds a CMS source; it makes no network requests.
func NewCMS(cfg CMSConfig) *CMSSource {
	site := cfg.Site
	site.Purpose = cms.PurposeBackground
	if site.Timeout <= 0 {
		site.Timeout = cms.DefaultTimeout
	}
	return &CMSSource{
		site:      site,
		mediaType: normalizeCMSMediaType(cfg.MediaType),
		client:    cms.New(site),
	}
}

// ShareRoundState attaches the auto round's CMS cache and station gates. It is
// called before discovery starts so category calls share admission with the
// round's finder and write-time verifier.
func (s *CMSSource) ShareRoundState(cache *cms.ResultCache, gates *cms.SiteGateRegistry) *CMSSource {
	if s != nil {
		s.client.ShareRoundState(cache, gates)
	}
	return s
}

// Name implements Source. "cms:<siteKey>" matches Candidate.Source, so logs and
// RunResult.Failures name the site that failed.
func (s *CMSSource) Name() string { return "cms:" + s.siteKey() }

// Pull implements Source. Options.Class is a category id or name (required);
// Options.Limit is the desired item count (0 = 20).
func (s *CMSSource) Pull(ctx context.Context, opts Options) ([]Candidate, error) {
	class := strings.TrimSpace(opts.Class)
	if class == "" {
		return nil, fmt.Errorf("%s: Options.Class is empty (provide a category ID or name, e.g. --class 3)", s.Name())
	}

	attempts := make([]string, 0, 2)
	for _, param := range cmsClassParams(class) {
		items, err := s.client.ListClass(ctx, param.key, param.value)
		if err != nil {
			// Keep the parameter name in the message: the adapter error names the
			// site and the stage, while "t=3 / class=3" says which probe failed.
			attempts = append(attempts, fmt.Sprintf("%s: %v", param.describe(), err))
			// A cancelled/deadlined context will fail the next parameter too;
			// surface the real cause instead of a two-timeout summary.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, fmt.Errorf("%s: category %q: %w", s.Name(), class, ctxErr)
			}
			continue
		}
		if candidates := s.toCandidates(items, class, opts.Limit); len(candidates) > 0 {
			return candidates, nil
		}
		attempts = append(attempts, fmt.Sprintf("%s returned no usable items", param.describe()))
	}

	// Never degrade to a wd= search: that would swap the "category chart" for
	// "search results" and let works outside the chart count as discoveries.
	return nil, fmt.Errorf("%s: category %q: no class parameter worked: %s",
		s.Name(), class, strings.Join(attempts, "; "))
}

// cmsClassParam is one category probe parameter.
type cmsClassParam struct {
	key   string
	value string
}

// describe is for error messages, e.g. "ac=detail&t=3".
func (p cmsClassParam) describe() string {
	return "ac=detail&" + p.key + "=" + p.value
}

// cmsClassParams returns the probe order: a numeric class tries t=<n> first,
// then always class=<name> as well (some sites accept both, some only one).
func cmsClassParams(class string) []cmsClassParam {
	params := make([]cmsClassParam, 0, 2)
	if isNumericCMSClass(class) {
		params = append(params, cmsClassParam{key: "t", value: class})
	}
	params = append(params, cmsClassParam{key: "class", value: class})
	return params
}

// isNumericCMSClass reports whether the class parameter is a purely numeric id.
func isNumericCMSClass(class string) bool {
	if class == "" {
		return false
	}
	for _, r := range class {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// siteKey is the site's stable identifier (sources.yaml cms[].key).
func (s *CMSSource) siteKey() string {
	switch {
	case strings.TrimSpace(s.site.Key) != "":
		return strings.TrimSpace(s.site.Key)
	case strings.TrimSpace(s.site.Name) != "":
		return strings.TrimSpace(s.site.Name)
	default:
		return "unknown"
	}
}

// toCandidates maps and truncates to Limit, dropping in-site duplicates by vod_id.
func (s *CMSSource) toCandidates(items []cms.Item, class string, limit int) []Candidate {
	if limit <= 0 {
		limit = cmsDefaultLimit
	}
	candidates := make([]Candidate, 0, min(limit, len(items)))
	seen := make(map[int64]struct{}, len(items))
	for _, item := range items {
		if len(candidates) >= limit {
			break
		}
		title := strings.TrimSpace(item.VodName)
		if title == "" {
			continue
		}
		if item.VodID != 0 {
			if _, duplicate := seen[item.VodID]; duplicate {
				continue
			}
			seen[item.VodID] = struct{}{}
		}
		candidates = append(candidates, s.candidate(item, class, title))
	}
	return candidates
}

// candidate maps one cms.Item to a discovery candidate:
// Title←vod_name, Year←vod_year, Origin←vod_area (inferred),
// ExternalID←vod_id, Remark←vod_remarks (keeping the site key),
// Score←vod_score, Source="cms:<siteKey>".
func (s *CMSSource) candidate(item cms.Item, class, title string) Candidate {
	externalID := ""
	if item.VodID > 0 {
		externalID = strconv.FormatInt(item.VodID, 10)
	}
	return Candidate{
		Title:      title,
		Year:       cmsYear(item.VodYear),
		MediaType:  s.mediaTypeFor(class, item.VodClass),
		Origin:     CMSOriginFromArea(item.VodArea),
		ExternalID: externalID,
		Source:     "cms:" + s.siteKey(),
		Remark:     cmsRemark(item.VodRemarks, s.siteKey()),
		Score:      item.VodScore,
	}
}

// mediaTypeFor returns the candidate type: the configured override wins,
// otherwise it infers from the requested class + the item's class.
func (s *CMSSource) mediaTypeFor(class, vodClass string) string {
	if s.mediaType != "" {
		return s.mediaType
	}
	return inferCMSMediaType(class, vodClass)
}

// normalizeCMSMediaType accepts only discover's three types; everything else becomes empty.
func normalizeCMSMediaType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case MediaTV:
		return MediaTV
	case MediaMovie:
		return MediaMovie
	case MediaAnime:
		return MediaAnime
	default:
		return ""
	}
}

// inferCMSMediaType is a heuristic: anime words in the class/item class → anime,
// movie words or a "…片" suffix → movie, everything else is a series. The registry
// only allows tv|movie; anime lands as tv at write time (registryMediaType).
func inferCMSMediaType(class, vodClass string) string {
	joined := strings.ToLower(strings.TrimSpace(class + " " + vodClass))
	switch {
	case strings.Contains(joined, "动漫"), strings.Contains(joined, "动画"),
		strings.Contains(joined, "番剧"), strings.Contains(joined, "国漫"),
		strings.Contains(joined, "日漫"), strings.Contains(joined, "anime"):
		return MediaAnime
	case strings.Contains(joined, "电影"), strings.Contains(joined, "movie"),
		strings.Contains(joined, "film"), strings.HasSuffix(strings.TrimSpace(class), "片"),
		strings.HasSuffix(strings.TrimSpace(vodClass), "片"):
		return MediaMovie
	default:
		return MediaTV
	}
}

// cmsYear takes the four-digit year from vod_year, supporting "2024" /
// "2024-10-05" / "". Out-of-range values are unknown (0), never guessed.
func cmsYear(raw string) int {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 4 {
		return 0
	}
	year, err := strconv.Atoi(trimmed[:4])
	if err != nil || year < 1888 || year > 2200 {
		return 0
	}
	return year
}

// CMSOriginFromArea infers the production country from vod_area.
//
// The word table exists once: internal/select's AreaCode (region evidence,
// scoring and discovery share the "韩国 / KR / Korea / 韩剧" mapping). When
// inference fails the result stays empty and match decides via TMDB's
// origin_country — a hint, never a hard constraint.
func CMSOriginFromArea(raw string) string {
	return selector.AreaCode(raw)
}

// cmsRemark keeps vod_remarks and appends the site key: source choice can prefer
// this site later (an entry in the category chart proves the site carries it).
func cmsRemark(remarks, siteKey string) string {
	base := strings.TrimSpace(remarks)
	tag := "site=" + siteKey
	if base == "" {
		return tag
	}
	return base + " · " + tag
}

// Compile-time assertion: CMSSource satisfies Source.
var _ Source = (*CMSSource)(nil)
