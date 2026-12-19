package main

// Re-verifying the artifacts that already exist. artifact.verified_at and the
// write-time L1 check cannot backfill a fact they never observed: existing rows
// carry verified_at = NULL, so that number ("at least 90% of the artifacts of
// Available titles were verified inside the TTL and their /hls really answers
// #EXTM3U") had no way of becoming true. This file is that way — and nothing
// more: it never deletes a file, never rewrites artifact.path, never touches a
// title state (store.TransitionTitle stays the only state writer); the only
// column it writes is artifact.verified_at, and only with --apply.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/play"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// Failure classes of one re-verification. The first four must stay distinct:
// each one has a different fix, so collapsing them into "failed" would leave the
// operator guessing.
//
//	loopback     the strm names 127.0.0.1 / ::1 / localhost → rewrite the strm
//	             (the TV can never reach it; production had 299 of these)
//	http_4xx     the probe URL answered 4xx (the CMS/CDN no longer has it, or
//	             that rk does not know the site)
//	http_5xx     the probe URL answered 5xx (the CMS/CDN side failed)
//	bad_manifest something answered, but the body is not an HLS playlist
//
// The remaining classes exist because a four-way split would otherwise have to
// lie about them; none of them is "verified":
//
//	timeout      no answer inside --timeout
//	unreachable  no HTTP response at all (DNS / TCP / TLS)
//	unreadable   the artifact itself cannot be turned into a URL (missing
//	             file, empty content, not an absolute http(s) URL)
//	not_strm     kind=mp4: a real downloaded file, L1 (a CMS playlist) does
//	             not apply — counted as skipped, never as a failure
const (
	artifactVerifyLoopback    = "loopback"
	artifactVerifyHTTP4xx     = "http_4xx"
	artifactVerifyHTTP5xx     = "http_5xx"
	artifactVerifyBadManifest = "bad_manifest"

	artifactVerifyTimeout     = "timeout"
	artifactVerifyUnreachable = "unreachable"
	artifactVerifyUnreadable  = "unreadable"

	// The first-segment depth adds its own classes: the manifest was fine and the
	// segment was not. They stay separate from bad_manifest because the fix is
	// different (the playlist resolved; the media CDN or the key did not).
	artifactVerifySampleFailed = "sample_failed" // first segment: transport/status/short body
	artifactVerifyNotMedia     = "not_media"     // first segment answered but is an image/document/…
	// artifactVerifySegmentUnproven: the bytes arrived but match no container this
	// build recognizes (AES-128 ciphertext, unknown format). Insufficient evidence,
	// never a verification and never "proven non-media".
	artifactVerifySegmentUnproven = "segment_unproven"
	// artifactVerifyIdentityMismatch: the strm file no longer names the work this
	// artifact row is registered for, or the registration has no coordinates to
	// check. A proof about that URL belongs to another work, so nothing is written.
	artifactVerifyIdentityMismatch = "identity_mismatch"
	// artifactVerifyContentChanged: the strm file no longer held the probed address
	// when the write was about to happen, so the proof cannot be recorded for it.
	artifactVerifyContentChanged = "content_changed"

	artifactKindStrm = "strm"

	// Entry shapes of a strm URL.
	artifactEntryStable = "stable" // /hls?tmdb=&type=&season=&ep=

	// Skip reasons: an artifact that was not probed. None of them is a failure;
	// a skip is "this pass did not observe it", which is exactly what the coverage
	// block has to keep separate from "it is broken".
	artifactSkipKind     = "kind"     // kind=mp4: L1 does not apply
	artifactSkipBudget   = "budget"   // --budget elapsed (before start or mid-probe)
	artifactSkipCanceled = "canceled" // the caller went away
	// artifactSkipManifestOnly: the address served a *valid* playlist with no media
	// segment (a master playlist, or an empty one), so a first-segment pass could
	// not go deeper. Variant selection belongs to the playback entry; the honest
	// answer is "only the manifest was checked", not "broken" and not "verified".
	artifactSkipManifestOnly = "manifest_only"
	// artifactSkipIdentityUnverified: the file holds an rk address but this row
	// cannot be tied to it (no recorded source locator to compare against).
	// Nothing is proven about *this* registration, so nothing is written.
	artifactSkipIdentityUnverified = "identity_unverified"
)

// maxStrmBytes bounds how much of a strm file is read. The whole file is one
// URL; anything past a few KB is already broken, and the cap keeps a damaged
// file from being loaded into memory.
const maxStrmBytes = 64 << 10

// artifactVerifyItem is the verdict for one artifact row. It is both a line of
// the human report and one element of --json.
type artifactVerifyItem struct {
	ArtifactID int64  `json:"artifact_id"`
	TMDBID     *int64 `json:"tmdb_id,omitempty"`
	Kind       string `json:"kind,omitempty"`
	// Path is the registry value byte for byte; nothing here rewrites it.
	Path string `json:"path"`
	URL  string `json:"url,omitempty"`
	// target is the exact address that was probed.
	target                              string
	registeredSeason, registeredEpisode int
	// EP is parsed out of the URL for reporting; it is never used to
	// re-resolve anything (the stored address is what gets probed).
	EP int `json:"ep,omitempty"`
	// Verified is true exactly when the L1 check passed.
	Verified bool `json:"verified"`
	// Entry is the strm URL shape that was found: the only shape today is
	// "stable" (the /hls?tmdb= work address). Empty when the file could not be
	// parsed into a known shape.
	Entry string `json:"entry,omitempty"`
	// TMDBID of a stable URL, plus its coordinates. These are parsed for the
	// report only; the stored address is what gets probed.
	StableTMDB int64  `json:"stable_tmdb_id,omitempty"`
	MediaType  string `json:"media_type,omitempty"`
	Season     int    `json:"season,omitempty"`
	// Depth is the depth this pass asked for; Stage is the stage the probe actually
	// reached (manifest / segment). A first_segment request whose /hls answered 503
	// reports depth=first_segment with stage=manifest.
	Depth string `json:"depth,omitempty"`
	Stage string `json:"stage,omitempty"`
	// Segments / SampledBytes / Media are the first-segment evidence.
	Segments     int    `json:"segments,omitempty"`
	SampledBytes int64  `json:"sampled_bytes,omitempty"`
	Media        string `json:"media,omitempty"`
	// ContentChanged is set when the strm file no longer holds the address this
	// pass probed (it was rewritten between the probe and the write). The proof
	// belongs to the old address, so nothing is written and the row is reported.
	ContentChanged bool `json:"content_changed,omitempty"`
	// Skipped marks an artifact this pass did not judge: kind=mp4, the run ran out
	// of budget, or it was canceled. A skipped row is neither verified nor failed
	// and is out of the VerifiedPct denominator.
	Skipped bool `json:"skipped,omitempty"`
	// SkipReason says why it was skipped (kind / budget / canceled).
	SkipReason string `json:"skip_reason,omitempty"`
	// Failure is one of the artifactVerify* classes; empty when Verified.
	Failure string `json:"failure,omitempty"`
	// Detail explains the class in human terms (never parsed by tools).
	Detail string `json:"detail,omitempty"`
	// Status is the final HTTP status of the probe (0 = no response).
	Status int `json:"status,omitempty"`
	// DurationMS is the probe cost (fetch + parse).
	DurationMS int64 `json:"duration_ms,omitempty"`
	// Applied is true when --apply actually wrote verified_at for this row.
	Applied bool `json:"applied,omitempty"`
	// PreviousVerifiedAt is the verified_at the row had before this pass. It
	// separates "never worked" from "worked, now broken": the second one is a
	// regression worth alerting on, the first is a source that needs re-picking.
	PreviousVerifiedAt *int64 `json:"previous_verified_at,omitempty"`
}

// artifactVerifyFailures breaks the failures down by class. All four required
// classes are always present in --json, even when zero, so a consumer can read
// a fixed set of keys.
type artifactVerifyFailures struct {
	Loopback         int `json:"loopback"`
	HTTP4xx          int `json:"http_4xx"`
	HTTP5xx          int `json:"http_5xx"`
	BadManifest      int `json:"bad_manifest"`
	Timeout          int `json:"timeout"`
	Unreachable      int `json:"unreachable"`
	Unreadable       int `json:"unreadable"`
	SampleFailed     int `json:"sample_failed"`
	NotMedia         int `json:"not_media"`
	SegmentUnproven  int `json:"segment_unproven"`
	IdentityMismatch int `json:"identity_mismatch"`
	ContentChanged   int `json:"content_changed"`
}

// add counts one failure class.
func (f *artifactVerifyFailures) add(class string) {
	switch class {
	case artifactVerifyLoopback:
		f.Loopback++
	case artifactVerifyHTTP4xx:
		f.HTTP4xx++
	case artifactVerifyHTTP5xx:
		f.HTTP5xx++
	case artifactVerifyBadManifest:
		f.BadManifest++
	case artifactVerifyTimeout:
		f.Timeout++
	case artifactVerifyUnreachable:
		f.Unreachable++
	case artifactVerifyUnreadable:
		f.Unreadable++
	case artifactVerifySampleFailed:
		f.SampleFailed++
	case artifactVerifyNotMedia:
		f.NotMedia++
	case artifactVerifySegmentUnproven:
		f.SegmentUnproven++
	case artifactVerifyIdentityMismatch:
		f.IdentityMismatch++
	case artifactVerifyContentChanged:
		f.ContentChanged++
	}
}

// artifactVerifyReport is the `rk artifact verify` document: both the human
// report and the --json payload.
//
// The two halves of the numbers are deliberately separate:
//   - Total / Verified / Failed / Skipped / VerifiedPct describe *this run*;
//   - Stale / NeverVerified / StaleAfter describe the artifact table before
//     this run (Stale / NeverVerified use exactly the `rk doctor` verify
//     semantics) and, for StaleAfter, the projection after the writes.
//
// VerifiedPct = Verified / (Total - Skipped) * 100.
type artifactVerifyReport struct {
	verifiedWrites int
	failureEvents  int

	DryRun      bool   `json:"dry_run"`
	Kind        string `json:"kind,omitempty"`
	TitleID     int64  `json:"title_id,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	Concurrency int    `json:"concurrency"`
	TimeoutMS   int64  `json:"timeout_ms"`
	TTLDays     int    `json:"ttl_days"`

	Total    int `json:"total"`
	Verified int `json:"verified"`
	Failed   int `json:"failed"`
	// Skipped counts artifacts L1 cannot judge (kind=mp4). They are neither
	// verified nor failed and they are not in the VerifiedPct denominator.
	Skipped     int     `json:"skipped"`
	VerifiedPct float64 `json:"verified_pct"`

	// Stale / NeverVerified are this-run-start counts over the examined rows,
	// using `rk doctor`'s TTL criterion: last evidence = verified_at, else written_at;
	// older than ttl_days (or no timestamp at all) = stale.
	Stale         int `json:"stale"`
	NeverVerified int `json:"never_verified"`
	// StaleAfter is the same count projected after this run's verified_at
	// writes (dry-run: what --apply would produce).
	StaleAfter int `json:"stale_after"`

	Failures  artifactVerifyFailures `json:"failures"`
	ElapsedMS int64                  `json:"elapsed_ms"`
	Items     []artifactVerifyItem   `json:"items"`
	Warnings  []string               `json:"warnings,omitempty"`
	Note      string                 `json:"note"`

	// Depth is the depth this pass was asked for; Entries counts the strm shapes it
	// found, so "verified" can be read against what was actually covered.
	Depth   string                   `json:"depth"`
	Entries artifactVerifyEntryCount `json:"entries"`
	// Skips splits the skipped rows by reason (kind / budget / canceled).
	Skips artifactVerifySkipCount `json:"skips"`
	// Coverage is the query evidence of a spot check: how much of the filtered
	// table this pass looked at, the observation window it started from, and
	// whether the budget or a cancellation ended it early.
	Coverage artifactVerifyCoverage `json:"coverage"`
}

// artifactVerifyEntryCount counts the strm shapes found in this pass.
type artifactVerifyEntryCount struct {
	Stable int `json:"stable"`
	// Other is a strm whose URL names no known shape (a raw m3u8, a hand-edited
	// URL). It is reported, not silently folded into stable.
	Other int `json:"other"`
}

// artifactVerifySkipCount splits skipped rows by reason.
type artifactVerifySkipCount struct {
	Kind     int `json:"kind"`
	Budget   int `json:"budget"`
	Canceled int `json:"canceled"`
	// ManifestOnly: a valid playlist with no media segment (master / empty) at
	// first_segment depth. Variant selection is the playback entry's job.
	ManifestOnly int `json:"manifest_only"`
	// IdentityUnverified: the strm holds the stable shape but this row cannot be
	// tied to it (no recorded source locator to check).
	IdentityUnverified int `json:"identity_unverified"`
}

// artifactVerifyCoverage is the bounded-spot-check evidence block.
//
// A spot check is only meaningful with its scope: which rows were candidates,
// how many were examined, the observation window (oldest/newest verified_at among
// the examined rows before this pass), and whether a budget or cancellation cut
// the pass short. None of it changes a title state.
type artifactVerifyCoverage struct {
	Order string `json:"order"`
	// Candidates is how many rows the filter matched before --limit; Examined is
	// how many this pass actually attempted (probed).
	Candidates int `json:"candidates"`
	Examined   int `json:"examined"`
	// NeverVerified / OldestVerifiedAt / NewestVerifiedAt describe the examined set
	// as it was before this pass: 0 / nil mean "no evidence at all".
	NeverVerified    int    `json:"never_verified"`
	OldestVerifiedAt *int64 `json:"oldest_verified_at,omitempty"`
	NewestVerifiedAt *int64 `json:"newest_verified_at,omitempty"`
	// BudgetMS is --budget in milliseconds (0 = unlimited); BudgetHit /
	// Canceled are true when the pass stopped early for that reason, which is
	// what keeps "not checked" apart from "broken".
	BudgetMS  int64 `json:"budget_ms,omitempty"`
	BudgetHit bool  `json:"budget_hit,omitempty"`
	Canceled  bool  `json:"canceled,omitempty"`
	// CursorMode is "id" when this pass can be resumed (--order id) and "none"
	// otherwise. The due order is a single-round priority view and deliberately has
	// no cursor: its ORDER BY is (never-verified, verified_at, id) while a cursor
	// would have to be an id, so resuming would starve every lower id.
	CursorMode string `json:"cursor_mode,omitempty"`
	// Next is the continuation cursor of an id-order pass: pass it back as
	// `--after` to resume after the contiguous processed prefix. It is empty
	// together with CycleComplete, which means the walk reached the end of the
	// table and the next run starts over (that is how a permanently failing row is
	// retried without ever pinning the head).
	Next          string `json:"next,omitempty"`
	CycleComplete bool   `json:"cycle_complete,omitempty"`
}

// artifactVerifier runs one re-verification pass. It owns no state that
// survives the pass.
type artifactVerifier struct {
	files artifactFiles
	probe func(ctx context.Context, target string) (play.PlaylistCheck, error)
	// depth is how deep probe went; it seeds every item's Depth field and the
	// report, so the caller can tell a manifest pass from a segment-measured one.
	depth play.VerifyDepth
	// now is time.Now in production, fixed in tests.
	now func() time.Time
	// concurrency caps simultaneous probes (never 0).
	concurrency int
	// timeout bounds one probe.
	timeout time.Duration
	// deadline bounds the whole pass (--budget). The zero value means unlimited.
	// Rows not started when it passes are skipped with reason "budget"; probes
	// already in flight are canceled at the deadline and also become
	// skipped(budget), because the pass advertises a whole-pass budget.
	deadline time.Time
}

// verify classifies and probes every artifact, preserving input order.
//
// The cheap, local judgments (kind, file, URL shape, loopback host, source
// locator) run first because they are free and because loopback is exactly the
// case where probing would be wasteful or meaningless: a loopback strm would
// "work" on the machine that wrote it and still be a black screen on the TV, so
// it must never be recorded as verified.
func (v *artifactVerifier) verify(ctx context.Context, artifacts []registry.Artifact) []artifactVerifyItem {
	items := make([]artifactVerifyItem, len(artifacts))
	passCtx := ctx
	if !v.deadline.IsZero() {
		bounded, cancel := context.WithDeadline(ctx, v.deadline)
		defer cancel()
		passCtx = bounded
	}

	concurrency := v.concurrency
	if concurrency <= 0 {
		concurrency = 1
	}
	// Ordered dispatch: jobs is FIFO and every worker pulls from it, so rows are
	// *started* in the order the query returned them (which is id order for the
	// resumable walk). Spawning one goroutine per row and letting them race for a
	// semaphore looked equivalent but was not: with --concurrency 1 the third row
	// could win the semaphore first, so "the first row of the page" was never the
	// first row probed. Completions may still interleave; the continuation cursor
	// comes from the contiguous processed prefix, never from completion order.
	jobs := make(chan int, concurrency)
	var wait sync.WaitGroup
	for worker := 0; worker < concurrency; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range jobs {
				item := newArtifactVerifyItem(artifacts[index])
				// Checked at pickup, which is when a row really starts: a row the
				// budget never reached is skipped (never failed), and the cursor
				// logic keeps it in front of the next run.
				if reason, detail := v.exhausted(ctx); reason != "" {
					items[index] = artifactVerifySkip(item, reason, detail)
					continue
				}
				item = v.classify(passCtx, artifacts[index], item)
				if reason, detail := v.exhausted(ctx); reason != "" {
					items[index] = artifactVerifySkip(item, reason, detail)
					continue
				}
				if item.Failure == "" && !item.Skipped {
					v.probeItem(ctx, passCtx, &item)
				}
				items[index] = item
			}
		}()
	}
	for index := range artifacts {
		select {
		case jobs <- index:
		case <-ctx.Done():
			items[index] = artifactVerifySkip(newArtifactVerifyItem(artifacts[index]), artifactSkipCanceled,
				"pass canceled before probe")
		}
	}
	close(jobs)
	wait.Wait()
	return items
}

// exhausted reports whether a row must be skipped instead of probed: the caller
// canceled the pass, or the --budget elapsed. The detail is operator-facing text,
// so a skipped row never reads as a broken one.
func (v *artifactVerifier) exhausted(ctx context.Context) (reason, detail string) {
	select {
	case <-ctx.Done():
		return artifactSkipCanceled, "pass canceled before probe"
	default:
	}
	if !v.deadline.IsZero() && !v.now().Before(v.deadline) {
		return artifactSkipBudget, "time budget exhausted before probe"
	}
	return "", ""
}

func newArtifactVerifyItem(artifact registry.Artifact) artifactVerifyItem {
	return artifactVerifyItem{
		ArtifactID:        artifact.ID,
		registeredSeason:  intOrZero(artifact.Season),
		registeredEpisode: intOrZero(artifact.Episode),
		TMDBID:            artifact.TMDBID,
		Kind:              registryString(artifact.Kind),
		Path:              registryString(artifact.Path),
	}
}

func artifactVerifySkip(item artifactVerifyItem, reason, detail string) artifactVerifyItem {
	item.Skipped, item.Verified = true, false
	item.SkipReason, item.Failure, item.Detail = reason, "", detail
	return item
}

// classify fills everything that can be decided without a network request.
func (v *artifactVerifier) classify(ctx context.Context, artifact registry.Artifact, item artifactVerifyItem) artifactVerifyItem {
	kind := strings.ToLower(strings.TrimSpace(item.Kind))
	if kind != "" && kind != artifactKindStrm {
		// Not a failure: an mp4 is a real file, and there is no playlist to
		// fetch. Counting it as failed would silently deflate the verified share.
		item.Skipped = true
		item.SkipReason = artifactSkipKind
		item.Detail = fmt.Sprintf("kind=%s: only STRM playlists can be probed", kind)
		return item
	}

	if item.Path == "" {
		return artifactVerifyFail(item, artifactVerifyUnreadable, "empty artifact.path")
	}
	body, err := v.files.read(item.Path, maxStrmBytes)
	if err != nil {
		return artifactVerifyFail(item, artifactVerifyUnreadable, fmt.Sprintf("read STRM: %v", err))
	}
	target := firstNonEmptyLine(body)
	if target == "" {
		return artifactVerifyFail(item, artifactVerifyUnreadable, "empty STRM file")
	}
	item.target = target
	parsed, err := url.Parse(target)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return artifactVerifyFail(item, artifactVerifyUnreadable, "expected an absolute HTTP or HTTPS URL")
	}

	// The strm's shape and coordinates come from internal/libraryfile — the same
	// parser the reconcile uses — instead of a second hand-rolled query reader here.
	// ParseStrmIdentity additionally recognises the stable movie address, which
	// ParseStrmContent leaves unknown on purpose (episode-level reconcile has
	// nothing to check on a movie).
	ownership := libraryfile.ParseStrmIdentity(body)
	switch ownership.Shape {
	case libraryfile.ShapeStable:
		item.Entry = artifactEntryStable
		item.StableTMDB = ownership.TMDBID
		item.MediaType = ownership.MediaType
		item.Season = ownership.Season
		item.EP = ownership.Episode
		if item.MediaType == "" {
			item.MediaType = "tv"
		}
		item.URL = fmt.Sprintf("%s://%s/hls?tmdb=%d&type=%s", parsed.Scheme, parsed.Host, item.StableTMDB, item.MediaType)
		if item.MediaType == "tv" {
			item.URL += fmt.Sprintf("&season=%d&ep=%d", item.Season, item.EP)
		}
	default:
		// Neither documented shape: a raw m3u8, a hand-edited URL, or another
		// tool's address. It must not masquerade as one of the two confirmed
		// entries, and this row cannot be tied to it, so it is reported as
		// unverified instead of being probed and possibly recorded as proven.
		item.Skipped = true
		item.SkipReason = artifactSkipIdentityUnverified
		item.URL = rklog.RedactURL(parsed)
		item.Detail = "cannot confirm ownership without a supported TMDB playback URL"
		return item
	}

	// Loopback first: the address may be perfectly alive on this host and still
	// be unreachable from the TV, so "the probe succeeded" would be the wrong
	// answer here (production had 299 strm files in exactly this shape).
	host := strings.Trim(parsed.Hostname(), "[]")
	if strings.EqualFold(host, "localhost") || isLoopbackHost(host) {
		return artifactVerifyFail(item, artifactVerifyLoopback,
			fmt.Sprintf("loopback address (%s) is unreachable from other devices. Rewrite the STRM file", parsed.Host))
	}

	// The last cheap check before spending a network request: does the file still
	// name *this* registration? A proof about another work's URL must never be
	// written to this row.
	class, detail := artifactIdentityGate(artifact, ownership)
	if class != "" {
		return artifactVerifyFail(item, class, detail)
	}
	return item
}

// artifactIdentityGate checks the file's coordinates against its registration.
func artifactIdentityGate(artifact registry.Artifact, ownership libraryfile.Ownership) (class, detail string) {
	tmdbID := int64(0)
	if artifact.TMDBID != nil {
		tmdbID = *artifact.TMDBID
	}
	if tmdbID != ownership.TMDBID {
		return artifactVerifyIdentityMismatch, fmt.Sprintf(
			"STRM points to tmdb=%d, registered tmdb=%d",
			ownership.TMDBID, tmdbID)
	}
	if ownership.MediaType == "movie" {
		if artifact.Season != nil || artifact.Episode != nil {
			return artifactVerifyIdentityMismatch, fmt.Sprintf(
				"STRM points to a movie, registered S%02dE%02d",
				intOrZero(artifact.Season), intOrZero(artifact.Episode))
		}
		return "", ""
	}
	if artifact.Season == nil || artifact.Episode == nil {
		return artifactVerifyIdentityMismatch, fmt.Sprintf(
			"STRM points to tmdb=%d S%02dE%02d, registration lacks episode coordinates",
			ownership.TMDBID, ownership.Season, ownership.Episode)
	}
	if *artifact.Season != ownership.Season || *artifact.Episode != ownership.Episode {
		return artifactVerifyIdentityMismatch, fmt.Sprintf(
			"STRM points to S%02dE%02d, registered S%02dE%02d",
			ownership.Season, ownership.Episode, *artifact.Season, *artifact.Episode)
	}
	return "", ""
}

// intOrZero reads a nullable int as a plain int for messages.
func intOrZero(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// probeItem runs the L1 check for one classified item and turns the outcome
// into a verdict. It never writes anything.
//
// The budget is a whole-pass budget: the probe context is bounded by the smaller
// of --timeout and the remaining --budget, and a probe that the *budget* cut is
// reported as skipped(budget) — the artifact was not judged, so it must not read
// as broken or as a timeout of its own.
func (v *artifactVerifier) probeItem(parent, pass context.Context, item *artifactVerifyItem) {
	timeout := v.timeout
	if timeout <= 0 {
		timeout = defaultArtifactVerifyTimeout
	}
	if v.probe == nil {
		*item = artifactVerifyFail(*item, artifactVerifyUnreachable, "missing playlist probe")
		return
	}
	attempt := func() (play.PlaylistCheck, error) {
		ctx, cancel := context.WithTimeout(pass, timeout)
		defer cancel()
		return v.probe(ctx, item.target)
	}
	check, err := attempt()
	if err != nil && pass.Err() == nil && transientProbeFailure(check, err) {
		select {
		case <-pass.Done():
		case <-time.After(100 * time.Millisecond):
			if changed, detail := v.files.contentChangedSince(item); changed {
				item.ContentChanged = true
				*item = artifactVerifyFail(*item, artifactVerifyContentChanged, detail)
				return
			}
			if pass.Err() == nil {
				check, err = attempt()
			}
		}
	}
	item.Status = check.Status
	item.DurationMS = check.Duration.Milliseconds()
	item.Depth = string(check.Depth)
	item.Stage = string(check.Stage)
	item.Segments = check.Segments
	item.SampledBytes = check.SampledBytes
	item.Media = check.Media
	// A peer can cancel the pass and still return a complete response from its
	// buffered transport. Cancellation wins over that apparent success, matching
	// the err != nil path below and preventing a later identity re-check from
	// misreporting the row as identity_unverified.
	if parent.Err() != nil {
		*item = artifactVerifySkip(*item, artifactSkipCanceled, "pass canceled during probe")
		return
	}
	if pass.Err() != nil {
		*item = artifactVerifySkip(*item, artifactSkipBudget, "time budget expired during probe")
		return
	}
	if err == nil {
		item.Verified = true
		return
	}

	// Classify by the stage the probe actually reached, not by the depth it was
	// asked for: a first_segment request whose /hls answer was 503 is a manifest
	// failure, and a valid master playlist is not a broken manifest.
	if check.Stage != play.VerifyStageSegment {
		switch {
		case errors.Is(err, play.ErrPlaylistNotMedia):
			// Legitimate playlist, nothing to sample (master / empty). Variant
			// selection belongs to the playback entry, so this pass reports that it
			// only got as far as the manifest — never a first-segment success.
			item.Skipped = true
			item.SkipReason = artifactSkipManifestOnly
			item.Verified = false
			item.Failure = ""
			item.Detail = "master or empty playlist, no media segment sampled"
			return
		case errors.Is(err, play.ErrHTMLManifest):
			*item = artifactVerifyFail(*item, artifactVerifyBadManifest, "expected HLS playlist, received HTML")
			return
		case errors.Is(err, play.ErrBadPlaylist):
			*item = artifactVerifyFail(*item, artifactVerifyBadManifest, "invalid HLS playlist")
			return
		case check.Status >= 500:
			*item = artifactVerifyFail(*item, artifactVerifyHTTP5xx, fmt.Sprintf("HTTP %d", check.Status))
			return
		case check.Status >= 400:
			*item = artifactVerifyFail(*item, artifactVerifyHTTP4xx, fmt.Sprintf("HTTP %d", check.Status))
			return
		case isProbeTimeout(err):
			*item = artifactVerifyFail(*item, artifactVerifyTimeout,
				fmt.Sprintf("probe timed out (%s)", timeout.Round(time.Millisecond)))
			return
		case check.Status > 0:
			*item = artifactVerifyFail(*item, artifactVerifyBadManifest, fmt.Sprintf("invalid playlist response (HTTP %d)", check.Status))
			return
		default:
			*item = artifactVerifyFail(*item, artifactVerifyUnreachable, "playlist request failed")
			return
		}
	}

	// Stage == segment: the manifest was fine, the first segment was not.
	switch {
	case errors.Is(err, play.ErrNotMedia):
		*item = artifactVerifyFail(*item, artifactVerifyNotMedia, "first segment is not media")
	case errors.Is(err, play.ErrSegmentUnproven):
		// Bytes arrived but match no container (ciphertext or an unknown format).
		// Insufficient evidence: not a verification, and not "proven non-media".
		*item = artifactVerifyFail(*item, artifactVerifySegmentUnproven, "unrecognized or encrypted first segment")
	case isProbeTimeout(err):
		*item = artifactVerifyFail(*item, artifactVerifySampleFailed,
			fmt.Sprintf("first segment timed out (%s)", timeout.Round(time.Millisecond)))
	default:
		*item = artifactVerifyFail(*item, artifactVerifySampleFailed, "cannot read first segment")
	}
}

// artifactVerifyFail stamps a failure verdict while keeping the coordinates
// already parsed.
func artifactVerifyFail(item artifactVerifyItem, class, detail string) artifactVerifyItem {
	item.Verified = false
	item.Failure = class
	item.Detail = detail
	return item
}

// isLoopbackHost reports whether a URL host can only be reached from the
// machine that wrote it.
func isLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	ip := net.ParseIP(host)
	return ip.IsLoopback() || ip.IsUnspecified() || (ip == nil && numericHost.MatchString(host)) || host == "localhost" || strings.HasSuffix(host, ".localhost")
}

func transientProbeFailure(check play.PlaylistCheck, err error) bool {
	var response interface{ HTTPStatus() int }
	if errors.As(err, &response) {
		return response.HTTPStatus() >= 500 && response.HTTPStatus() < 600
	}
	if check.Status >= 400 {
		return check.Status >= 500 && check.Status < 600
	}
	return isProbeTimeout(err)
}

func isProbeTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type artifactFiles struct {
	guard      *libraryfile.RootGuard
	storedRoot string
}

func newArtifactFiles(mediaRoot, storedRoot string) (artifactFiles, error) {
	if storedRoot != "" {
		storedRoot = filepath.Clean(storedRoot)
		if !filepath.IsAbs(storedRoot) || filepath.Dir(storedRoot) == storedRoot {
			return artifactFiles{}, invalidArgument("--stored-root must be absolute and cannot be the filesystem root")
		}
	}
	guard, err := libraryfile.NewRootGuard(mediaRoot)
	if err != nil {
		return artifactFiles{}, fmt.Errorf("check --media-root or fntv.media_root: %w", err)
	}
	if filepath.Dir(guard.Real()) == guard.Real() {
		return artifactFiles{}, invalidArgument("media root cannot be the filesystem root")
	}
	return artifactFiles{guard, storedRoot}, nil
}

func (files artifactFiles) read(path string, limit int64) (string, error) {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == ".." {
			return "", errors.New("registered path contains a parent directory reference")
		}
	}
	g := files.guard
	local, reason := lifecycle.ResolveArtifactPath(path, g.Lexical(), g.Real(), files.storedRoot)
	if reason != "" {
		return "", errors.New(reason)
	}
	file, err := g.OpenRegular(local)
	if err != nil {
		return "", err
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(body)) > limit {
		return "", fmt.Errorf("strm exceeds %d bytes", limit)
	}
	return string(body), g.Check()
}

// firstNonEmptyLine returns the trimmed first non-empty line: a strm holds one
// URL, and some editors leave CRLF or a trailing newline behind.
func firstNonEmptyLine(body string) string {
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line != "" {
			return line
		}
	}
	return ""
}

// registryString reads a nullable column as a plain string.
func registryString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

// artifactVerifyTTLCounts computes the doctor-shaped staleness counts for the
// examined rows: Stale and NeverVerified as they are now, StaleAfter with
// verified_at advanced to now for the rows this pass verified.
//
// It deliberately repeats reconcileVerifyVisibility's criterion (verified_at, else
// written_at; no timestamp = stale) instead of importing lifecycle: that
// function is unexported, and `rk doctor`'s number is the one this must agree
// with, so the formula is pinned by tests on both sides.
func artifactVerifyTTLCounts(artifacts []registry.Artifact, items []artifactVerifyItem, ttlDays int, now int64) (stale, neverVerified, staleAfter int) {
	if ttlDays <= 0 {
		ttlDays = 7
	}
	cutoff := now - int64(ttlDays)*86400
	for i, artifact := range artifacts {
		if artifact.VerifiedAt == nil {
			neverVerified++
		}
		if !artifactFresh(artifact.VerifiedAt, artifact.WrittenAt, cutoff) {
			stale++
		}

		verifiedAt := artifact.VerifiedAt
		if i < len(items) && items[i].Verified {
			fresh := now
			verifiedAt = &fresh
		}
		if !artifactFresh(verifiedAt, artifact.WrittenAt, cutoff) {
			staleAfter++
		}
	}
	return stale, neverVerified, staleAfter
}

// artifactFresh is the TTL criterion shared with `rk doctor`.
func artifactFresh(verifiedAt, writtenAt *int64, cutoff int64) bool {
	switch {
	case verifiedAt != nil:
		return *verifiedAt >= cutoff
	case writtenAt != nil:
		return *writtenAt >= cutoff
	default:
		return false
	}
}

// artifactVerifyOrder maps the --order spelling onto a store order. The two
// values are a closed set: a typo must not silently fall back to id order,
// because that would make a "spot check" re-check the same rows every night.
func artifactVerifyOrder(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "due", "verify_due":
		return store.ArtifactOrderVerifyDue, nil
	case "id":
		return store.ArtifactOrderID, nil
	default:
		return "", fmt.Errorf("invalid --order %q (expected due or id)", raw)
	}
}

// artifactVerifyOrderLabel renders the order for the report.
func artifactVerifyOrderLabel(order string) string {
	if order == store.ArtifactOrderID {
		return "id"
	}
	return "due"
}

// artifactVerifyObservedWindow folds one examined row's pre-pass evidence into
// the coverage window: how many examined rows had never been verified, and the
// oldest / newest verified_at among the rest.
func artifactVerifyObservedWindow(
	artifact registry.Artifact,
	neverVerified int,
	oldest, newest *int64,
) (int, *int64, *int64) {
	if artifact.VerifiedAt == nil {
		return neverVerified + 1, oldest, newest
	}
	value := *artifact.VerifiedAt
	if oldest == nil || value < *oldest {
		copied := value
		oldest = &copied
	}
	if newest == nil || value > *newest {
		copied := value
		newest = &copied
	}
	return neverVerified, oldest, newest
}

// artifactVerifyParseCursor reads `--after`: the artifact id a bounded pass
// reported as its continuation point. An empty value means "start from the
// beginning" (that is what a cron does after coverage.cycle_complete).
//
// The id is the cursor, not the verify_due sort key: a failing row never advances
// verified_at and a verified row moves to a new sort position, so a key-based
// cursor would either pin the head or skip rows.
func artifactVerifyParseCursor(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid artifact ID for --after %q (use coverage.next)", raw)
	}
	return id, nil
}

// artifactVerifyNextCursor decides how the next bounded pass resumes.
//
// Only the id order is resumable. The due order is a *single-round priority*
// view — "look at the least recently verified rows first" — and a cursor over it
// would be unsound: the ORDER BY is (never-verified, verified_at, id) while the
// cursor is an id, so a high-id never-verified row would be examined first and a
// `id > cursor` page would then be empty, starving every lower id. Due therefore
// reports no cursor at all, and the CLI refuses `--after` with it.
//
// In id mode the rows come back in id order and the cursor advances only over the
// **contiguous processed prefix** of the page:
//
//   - "processed" means this pass produced a verdict (verified or failed) or a
//     verdict-shaped skip (kind / manifest_only / identity_unverified). Rows
//     skipped for budget or cancellation break the prefix.
//   - That is what keeps concurrency honest: with out-of-order completions the
//     cursor must not jump to the highest finished id and skip the slower rows in
//     front of it.
//   - A page shorter than --limit only completes the cycle when the whole page was
//     processed; a budget cut in the tail keeps the cursor at the prefix, so the
//     unexamined tail is not dropped.
func artifactVerifyNextCursor(
	order string,
	artifacts []registry.Artifact,
	items []artifactVerifyItem,
	limit int,
) (cycleComplete bool, next string) {
	if order != store.ArtifactOrderID {
		// Due: single-round priority, no cursor, no cross-round coverage promise.
		return false, ""
	}
	if len(artifacts) == 0 {
		return true, ""
	}
	prefix := -1
	for i := range artifacts {
		if !artifactVerifyRowProcessed(items, i) {
			break
		}
		prefix = i
	}
	if prefix < 0 {
		// Nothing processed yet: keep whatever cursor the caller used.
		return false, ""
	}
	pageComplete := limit <= 0 || len(artifacts) < limit
	if pageComplete && prefix == len(artifacts)-1 {
		// The walk reached the end of the table: the next run starts over, which is
		// how failing rows are retried once per cycle.
		return true, ""
	}
	return false, strconv.FormatInt(artifacts[prefix].ID, 10)
}

// artifactVerifyRowProcessed reports whether this pass produced a verdict for the
// row at index i (see artifactVerifyNextCursor).
func artifactVerifyRowProcessed(items []artifactVerifyItem, i int) bool {
	if i < 0 || i >= len(items) {
		return false
	}
	item := items[i]
	if !item.Skipped {
		return true
	}
	switch item.SkipReason {
	case artifactSkipBudget, artifactSkipCanceled:
		return false
	default:
		// kind / manifest_only / identity_unverified: a verdict about this row that
		// this pass is not going to change by looking again right away.
		return true
	}
}

// contentChangedSince re-reads the strm file and reports whether it
// still holds the exact line this pass probed.
//
// The comparison is the raw target (host/path/query), never the redacted display
// form: redaction deliberately drops the query, and the query is where the work and
// episode live, so a redacted comparison would treat every /hls address as the same
// one. A file that became unreadable or empty counts as changed — the proof was
// about content that no longer exists.
func (files artifactFiles) contentChangedSince(item *artifactVerifyItem) (bool, string) {
	body, err := files.read(item.Path, maxStrmBytes)
	if err != nil {
		return true, fmt.Sprintf("reread STRM before writing: %v", err)
	}
	if line := firstNonEmptyLine(body); line != item.target {
		return true, "target changed after probe"
	}
	return false, ""
}
