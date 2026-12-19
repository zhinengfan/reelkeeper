// Package discover is the discovery layer: it pulls "worth watching" candidates
// from ranking sources and produces Discovered rows for the registry.
//
// Design rules: discovery only finds candidates, it
// never decides whether they can be played; stored candidates go to match, then
// to the source layer; one source failing never affects the others, and total
// failure never affects the main flow.
package discover

import "context"

// Candidate is one piece of content to be discovered.
//
// It deliberately carries no TMDB ID — that is match's job. Discovery only
// finds the original title back.
type Candidate struct {
	Title      string  // 原始标题（中文优先，没有则原名）
	Year       int     // 0 表示未知
	MediaType  string  // "tv" | "movie" | "anime"
	Origin     string  // KR / CN / JP / US …，空表示未知
	ExternalID string  // the source site's own ID (douban id / bgm subject id / mikan guid)
	Source     string  // 来自哪个源："douban" | "tmdb" | "bangumi" | "mikan" | "cms"
	Remark     string  // 原始备注，如 "18集全" / "更新至15集" / "2024-10-05"
	Score      float64 // 榜单内排序权重，越大越靠前（不同源之间不可比）
}

// Options are the pull parameters; each source uses the fields it needs.
type Options struct {
	Limit  int    // 期望条数，0 = 源默认（一般 20）
	Region string // tmdb 用：KR / CN / JP / US
	Class  string // cms 用：如 "韩剧" / "美剧" / "动漫"（站点的分类名）
	Tag    string // douban 用：如 "热门" / "最新" / "美剧"
}

// Source is one discovery source. An implementation must:
//   - never panic;
//   - return an empty slice + nil error for "no content", which is not a failure;
//   - return a contextual error for network/parse failures.
type Source interface {
	// Name returns the stable identifier used in logs and sources config.
	Name() string
	// Pull fetches candidates.
	Pull(ctx context.Context, opts Options) ([]Candidate, error)
}

// PullOptionser is an optional Source extension: the source carries its own
// Pull parameters.
//
// sources.yaml's discover: can list the same source twice (e.g. tmdb with two
// regions), one Options per row; Pipeline.Run pulls such sources with their own
// parameters and records them as the candidate's discovered_from instead of
// overriding every source with Run's global options. Sources that do not
// implement it keep receiving the Run options.
type PullOptionser interface {
	Source
	// PullOptions returns this source's pull parameters.
	PullOptions() Options
}

// Registry is the deduplicated landing form of discovered candidates.
type Registry struct {
	// dedupe key priority: ExternalID (same source) → normalized Title+Year
	// (cross-source); the implementation lives in the pipeline, not constrained
	// at the interface level.
}

const (
	MediaTV    = "tv"
	MediaMovie = "movie"
	MediaAnime = "anime"
)
