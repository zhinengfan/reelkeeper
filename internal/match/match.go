package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
	"github.com/zhinengfan/reelkeeper/internal/tmdb"
)

// The decision kinds produced by matching
// live in internal/registry so the consumer (internal/queue.validKinds) cannot
// drift from the producer.
const (
	KindMatchAmbiguous = registry.KindMatchAmbiguous
	KindNoMatch        = registry.KindNoMatch
)

// Outcome source values.
const (
	SourceCorrection = "correction"
	SourceAlias      = "alias"
	SourceTMDB       = "tmdb_auto"
	SourceQueued     = "queued"
)

// Outcome is the result of one Run.
type Outcome struct {
	TmdbID     int64   `json:"tmdb_id,omitempty"`
	Source     string  `json:"source"`
	Score      float64 `json:"score"`
	QueueID    int64   `json:"queue_id,omitempty"`
	Kind       string  `json:"kind,omitempty"`
	Candidates int     `json:"candidates,omitempty"`
	// Transitioned reports that this Run performed Discovered → Matched.
	// Callers that deliver webhooks use it to avoid announcing a
	// transition an earlier run already announced.
	Transitioned bool `json:"transitioned,omitempty"`
}

// QueuePayload is the JSON stored in decision_queue.payload. Keeping it typed
// is what lets `rk match confirm` recover the raw title without guessing.
type QueuePayload struct {
	RawTitle   string           `json:"raw_title"`
	TMDBID     int64            `json:"tmdb_id,omitempty"` // Discovery row on lifecycle-produced decisions.
	Year       int              `json:"year,omitempty"`
	MediaType  string           `json:"media_type,omitempty"`
	Normalized string           `json:"normalized,omitempty"`
	AutoAccept float64          `json:"auto_accept_score,omitempty"`
	Candidates []QueueCandidate `json:"candidates,omitempty"`
}

// QueueCandidate is one scored candidate kept for the human/AI decision.
type QueueCandidate struct {
	ID           int64    `json:"id"`
	Name         string   `json:"name"`
	OriginalName string   `json:"original_name,omitempty"`
	Year         int      `json:"year,omitempty"`
	Origin       []string `json:"origin,omitempty"`
	Score        float64  `json:"score"`
	Reason       string   `json:"reason,omitempty"`
}

// DecodeQueuePayload reads one decision payload.
func DecodeQueuePayload(payload *string) (QueuePayload, error) {
	if payload == nil || strings.TrimSpace(*payload) == "" {
		return QueuePayload{}, errors.New("decision has an empty payload")
	}
	var decoded struct {
		QueuePayload
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(*payload), &decoded); err != nil {
		return QueuePayload{}, fmt.Errorf("decode decision payload: %w", err)
	}
	if strings.TrimSpace(decoded.RawTitle) == "" {
		decoded.RawTitle = strings.TrimSpace(decoded.Name)
	}
	if decoded.RawTitle == "" {
		return QueuePayload{}, errors.New("decision payload has no raw_title")
	}
	return decoded.QueuePayload, nil
}

// Matcher wires the rule engine, TMDB and registry together.
type Matcher struct {
	engine    *rules.Engine
	client    *tmdb.Client
	store     *store.Store
	mediaType string
}

// New builds a Matcher. client may be nil for confirm-only paths; store may be
// nil only in pure scoring tests.
func New(engine *rules.Engine, client *tmdb.Client, registry *store.Store) *Matcher {
	return &Matcher{engine: engine, client: client, store: registry, mediaType: rules.MediaTypeTV}
}

// SetMediaType selects the TMDB search endpoint (tv or movie).
func (m *Matcher) SetMediaType(mediaType string) error {
	switch mediaType {
	case "", rules.MediaTypeTV:
		m.mediaType = rules.MediaTypeTV
	case rules.MediaTypeMovie:
		m.mediaType = rules.MediaTypeMovie
	default:
		return fmt.Errorf("media type %q must be tv or movie", mediaType)
	}
	return nil
}

// Run executes the deterministic pipeline in strict order:
//
//  1. corrections.yaml regex   → adopt, zero network, zero cost
//  2. alias table exact match  → adopt, zero network
//  3. TMDB search + scoring    → adopt above threshold, else queue
//
// Only step 3 may touch the network.
func (m *Matcher) Run(ctx context.Context, rawTitle string, year int) (*Outcome, error) {
	rawTitle = strings.TrimSpace(rawTitle)
	if rawTitle == "" {
		return nil, errors.New("match: raw title is empty")
	}
	if m.engine == nil {
		return nil, errors.New("match: rule engine is nil")
	}
	mediaType := m.mediaType
	if mediaType == "" {
		mediaType = rules.MediaTypeTV
	}
	query := titleQuery{name: rawTitle, year: year}

	// Step 1: corrections.yaml. The hit counter is the evidence that a rule
	// earns its keep; it lives in SQLite, never in the YAML.
	if correction, ok := m.engine.LookupCorrection(rawTitle, year); ok {
		correctionYear := correction.Year
		if correctionYear == 0 {
			correctionYear = year
		}
		link, err := m.linkTitle(ctx, query, correction.TMDBID, correction.EffectiveMediaType(),
			rawTitle, correctionYear, "", 0)
		if err != nil {
			return nil, fmt.Errorf("match %q via correction: %w", rawTitle, err)
		}
		if err := m.putAlias(ctx, rawTitle, correction.TMDBID, "correction "+correction.Pattern); err != nil {
			return nil, fmt.Errorf("match %q via correction: %w", rawTitle, err)
		}
		if m.store != nil {
			if err := m.store.IncrementCorrectionHit(ctx, correction.Pattern); err != nil {
				return nil, fmt.Errorf("match %q via correction: %w", rawTitle, err)
			}
		}
		return &Outcome{TmdbID: correction.TMDBID, Source: SourceCorrection, Score: 1.0,
			Transitioned: link.Transitioned}, nil
	}

	// Step 2: alias table. Also zero network.
	if m.store != nil {
		tmdbID, err := m.lookupAlias(ctx, query, mediaType)
		if err != nil {
			return nil, fmt.Errorf("match %q: %w", rawTitle, err)
		}
		if tmdbID > 0 {
			link, err := m.linkTitle(ctx, query, tmdbID, mediaType, rawTitle, year, "", 0)
			if err != nil {
				return nil, fmt.Errorf("match %q via alias: %w", rawTitle, err)
			}
			return &Outcome{TmdbID: tmdbID, Source: SourceAlias, Score: 1.0,
				Transitioned: link.Transitioned}, nil
		}
	}

	// Step 3: TMDB search + scoring. The only network call.
	if m.client == nil {
		return nil, fmt.Errorf("match %q: TMDB client is nil", rawTitle)
	}
	results, err := m.search(ctx, mediaType, rawTitle, year)
	if err != nil {
		return nil, fmt.Errorf("match %q: %w", rawTitle, err)
	}

	scored, autoAccept := ScoreAll(ctx, rawTitle, year, "", results, m.engine)
	if len(scored) == 0 {
		queueID, err := m.enqueue(ctx, KindNoMatch, rawTitle, year, mediaType, nil, autoAccept)
		if err != nil {
			return nil, fmt.Errorf("match %q: %w", rawTitle, err)
		}
		return &Outcome{Source: SourceQueued, Kind: KindNoMatch, QueueID: queueID}, nil
	}

	best := scored[0]
	if best.Score > autoAccept {
		origin := ""
		if len(best.Result.Origin) > 0 {
			origin = best.Result.Origin[0]
		}
		query.original = best.Result.OriginalName
		link, err := m.linkTitle(ctx, query, best.Result.ID, mediaType, best.Result.Name,
			best.Result.Year, origin, best.Result.Popularity)
		if err != nil {
			return nil, fmt.Errorf("match %q via TMDB: %w", rawTitle, err)
		}
		note := fmt.Sprintf("tmdb score=%.3f", best.Score)
		if err := m.putAlias(ctx, rawTitle, best.Result.ID, note); err != nil {
			return nil, fmt.Errorf("match %q via TMDB: %w", rawTitle, err)
		}
		return &Outcome{
			TmdbID:       best.Result.ID,
			Source:       SourceTMDB,
			Score:        best.Score,
			Transitioned: link.Transitioned,
		}, nil
	}

	queueID, err := m.enqueue(ctx, KindMatchAmbiguous, rawTitle, year, mediaType, scored, autoAccept)
	if err != nil {
		return nil, fmt.Errorf("match %q: %w", rawTitle, err)
	}
	return &Outcome{
		TmdbID:     best.Result.ID,
		Source:     SourceQueued,
		Score:      best.Score,
		QueueID:    queueID,
		Kind:       KindMatchAmbiguous,
		Candidates: len(scored),
	}, nil
}

// search dispatches to the endpoint that matches the requested media type.
func (m *Matcher) search(ctx context.Context, mediaType, title string, year int) ([]tmdb.Result, error) {
	if mediaType == rules.MediaTypeMovie {
		return m.client.SearchMovie(ctx, title, year)
	}
	return m.client.SearchTV(ctx, title, year)
}

type titleQuery struct {
	name, original string
	year           int
}

func (m *Matcher) lookupAlias(ctx context.Context, query titleQuery, mediaType string) (int64, error) {
	id, found, err := m.store.GetAlias(ctx, query.name)
	if err != nil || !found || id <= 0 {
		return 0, err
	}
	title, err := m.store.GetTitle(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return id, nil // A manually seeded alias can precede the title row.
	}
	if err != nil {
		return 0, err
	}
	if title.MediaType != mediaType || (query.year > 0 && title.Year != nil && *title.Year > 0 && *title.Year != query.year) {
		return 0, nil
	}
	return id, nil
}

// linkOutcome reports what linkTitle changed on the canonical title row.
type linkOutcome struct {
	// Created means a new title row was inserted.
	Created bool
	// Transitioned means Discovered → Matched ran during this call, so the
	// event stream gained exactly one title.matched event.
	Transitioned bool
}

// linkTitle creates the canonical title row or enriches an existing one and
// advances Discovered → Matched. It never rewrites a non-Discovered state.
//
// Two-step on purpose: a new row is inserted as
// Discovered and then moved by store.TransitionTitle, which writes the event in
// the same transaction. Inserting it directly as Matched is what made
// `titles:21 events:0` possible; state is never written by anything else.
func (m *Matcher) linkTitle(
	ctx context.Context,
	query titleQuery,
	tmdbID int64,
	mediaType, name string,
	year int,
	origin string,
	popularity float64,
) (linkOutcome, error) {
	var outcome linkOutcome
	if m.store == nil {
		return outcome, nil
	}
	now := time.Now().Unix()
	discoveredFrom := "manual"
	title := &registry.Title{
		TMDBID:         tmdbID,
		MediaType:      mediaType,
		State:          registry.StateDiscovered,
		DiscoveredFrom: &discoveredFrom,
		DiscoveredAt:   &now,
		UpdatedAt:      &now,
	}
	if name != "" {
		title.NameZH = &name
	}
	if year > 0 {
		title.Year = &year
	}
	if origin != "" {
		title.Origin = &origin
	}
	if popularity > 0 {
		title.Popularity = &popularity
	}

	current, err := m.store.GetTitle(ctx, tmdbID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return outcome, err
	}
	if current != nil && current.MediaType != mediaType {
		return outcome, fmt.Errorf("TMDB id %d is registered as %s, cannot match %s", tmdbID, current.MediaType, mediaType)
	}
	if err := m.rekeyDiscovery(ctx, query, mediaType, tmdbID); err != nil {
		return outcome, err
	}

	created, err := m.store.EnsureTitleMeta(ctx, title)
	if err != nil {
		return outcome, err
	}
	outcome.Created = created
	if original := strings.TrimSpace(query.original); original != "" && !strings.EqualFold(original, query.name) && !strings.EqualFold(original, name) {
		if err := m.store.AddOriginalName(ctx, original, tmdbID); err != nil {
			return outcome, fmt.Errorf("store original title: %w", err)
		}
	}

	current, err = m.store.GetTitle(ctx, tmdbID)
	if err != nil {
		return outcome, err
	}
	if current.State == registry.StateDiscovered {
		if err := m.store.TransitionTitle(ctx, tmdbID, registry.StateMatched); err != nil {
			return outcome, err
		}
		outcome.Transitioned = true
	}
	return outcome, nil
}

func (m *Matcher) rekeyDiscovery(ctx context.Context, query titleQuery, mediaType string, tmdbID int64) error {
	titles, err := m.store.ListTitlesMatching(ctx, []string{query.name}, query.year)
	if err != nil {
		return err
	}
	var tempID int64
	for _, title := range titles {
		if title.TMDBID >= 0 || title.MediaType != mediaType || title.State != registry.StateDiscovered {
			continue
		}
		if query.year == 0 && title.Year != nil && *title.Year > 0 {
			continue
		}
		if !hasTitleName(title, query.name) {
			continue
		}
		if tempID != 0 {
			return fmt.Errorf("multiple temporary %s titles match %q (%d)", mediaType, query.name, query.year)
		}
		tempID = title.TMDBID
	}
	if tempID == 0 {
		return nil
	}
	return m.store.RekeyTitle(ctx, tempID, tmdbID)
}

func hasTitleName(title registry.Title, name string) bool {
	return title.NameZH != nil && *title.NameZH == name || title.NameEN != nil && *title.NameEN == name
}

// putAlias records the raw title → TMDB ID mapping.
func (m *Matcher) putAlias(ctx context.Context, raw string, tmdbID int64, note string) error {
	if m.store == nil {
		return nil
	}
	return m.store.PutAlias(ctx, raw, tmdbID, note)
}

// enqueue writes one decision_queue row and returns its id.
func (m *Matcher) enqueue(
	ctx context.Context,
	kind, rawTitle string,
	year int,
	mediaType string,
	scored []Candidate,
	autoAccept float64,
) (int64, error) {
	if m.store == nil {
		return 0, errors.New("match: no store to record a pending decision")
	}
	payload := QueuePayload{
		RawTitle:   rawTitle,
		Year:       year,
		MediaType:  mediaType,
		Normalized: Normalize(rawTitle),
		AutoAccept: autoAccept,
	}
	for _, candidate := range scored {
		payload.Candidates = append(payload.Candidates, QueueCandidate{
			ID:           candidate.Result.ID,
			Name:         candidate.Result.Name,
			OriginalName: candidate.Result.OriginalName,
			Year:         candidate.Result.Year,
			Origin:       candidate.Result.Origin,
			Score:        candidate.Score,
			Reason:       candidate.Reason,
		})
	}
	queueID, err := m.store.PushDecision(ctx, kind, payload)
	if err != nil {
		return 0, fmt.Errorf("enqueue %s decision: %w", kind, err)
	}
	return queueID, nil
}

// ConfirmOptions are the inputs of `rk match confirm`.
type ConfirmOptions struct {
	QueueID   int64
	TMDBID    int64
	Note      string
	AddedBy   string
	MediaType string // optional override; otherwise the queue payload decides
}

// ConfirmOutcome reports the three closing actions individually so tests and
// scripts can see that none of them was skipped.
type ConfirmOutcome struct {
	QueueID           int64  `json:"queue_id"`
	TmdbID            int64  `json:"tmdb_id"`
	RawTitle          string `json:"raw_title"`
	TitleCreated      bool   `json:"title_created"`
	TitleState        string `json:"title_state"`
	AliasWritten      bool   `json:"alias_written"`
	CorrectionAdded   bool   `json:"correction_added"`
	CorrectionPattern string `json:"correction_pattern"`
}

// Confirm closes the loop: it updates the title, writes the
// alias, and appends a correction carrying added_by/added_at. Skipping the
// correction would make the queue grow forever; skipping the alias would lose
// the raw-title mapping; skipping the title update would leave the registry
// inconsistent. All three happen here.
func (m *Matcher) Confirm(ctx context.Context, opts ConfirmOptions) (*ConfirmOutcome, error) {
	if m.store == nil {
		return nil, errors.New("match confirm: store is nil")
	}
	if m.engine == nil {
		return nil, errors.New("match confirm: rule engine is nil")
	}
	if opts.QueueID <= 0 {
		return nil, errors.New("match confirm: queue id must be > 0")
	}
	if opts.TMDBID <= 0 {
		return nil, errors.New("match confirm: --tmdb must be > 0")
	}
	addedBy := strings.TrimSpace(opts.AddedBy)
	if addedBy == "" {
		addedBy = rules.AddedByHuman
	}
	if addedBy != rules.AddedByAI && addedBy != rules.AddedByHuman {
		return nil, fmt.Errorf("match confirm: --by %q must be ai or human", addedBy)
	}

	decision, err := m.store.GetDecision(ctx, opts.QueueID)
	if err != nil {
		return nil, fmt.Errorf("match confirm: %w", err)
	}
	if decision.ResolvedAt != nil {
		return nil, fmt.Errorf("match confirm: decision %d is already resolved", opts.QueueID)
	}
	if decision.Kind == nil || (*decision.Kind != KindMatchAmbiguous && *decision.Kind != KindNoMatch) {
		return nil, fmt.Errorf("match confirm: decision %d is not a match decision", opts.QueueID)
	}
	payload, err := DecodeQueuePayload(decision.Payload)
	if err != nil {
		return nil, fmt.Errorf("match confirm: %w", err)
	}

	rawTitle := strings.TrimSpace(payload.RawTitle)
	mediaType := strings.TrimSpace(payload.MediaType)
	if mediaType == "" {
		mediaType = rules.MediaTypeTV
	}
	if opts.MediaType != "" {
		mediaType = opts.MediaType
	}
	if mediaType != rules.MediaTypeTV && mediaType != rules.MediaTypeMovie {
		return nil, fmt.Errorf("match confirm: media type %q must be tv or movie", mediaType)
	}
	if payload.Year == 0 && payload.TMDBID < 0 {
		source, err := m.store.GetTitle(ctx, payload.TMDBID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("match confirm: read discovery title: %w", err)
		}
		if source != nil && hasTitleName(*source, rawTitle) && source.Year != nil {
			payload.Year = *source.Year
		}
	}

	// 1/3 Update the title and advance it to Matched.
	query := titleQuery{name: rawTitle, year: payload.Year}
	if payload.MediaType == "" || payload.MediaType == mediaType {
		for _, candidate := range payload.Candidates {
			if candidate.ID == opts.TMDBID {
				query.original = candidate.OriginalName
				break
			}
		}
	}
	link, err := m.linkTitle(ctx, query, opts.TMDBID, mediaType, rawTitle, payload.Year, "", 0)
	if err != nil {
		return nil, fmt.Errorf("match confirm: update title %d: %w", opts.TMDBID, err)
	}
	current, err := m.store.GetTitle(ctx, opts.TMDBID)
	if err != nil {
		return nil, fmt.Errorf("match confirm: read title %d: %w", opts.TMDBID, err)
	}

	note := strings.TrimSpace(opts.Note)
	if note == "" {
		note = fmt.Sprintf("confirmed from decision_queue #%d", opts.QueueID)
	}

	// 2/3 Write the alias raw title → TMDB ID.
	if err := m.putAlias(ctx, rawTitle, opts.TMDBID, note); err != nil {
		return nil, fmt.Errorf("match confirm: write alias: %w", err)
	}

	// 3/3 Append a correction, anchored on the literal raw title so the same
	// input matches next time without asking TMDB again.
	pattern := "^" + regexp.QuoteMeta(rawTitle) + "$"
	correction := rules.Correction{
		Pattern:   pattern,
		Year:      payload.Year,
		TMDBID:    opts.TMDBID,
		MediaType: mediaType,
		Note:      note,
		AddedBy:   addedBy,
	}
	if err := m.engine.AppendCorrection(correction); err != nil {
		return nil, fmt.Errorf("match confirm: append correction: %w", err)
	}

	// Mark the queue item resolved last: if any action above failed, the item
	// stays pending and can be retried.
	resolution, err := json.Marshal(map[string]any{
		"tmdb_id":    opts.TMDBID,
		"raw_title":  rawTitle,
		"by":         addedBy,
		"note":       note,
		"correction": pattern,
	})
	if err != nil {
		return nil, fmt.Errorf("match confirm: marshal resolution: %w", err)
	}
	if err := m.store.ResolveDecision(ctx, opts.QueueID, string(resolution)); err != nil {
		return nil, fmt.Errorf("match confirm: resolve decision: %w", err)
	}

	return &ConfirmOutcome{
		QueueID:           opts.QueueID,
		TmdbID:            opts.TMDBID,
		RawTitle:          rawTitle,
		TitleCreated:      link.Created,
		TitleState:        current.State.String(),
		AliasWritten:      true,
		CorrectionAdded:   true,
		CorrectionPattern: pattern,
	}, nil
}
