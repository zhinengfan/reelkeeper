package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/zhinengfan/reelkeeper/internal/health"

	_ "modernc.org/sqlite" // Registers the pure-Go driver with database/sql.

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/cms"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// defaultStatusTimeout bounds the only network call `rk status` may make: the
// token-free 飞牛 /health probe. The rest of the report comes from local data.
const defaultStatusTimeout = 2 * time.Second

// statusRecentEventLimit is how many lifecycle events the overview shows.
const statusRecentEventLimit = 5

// statusDeadEventScanLimit bounds the historical lookup used for "last probe".
// Probe results are persisted as source.probe events and older
// deployments only have source.dead events, so both topics are scanned newest
// first. Scanning the whole stream would make status slow on a long-lived
// deployment.
const statusDeadEventScanLimit = 500

var statusStateOrder = registry.LifecycleStates()

// statusQueueKinds are the default buckets for empty queues.
var statusQueueKinds = []string{
	"match_ambiguous",
	"no_source",
	"scan_failed",
	"download_stuck",
}

// statusOptions is everything collectStatus needs. The command fills it from
// the global --config flag; tests pass a temporary database directly.
type statusOptions struct {
	dbPath      string
	sourcesPath string
	timeout     time.Duration
}

type artifactCounts struct {
	Total int `json:"total"`
	STRM  int `json:"strm"`
	MP4   int `json:"mp4"`
}

type withdrawalCounts struct {
	Total    int `json:"total"`
	Titles   int `json:"titles"`
	Episodes int `json:"episodes"`
}

// statusReport is the --json document and the source of the human rendering.
type statusReport struct {
	Artifacts      artifactCounts     `json:"artifacts"`
	Withdrawals    withdrawalCounts   `json:"withdrawals"`
	MediaRoot      writeSetting       `json:"media_root"`
	ServeURL       writeSetting       `json:"serve_url"`
	RegistryPath   string             `json:"registry_path"`
	GeneratedAt    int64              `json:"generated_at"`
	Titles         statusTitleCounts  `json:"titles"`
	Sources        statusSourceHealth `json:"sources"`
	Queue          statusQueueCounts  `json:"queue"`
	RecentEvents   []statusEvent      `json:"recent_events"`
	FNTV           statusFNTV         `json:"fntv"`
	BusinessHealth health.Report      `json:"business_health"`
	Warnings       []string           `json:"warnings,omitempty"`
}

type statusTitleCounts struct {
	Total   int            `json:"total"`
	ByState map[string]int `json:"by_state"`
}

type statusQueueCounts struct {
	Total  int            `json:"total"`
	ByKind map[string]int `json:"by_kind"`
}

type statusEvent struct {
	ID      int64           `json:"id"`
	At      int64           `json:"at"`
	Topic   string          `json:"topic"`
	Payload json.RawMessage `json:"payload"`
}

type statusSourceHealth struct {
	Path   string            `json:"path"`
	Loaded bool              `json:"loaded"`
	CMS    []statusCMSHealth `json:"cms"`
	BT     []statusBTHealth  `json:"bt"`
}

type statusCMSHealth struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	API         string `json:"api"`
	Alive       bool   `json:"alive"`
	LastProbe   string `json:"last_probe"`
	LastProbeAt *int64 `json:"last_probe_at,omitempty"`
	// LastProbeDetail is the probe's own detail/error text (e.g. "HTTP 200").
	LastProbeDetail string `json:"last_probe_detail,omitempty"`
	// Endpoints are the runtime observations (source.endpoint) per configured
	// endpoint, with the time they were seen. Unobserved endpoints stay in the
	// list so the operator sees what is configured but not yet exercised.
	Endpoints []statusCMSEndpoint `json:"endpoints,omitempty"`
}

// statusCMSEndpoint is the last runtime observation of one CMS endpoint.
type statusCMSEndpoint struct {
	Endpoint string `json:"endpoint"` // credential-free id (e= value)
	SharedID bool   `json:"shared_id,omitempty"`
	statusEndpointView
	Purposes map[string]statusEndpointView `json:"purposes,omitempty"`
}

type statusEndpointView struct {
	Observed      bool   `json:"observed"`
	OK            bool   `json:"ok,omitempty"`
	Purpose       string `json:"purpose,omitempty"`
	Action        string `json:"action,omitempty"`
	CooldownScope string `json:"cooldown_scope,omitempty"`
	NextProbeAt   *int64 `json:"next_probe_at,omitempty"`
	// Cooling is evaluated at status time: a persisted cooling_until in the past
	// no longer means "cooling now".
	Cooling bool `json:"cooling,omitempty"`
	// CoolingExpired marks a historical observation that was a cooldown but has
	// since expired; the last diagnostic (time/stage/kind) is still shown.
	CoolingExpired bool   `json:"cooling_expired,omitempty"`
	Stage          string `json:"stage,omitempty"`
	Kind           string `json:"error_kind,omitempty"`
	Error          string `json:"error,omitempty"`
	Revoked        bool   `json:"id_space_revoked,omitempty"`
	ObservedAt     *int64 `json:"observed_at,omitempty"`
	CoolingUntil   *int64 `json:"cooling_until,omitempty"`
}

type statusBTHealth struct {
	Key             string `json:"key"`
	Role            string `json:"role"` // indexer | downloader
	Kind            string `json:"kind,omitempty"`
	URL             string `json:"url"`
	LastProbe       string `json:"last_probe"`
	LastProbeAt     *int64 `json:"last_probe_at,omitempty"`
	LastProbeDetail string `json:"last_probe_detail,omitempty"`
}

type statusFNTV struct {
	Base            string `json:"base,omitempty"`
	TokenConfigured bool   `json:"token_configured"`
	HealthChecked   bool   `json:"health_checked"`
	Reachable       bool   `json:"reachable"`
	StatusCode      int    `json:"status_code,omitempty"`
	LatencyMS       int64  `json:"latency_ms,omitempty"`
	HealthURL       string `json:"health_url,omitempty"`
	Detail          string `json:"detail,omitempty"`
	Error           string `json:"error,omitempty"`
}

// newStatusCmd builds "rk status".
func newStatusCmd() *cobra.Command {
	var verbose bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show library counts, pending decisions and service health",
		Long: `Read the local registry and check FNTV /health. No CMS, TMDB or Prowlarr requests.
Use --verbose for source details and recent events. Use --json for the full report,
including business_health with stage results, stale probes and snapshot capacity.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			global := globalFlags(cmd)
			report, err := collectStatus(cmd.Context(), statusOptions{
				dbPath:      registryDBPath(global.config),
				sourcesPath: resolveSourcesPath(global, ""),
				timeout:     timeout,
			})
			if err != nil {
				if global.json {
					health := collectBusinessHealth(cmd.Context(), nil, resolveDataDir(global), time.Now(), nil)
					if writeErr := encodeJSON(cmd.OutOrStdout(), map[string]any{
						"ok": false, "error": "registry_unavailable", "business_health": health,
					}); writeErr != nil {
						return writeErr
					}
					return reportedError{err}
				}
				return err
			}
			if !global.json {
				for _, warning := range report.Warnings {
					fmt.Fprintf(cmd.ErrOrStderr(), "warn: %s\n", warning)
				}
			}
			return renderStatus(cmd.OutOrStdout(), report, global.json, verbose)
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Show source details, settings and recent events")
	cmd.Flags().DurationVar(&timeout, "timeout", defaultStatusTimeout,
		"Timeout for FNTV /health only")
	return cmd
}

// collectStatus reads the registry and the optional sources.yaml. It never
// fails because an external service is down: a failed 飞牛 probe is data, and
// a missing sources.yaml only removes the source-health block.
func collectStatus(ctx context.Context, opts statusOptions) (*statusReport, error) {
	if strings.TrimSpace(opts.dbPath) == "" {
		return nil, errors.New("status: empty registry path")
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = defaultStatusTimeout
	}

	db, err := openStatusDB(ctx, opts.dbPath)
	if err != nil {
		return nil, err
	}
	defer db.Close()

	report := &statusReport{
		RegistryPath: opts.dbPath,
		GeneratedAt:  time.Now().Unix(),
	}
	report.Titles.ByState = make(map[string]int, len(statusStateOrder))
	for _, state := range statusStateOrder {
		report.Titles.ByState[string(state)] = 0
	}
	report.Queue.ByKind = make(map[string]int, len(statusQueueKinds))
	for _, kind := range statusQueueKinds {
		report.Queue.ByKind[kind] = 0
	}

	if err := readStatusTitleCounts(ctx, db, &report.Titles); err != nil {
		return nil, fmt.Errorf("status: read title counts: %w", err)
	}
	a, w := &report.Artifacts, &report.Withdrawals
	if err := db.QueryRowContext(ctx, `
SELECT count(*), count(*) FILTER (WHERE kind='strm'), count(*) FILTER (WHERE kind='mp4'),
       (SELECT count(*) FROM withdrawal WHERE restored_at IS NULL AND scope='title'),
       (SELECT count(*) FROM withdrawal WHERE restored_at IS NULL AND scope='episode')
FROM artifact`).Scan(&a.Total, &a.STRM, &a.MP4, &w.Titles, &w.Episodes); err != nil {
		return nil, fmt.Errorf("status: count artifacts and active withdrawals: %w", err)
	}
	w.Total = w.Titles + w.Episodes
	if err := readStatusQueueCounts(ctx, db, &report.Queue); err != nil {
		return nil, fmt.Errorf("status: read decision queue: %w", err)
	}
	recent, err := readStatusEvents(ctx, db, statusRecentEventLimit)
	if err != nil {
		return nil, fmt.Errorf("status: read recent events: %w", err)
	}
	report.RecentEvents = recent

	deadProbes, err := readStatusProbes(ctx, db, statusDeadEventScanLimit)
	if err != nil {
		return nil, fmt.Errorf("status: read source probes: %w", err)
	}
	report.BusinessHealth = collectBusinessHealth(ctx, db, filepath.Dir(opts.dbPath), time.Unix(report.GeneratedAt, 0), deadProbes)
	endpointObs, err := readStatusEndpointObservations(ctx, db, statusDeadEventScanLimit)
	if err != nil {
		return nil, fmt.Errorf("status: read endpoint observations: %w", err)
	}

	sourcesPath := opts.sourcesPath
	if strings.TrimSpace(sourcesPath) == "" {
		sourcesPath = filepath.Join(defaultDataDir, "sources.yaml")
	}
	report.Sources = statusSourceHealth{
		Path: sourcesPath,
		CMS:  make([]statusCMSHealth, 0),
		BT:   make([]statusBTHealth, 0),
	}
	sources, loadErr := config.LoadSources(sourcesPath)
	if loadErr != nil {
		report.Warnings = append(report.Warnings,
			fmt.Sprintf("sources.yaml unavailable, source health unknown: %v", loadErr))
	} else {
		report.Sources.Loaded = true
		report.Sources.CMS = buildStatusCMSHealth(sources, deadProbes, endpointObs)
		report.Sources.BT = buildStatusBTSources(sources, deadProbes)
	}

	report.MediaRoot = writeSetting{Source: "unset", Reason: "set fntv.media_root to an absolute path in sources.yaml"}
	if sources != nil {
		if root := strings.TrimSpace(sources.FNTv.MediaRoot); root != "" {
			report.MediaRoot = writeSetting{Value: root, Source: "fntv.media_root", Valid: filepath.IsAbs(root)}
			if !report.MediaRoot.Valid {
				report.MediaRoot.Reason = "fntv.media_root must be absolute"
			} else {
				report.MediaRoot.Value = filepath.Clean(root)
			}
		}
	}
	if !report.MediaRoot.Valid {
		report.Warnings = append(report.Warnings, report.MediaRoot.Reason)
	}
	report.ServeURL = resolveServeURL("", sources.PlaybackSettings())
	if !report.ServeURL.Valid {
		report.ServeURL.Reason = "set playback.serve_url to a player-accessible HTTP(S) address"
		if report.ServeURL.Source == "RK_SERVE_URL" {
			report.ServeURL.Reason = "fix or unset RK_SERVE_URL, which overrides playback.serve_url"
		}
		report.Warnings = append(report.Warnings, fmt.Sprintf("invalid serve_url (source: %s), %s", report.ServeURL.Source, report.ServeURL.Reason))
	}

	// Precedence mirrors the other ops commands: sources.yaml first, then the
	// environment. There is deliberately no localhost fallback here: probing a
	// guessed address would waste the timeout on a deployment that does not
	// run 飞牛 next to rk.
	base := ""
	if sources != nil {
		base = strings.TrimSpace(sources.FNTv.Base)
	}
	if base == "" {
		base = fntv.BaseFromEnv()
	}
	settings, credErr := fntvSettings(filepath.Dir(opts.dbPath), sources, base)
	if credErr != nil {
		report.Warnings = append(report.Warnings, credErr.Error())
	}
	report.FNTV = collectStatusFNTV(ctx, base, settings.Token, timeout)
	return report, nil
}

// openStatusDB opens registry.db without creating or modifying it. The store
// package owns the schema; status only reads. The driver always opens with
// READWRITE|CREATE, so a stat check must come first (otherwise a typo would
// silently create an empty database) and query_only keeps the handle read-only.
func openStatusDB(ctx context.Context, path string) (*sql.DB, error) {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("status: registry %q missing: %w", path, registryReadError(err))
		}
		return nil, fmt.Errorf("status: cannot read registry %q: %w", path, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("status: registry path %q is a directory", path)
	}

	dsn := path + "?_pragma=query_only(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("status: open registry %q: %w", path, err)
	}
	// The overview issues a handful of sequential queries; one connection is
	// enough and avoids several read-only handles racing for the WAL index.
	db.SetMaxOpenConns(1)
	if err := store.CheckSchema(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("status: open registry %q: %w", path, err)
	}
	return db, nil
}

func readStatusTitleCounts(ctx context.Context, db *sql.DB, counts *statusTitleCounts) error {
	rows, err := db.QueryContext(ctx, `
SELECT COALESCE(state, ''), COUNT(*)
FROM title
GROUP BY COALESCE(state, '')`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			state string
			count int
		)
		if err := rows.Scan(&state, &count); err != nil {
			return err
		}
		counts.ByState[state] = count
		counts.Total += count
	}
	return rows.Err()
}

func readStatusQueueCounts(ctx context.Context, db *sql.DB, counts *statusQueueCounts) error {
	rows, err := db.QueryContext(ctx, `
SELECT COALESCE(kind, ''), COUNT(*)
FROM decision_queue
WHERE resolved_at IS NULL
GROUP BY COALESCE(kind, '')`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			kind  string
			count int
		)
		if err := rows.Scan(&kind, &count); err != nil {
			return err
		}
		counts.ByKind[kind] = count
		counts.Total += count
	}
	return rows.Err()
}

// readStatusEvents returns the newest events first. The Payload column is
// written by json.Marshal, so valid JSON is embedded raw; a corrupt value is
// encoded as a JSON string instead of breaking the whole document.
func readStatusEvents(ctx context.Context, db *sql.DB, limit int) ([]statusEvent, error) {
	rows, err := db.QueryContext(ctx, `
SELECT id, at, topic, payload
FROM event
ORDER BY id DESC
LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]statusEvent, 0, limit)
	for rows.Next() {
		var (
			id      int64
			at      sql.NullInt64
			topic   sql.NullString
			payload sql.NullString
		)
		if err := rows.Scan(&id, &at, &topic, &payload); err != nil {
			return nil, err
		}
		event := statusEvent{ID: id, Payload: json.RawMessage("null")}
		if at.Valid {
			event.At = at.Int64
		}
		if topic.Valid {
			event.Topic = topic.String
		}
		if payload.Valid {
			if json.Valid([]byte(payload.String)) {
				event.Payload = json.RawMessage(payload.String)
			} else {
				encoded, _ := json.Marshal(payload.String)
				event.Payload = encoded
			}
		}
		out = append(out, event)
	}
	return out, rows.Err()
}

// statusProbe is one persisted probe result for a site.
type statusProbe struct {
	At     int64
	Role   string // cms | bt-indexer | bt-downloader | ….
	OK     bool
	Detail string // detail or error text, for humans.
}

// readStatusProbes reads the newest source check for each site and role.
func readStatusProbes(ctx context.Context, db *sql.DB, scanLimit int) (map[string][]statusProbe, error) {
	rows, err := db.QueryContext(ctx, `
SELECT at, payload FROM event
WHERE topic = ? ORDER BY id DESC LIMIT ?`, events.TopicSourceProbe, scanLimit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	probes := make(map[string][]statusProbe)
	for rows.Next() {
		var at sql.NullInt64
		var payload sql.NullString
		if err := rows.Scan(&at, &payload); err != nil {
			return nil, err
		}
		var entry events.SourceProbe
		if !payload.Valid || json.Unmarshal([]byte(payload.String), &entry) != nil || entry.Site == "" || entry.Kind == "" {
			continue
		}
		probes[entry.Site] = append(probes[entry.Site], statusProbe{
			At: at.Int64, Role: entry.Kind, OK: entry.OK, Detail: rklog.Redact(firstNonEmptyString(entry.Error, entry.Detail)),
		})
	}
	return probes, rows.Err()
}

// pickStatusProbe returns the newest probe for a site that matches one of the
// accepted roles. An event without a role (the older source.dead format) matches
// every role, which is how the previous behaviour is preserved.
func pickStatusProbe(probes map[string][]statusProbe, site string, roles ...string) (statusProbe, bool) {
	for _, probe := range probes[site] {
		for _, role := range roles {
			if strings.EqualFold(probe.Role, role) {
				return probe, true
			}
		}
	}
	return statusProbe{}, false
}

func buildStatusCMSHealth(sources *config.Sources, probes map[string][]statusProbe, endpointObs statusEndpointObservations) []statusCMSHealth {
	now := time.Now().Unix()
	out := make([]statusCMSHealth, 0, len(sources.CMS))
	for _, site := range sources.CMS {
		health := statusCMSHealth{
			Key:       site.Key,
			Name:      site.Name,
			API:       rklog.Redact(site.API),
			Alive:     site.Alive,
			LastProbe: "unprobed",
		}
		if probe, ok := pickStatusProbe(probes, site.Key, "cms"); ok {
			at := probe.At
			health.LastProbe = statusProbeLabel(probe.OK)
			health.LastProbeAt = &at
			health.LastProbeDetail = probe.Detail
		}
		// Endpoint list and tokens come from the current configuration; the
		// observation only says what traffic last saw.
		for _, endpoint := range site.EndpointList() {
			token := cms.EndpointToken(cms.Endpoint{API: endpoint.API, Referer: endpoint.Referer, SharedID: endpoint.SharedID})
			entryEgress := cms.PhysicalEndpointToken(endpoint.API)
			item := statusCMSEndpoint{Endpoint: token, SharedID: endpoint.SharedID}
			if history := endpointObs.sites[site.Key][token]; history != nil {
				row := history.latest
				item.statusEndpointView = statusEndpointViewOf(row, endpointObs.egress[row.Egress], endpointObs.egress[entryEgress], history.latest.Revoked, now)
				item.Purposes = make(map[string]statusEndpointView, len(history.purposes))
				for purpose, row := range history.purposes {
					item.Purposes[purpose] = statusEndpointViewOf(row, endpointObs.egress[row.Egress], endpointObs.egress[entryEgress], history.latest.Revoked, now)
				}
			}
			health.Endpoints = append(health.Endpoints, item)
		}
		out = append(out, health)
	}
	return out
}

// statusEndpointHistory retains the last observation and the latest row per
// purpose. Egress and revocation are shared, so neither follows the last
// successful purpose.
type statusEndpointHistory struct {
	latest   events.EndpointObservation
	purposes map[string]events.EndpointObservation
}

type statusEndpointObservations struct {
	sites  map[string]map[string]*statusEndpointHistory
	egress map[string]events.EndpointObservation
}

// Rows arrive in descending insertion order, which also breaks ties for rows
// recorded before CMS published the observation order.
func laterEndpointObservation(row, current events.EndpointObservation) bool {
	return row.ObservationOrder > current.ObservationOrder
}

func statusPurpose(purpose string) string {
	switch cms.Purpose(purpose) {
	case cms.PurposePlayback, cms.PurposeBackground:
		return purpose
	default:
		return "unknown"
	}
}

func statusEndpointViewOf(row events.EndpointObservation, egress, entryEgress events.EndpointObservation, revoked bool, now int64) statusEndpointView {
	until, next := row.CoolingUntil, row.NextProbeAt
	if row.Egress != "" && statusPurpose(row.Purpose) != "unknown" {
		egressAt := egress.EgressProbeAt
		if entryEgress.EgressProbeAt > egressAt {
			egressAt = entryEgress.EgressProbeAt
		}
		if row.Purpose == string(cms.PurposeBackground) {
			egressAt = egress.BackgroundEgressProbeAt
			if entryEgress.BackgroundEgressProbeAt > egressAt {
				egressAt = entryEgress.BackgroundEgressProbeAt
			}
		}
		until = max(row.SoftProbeAt, egressAt)
		next = max(until, row.QueryProbeAt)
	}
	view := statusEndpointView{
		Purpose: statusPurpose(row.Purpose), Action: row.Action, CooldownScope: row.CooldownScope,
		Observed: true, OK: row.OK, ObservedAt: &row.At,
		Stage: row.Stage, Kind: row.Kind, Error: row.Error, Revoked: revoked,
		Cooling: until > now, CoolingExpired: until > 0 && until <= now,
	}
	if until > 0 {
		view.CoolingUntil = &until
	}
	if next > 0 {
		view.NextProbeAt = &next
	}
	return view
}

// readStatusEndpointObservations uses a bounded history. Newest rows win for
// each purpose and for each physical endpoint's shared egress gate.
func readStatusEndpointObservations(ctx context.Context, db *sql.DB, scanLimit int) (statusEndpointObservations, error) {
	rows, err := db.QueryContext(ctx, `
SELECT at, payload
FROM event
WHERE topic = ?
ORDER BY id DESC
LIMIT ?`, events.TopicSourceEndpoint, scanLimit)
	if err != nil {
		return statusEndpointObservations{}, err
	}
	defer rows.Close()

	out := statusEndpointObservations{
		sites:  make(map[string]map[string]*statusEndpointHistory),
		egress: make(map[string]events.EndpointObservation),
	}
	for rows.Next() {
		var at sql.NullInt64
		var payload sql.NullString
		if err := rows.Scan(&at, &payload); err != nil {
			return statusEndpointObservations{}, err
		}
		var row events.EndpointObservation
		if !payload.Valid || json.Unmarshal([]byte(payload.String), &row) != nil || row.Site == "" || row.Endpoint == "" {
			continue
		}
		if row.At <= 0 {
			row.At = at.Int64
		}
		if out.sites[row.Site] == nil {
			out.sites[row.Site] = make(map[string]*statusEndpointHistory)
		}
		history := out.sites[row.Site][row.Endpoint]
		if history == nil {
			history = &statusEndpointHistory{latest: row, purposes: make(map[string]events.EndpointObservation)}
			out.sites[row.Site][row.Endpoint] = history
		} else if laterEndpointObservation(row, history.latest) {
			history.latest = row
		}
		purpose := statusPurpose(row.Purpose)
		if current, ok := history.purposes[purpose]; !ok || laterEndpointObservation(row, current) {
			history.purposes[purpose] = row
		}
		if purpose != "unknown" && row.Egress != "" {
			storeStatusEgress(out.egress, row.Egress, row)
		}
		if purpose != "unknown" && row.EntryEgress != "" {
			if row.EntryEgressProbeAt == nil {
				continue
			}
			entry := row
			entry.EgressProbeAt = *row.EntryEgressProbeAt
			if row.EntryBackgroundEgressProbeAt != nil {
				entry.BackgroundEgressProbeAt = *row.EntryBackgroundEgressProbeAt
			} else {
				entry.BackgroundEgressProbeAt = 0
			}
			storeStatusEgress(out.egress, row.EntryEgress, entry)
		}
	}
	return out, rows.Err()
}

func storeStatusEgress(snapshots map[string]events.EndpointObservation, key string, snapshot events.EndpointObservation) {
	if current, ok := snapshots[key]; !ok || laterEndpointObservation(snapshot, current) {
		snapshots[key] = snapshot
	}
}

// statusEndpointText renders one runtime endpoint observation: state, the CMS
// stage/error kind, when it was seen, and the cooldown deadline when applicable.
func statusEndpointText(endpoint statusEndpointView) string {
	if !endpoint.Observed {
		return "unobserved"
	}
	state := "failed"
	switch cms.AttemptAction(endpoint.Action) {
	case cms.ActionCooldown, cms.ActionProbeBusy, cms.ActionQuota:
		state = "skipped"
	default:
		if endpoint.OK {
			state = "ok"
		}
	}
	var parts []string
	if endpoint.Purpose != "" {
		parts = append(parts, "purpose="+endpoint.Purpose)
	}
	if endpoint.Action != "" {
		parts = append(parts, "action="+endpoint.Action)
	}
	if endpoint.CooldownScope != "" {
		parts = append(parts, "scope="+endpoint.CooldownScope)
	}
	if endpoint.NextProbeAt != nil {
		parts = append(parts, "next_probe_at="+time.Unix(*endpoint.NextProbeAt, 0).Format(time.RFC3339))
	}
	if endpoint.Stage != "" {
		parts = append(parts, "stage="+endpoint.Stage)
	}
	if endpoint.Kind != "" {
		parts = append(parts, "kind="+endpoint.Kind)
	}
	if endpoint.Revoked {
		parts = append(parts, "id_space_revoked")
	}
	at := ""
	if endpoint.ObservedAt != nil && *endpoint.ObservedAt > 0 {
		at = time.Unix(*endpoint.ObservedAt, 0).Format("2006-01-02 15:04:05")
	}
	line := state
	if len(parts) > 0 {
		line += " " + strings.Join(parts, " ")
	}
	if at != "" {
		line += " at " + at
	}
	switch {
	case endpoint.Cooling:
		if endpoint.CoolingUntil != nil && *endpoint.CoolingUntil > 0 {
			line += " (cooling until " + time.Unix(*endpoint.CoolingUntil, 0).Format("2006-01-02 15:04:05") + ")"
		} else {
			line += " (cooling)"
		}
	case endpoint.CoolingExpired && endpoint.CoolingUntil != nil:
		line += " (cooldown expired at " + time.Unix(*endpoint.CoolingUntil, 0).Format("2006-01-02 15:04:05") + ")"
	}
	return line
}

// statusProbeLabel turns a probe result into the short word status prints.
func statusProbeLabel(ok bool) string {
	if ok {
		return "ok"
	}
	return "failed"
}

func buildStatusBTSources(sources *config.Sources, probes map[string][]statusProbe) []statusBTHealth {
	out := make([]statusBTHealth, 0, 2*len(sources.BT))
	for _, site := range sources.BT {
		add := func(role, kind, url, probeSite string, roles ...string) {
			health := statusBTHealth{
				Key:       site.Key,
				Role:      role,
				Kind:      kind,
				URL:       rklog.Redact(url),
				LastProbe: "unprobed",
			}
			if probe, ok := pickStatusProbe(probes, probeSite, roles...); ok {
				at := probe.At
				health.LastProbe = statusProbeLabel(probe.OK)
				health.LastProbeAt = &at
				health.LastProbeDetail = probe.Detail
			}
			out = append(out, health)
		}
		add("indexer", "", site.URL, site.Key, "bt-indexer", "indexer")
		// `rk source check` labels the qBittorrent probe with the downloader's
		// product name rather than the bt[].key, so both keys are accepted.
		add("downloader", site.Downloader.Kind, site.Downloader.URL, site.Key, "bt-downloader", "downloader")
		if _, ok := pickStatusProbe(probes, site.Key, "bt-downloader", "downloader"); !ok {
			if probe, ok := pickStatusProbe(probes, "qbittorrent", "bt-downloader"); ok {
				last := out[len(out)-1]
				at := probe.At
				last.LastProbe = statusProbeLabel(probe.OK)
				last.LastProbeAt = &at
				last.LastProbeDetail = probe.Detail
				out[len(out)-1] = last
			}
		}
	}
	return out
}

// collectStatusFNTV probes GET /health without requiring a token. A missing
// base skips the probe entirely so status stays fast on a workstation.
func collectStatusFNTV(ctx context.Context, base, token string, timeout time.Duration) statusFNTV {
	out := statusFNTV{
		Base:            rklog.Redact(base),
		TokenConfigured: strings.TrimSpace(token) != "",
	}
	if out.Base == "" {
		out.Detail = "fntv.base unset, skipped /health (set FNTV_BASE to override)"
		return out
	}

	client := fntv.New(fntv.Config{
		BaseURL: strings.TrimSpace(base),
		Token:   token,
		Timeout: timeout,
	})
	health, err := client.Health(ctx)
	out.HealthChecked = true
	if health != nil {
		out.HealthURL = rklog.Redact(health.URL)
		out.StatusCode = health.StatusCode
		out.LatencyMS = health.LatencyMS
		out.Detail = rklog.Redact(health.Detail)
		if err == nil {
			out.Reachable = health.OK
		}
	}
	if err != nil {
		out.Reachable = false
		out.Error = rklog.Redact(err.Error())
	}
	return out
}

// renderStatus writes the human table or the --json document.
func renderStatus(w io.Writer, report *statusReport, asJSON, verbose bool) error {
	if report == nil {
		return errors.New("status: nil report")
	}
	if asJSON {
		return encodeJSON(w, report)
	}

	if verbose {
		timeText := time.Unix(report.GeneratedAt, 0).Format(time.RFC3339)
		if _, err := fmt.Fprintf(w, "Registry: %s\nGenerated: %s\n",
			report.RegistryPath, timeText); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "Withdrawals: %d (%d titles, %d episodes)\nArtifacts: %d (%d strm, %d mp4)\n", report.Withdrawals.Total, report.Withdrawals.Titles, report.Withdrawals.Episodes, report.Artifacts.Total, report.Artifacts.STRM, report.Artifacts.MP4); err != nil {
		return err
	}
	if verbose {
		if _, err := fmt.Fprintf(w, "CLI settings (format only)\n  media_root=%s (%s)\n  serve_url=%s (%s)\n", report.MediaRoot.Value, report.MediaRoot.Source, report.ServeURL.Value, report.ServeURL.Source); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "Titles: %d\n", report.Titles.Total); err != nil {
		return err
	}
	for _, state := range statusStateOrder {
		if !verbose && report.Titles.ByState[string(state)] == 0 {
			continue
		}
		if _, err := fmt.Fprintf(w, "  %-14s %d\n", state, report.Titles.ByState[string(state)]); err != nil {
			return err
		}
	}
	for _, state := range unexpectedStatusStates(report.Titles.ByState) {
		if _, err := fmt.Fprintf(w, "  %-14s %d  (unknown state)\n",
			state, report.Titles.ByState[state]); err != nil {
			return err
		}
	}

	if report.Queue.Total == 0 {
		if _, err := fmt.Fprintln(w, "Queue: empty"); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "Queue: %d\n", report.Queue.Total); err != nil {
			return err
		}
		for _, kind := range orderedStatusQueueKinds(report.Queue.ByKind) {
			label := kind
			if label == "" {
				label = "(uncategorized)"
			}
			if _, err := fmt.Fprintf(w, "  %-16s %d\n", label, report.Queue.ByKind[kind]); err != nil {
				return err
			}
		}
	}

	snapshot := report.BusinessHealth.Snapshot
	detail := fmt.Sprintf("count=%d", snapshot.Count)
	if snapshot.InventoryError != "" {
		detail = snapshot.InventoryError
	}
	if _, err := fmt.Fprintf(w, "Business: %s. Registry snapshots: %s (%s)\n", report.BusinessHealth.State, snapshot.State, detail); err != nil {
		return err
	}
	if !verbose {
		fmt.Fprintf(w, "Sources: %d CMS, %d BT entries (use -v for details)\n", len(report.Sources.CMS), len(report.Sources.BT))
		for _, site := range report.Sources.CMS {
			if !site.Alive || site.LastProbe == "failed" {
				fmt.Fprintf(w, "  cms %s alive=%t %s\n", site.Key, site.Alive, statusProbeText(site.LastProbe, site.LastProbeAt, site.LastProbeDetail))
			}
			for _, endpoint := range site.Endpoints {
				if endpoint.Observed && (!endpoint.OK || endpoint.Cooling || endpoint.Revoked) {
					fmt.Fprintf(w, "  cms %s endpoint %s %s\n", site.Key, endpoint.Endpoint, statusEndpointText(endpoint.statusEndpointView))
				}
			}
		}
		for _, site := range report.Sources.BT {
			if site.LastProbe == "failed" {
				fmt.Fprintf(w, "  bt %s %s %s\n", site.Key, site.Role, statusProbeText(site.LastProbe, site.LastProbeAt, site.LastProbeDetail))
			}
		}
	} else if err := renderStatusDetails(w, report); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(w, "FNTV"); err != nil {
		return err
	}
	fntvReport := report.FNTV
	switch {
	case !fntvReport.HealthChecked:
		if _, err := fmt.Fprintf(w, "  /health: skipped (%s)\n", fntvReport.Detail); err != nil {
			return err
		}
	case fntvReport.Reachable:
		if _, err := fmt.Fprintf(w, "  /health: reachable (HTTP %d, %dms) %s\n",
			fntvReport.StatusCode, fntvReport.LatencyMS, fntvReport.HealthURL); err != nil {
			return err
		}
	default:
		if _, err := fmt.Fprintf(w, "  /health: unreachable %s (%s)\n",
			fntvReport.HealthURL, statusFNTVFailure(fntvReport)); err != nil {
			return err
		}
	}
	tokenLine := "unset (manual scans unavailable, inotify remains active)"
	if fntvReport.TokenConfigured {
		tokenLine = "configured (rk scan trigger available)"
	}
	if _, err := fmt.Fprintf(w, "  token: %s\n", tokenLine); err != nil {
		return err
	}

	return nil
}

func renderStatusDetails(w io.Writer, report *statusReport) error {
	if _, err := fmt.Fprintf(w, "Source health (%s)\n", report.Sources.Path); err != nil {
		return err
	}
	if !report.Sources.Loaded {
		if _, err := fmt.Fprintln(w, "  unavailable"); err != nil {
			return err
		}
	} else if len(report.Sources.CMS) == 0 && len(report.Sources.BT) == 0 {
		if _, err := fmt.Fprintln(w, "  no CMS or BT sources"); err != nil {
			return err
		}
	} else {
		for _, site := range report.Sources.CMS {
			alive := "alive=false"
			if site.Alive {
				alive = "alive=true"
			}
			if _, err := fmt.Fprintf(w, "  cms  %-12s %-12s %s\n",
				site.Key, alive,
				statusProbeText(site.LastProbe, site.LastProbeAt, site.LastProbeDetail)); err != nil {
				return err
			}
			for _, endpoint := range site.Endpoints {
				if _, err := fmt.Fprintf(w, "       endpoint %-10s %s\n",
					endpoint.Endpoint, statusEndpointText(endpoint.statusEndpointView)); err != nil {
					return err
				}
				for _, purpose := range []string{string(cms.PurposePlayback), string(cms.PurposeBackground), "unknown"} {
					view, ok := endpoint.Purposes[purpose]
					if ok && view.Purpose != endpoint.Purpose {
						if _, err := fmt.Fprintf(w, "                           %s\n", statusEndpointText(view)); err != nil {
							return err
						}
					}
				}
			}
		}
		for _, site := range report.Sources.BT {
			if _, err := fmt.Fprintf(w, "  bt   %-12s %-10s %-30s %s\n",
				site.Key, site.Role, site.URL,
				statusProbeText(site.LastProbe, site.LastProbeAt, site.LastProbeDetail)); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w, "  Reachability from source.probe, endpoint observations from source.endpoint"); err != nil {
			return err
		}
	}

	if len(report.RecentEvents) == 0 {
		if _, err := fmt.Fprintln(w, "Recent events: none"); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "Recent events: %d\n", len(report.RecentEvents)); err != nil {
			return err
		}
		for _, event := range report.RecentEvents {
			at := ""
			if event.At > 0 {
				at = time.Unix(event.At, 0).Format("2006-01-02 15:04:05")
			}
			if _, err := fmt.Fprintf(w, "  #%d  %s  %-20s %s\n",
				event.ID, at, event.Topic, string(event.Payload)); err != nil {
				return err
			}
		}
	}

	return nil
}

func statusFNTVFailure(report statusFNTV) string {
	if report.Error != "" {
		return report.Error
	}
	if report.Detail != "" {
		return report.Detail
	}
	return "unknown error"
}

func statusProbeText(lastProbe string, at *int64, detail string) string {
	if lastProbe == "" || lastProbe == "unprobed" {
		return "unprobed"
	}
	text := lastProbe
	if at != nil && *at > 0 {
		text = fmt.Sprintf("%s (%s)", lastProbe, time.Unix(*at, 0).Format("2006-01-02 15:04:05"))
	}
	if detail != "" {
		text += "  " + detail
	}
	return text
}

func unexpectedStatusStates(counts map[string]int) []string {
	known := make(map[string]struct{}, len(statusStateOrder))
	for _, state := range statusStateOrder {
		known[string(state)] = struct{}{}
	}
	var extra []string
	for state := range counts {
		if _, ok := known[state]; !ok {
			extra = append(extra, state)
		}
	}
	sort.Strings(extra)
	return extra
}

// orderedStatusQueueKinds puts the four documented kinds first, in the order
// the architecture lists them, then appends any unknown kind alphabetically.
func orderedStatusQueueKinds(counts map[string]int) []string {
	seen := make(map[string]struct{}, len(statusQueueKinds))
	ordered := make([]string, 0, len(counts))
	for _, kind := range statusQueueKinds {
		seen[kind] = struct{}{}
		ordered = append(ordered, kind)
	}
	var extra []string
	for kind := range counts {
		if _, ok := seen[kind]; !ok {
			extra = append(extra, kind)
		}
	}
	sort.Strings(extra)
	return append(ordered, extra...)
}
