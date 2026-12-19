package store

const decisionDedupeColumn = "dedupe_key"

// schemaStatements initializes a new registry in one transaction.
var schemaStatements = []struct {
	table     string
	statement string
}{
	{
		table: "title",
		statement: `
CREATE TABLE title (
  tmdb_id        INTEGER,           -- 主键；未匹配成功的用负数临时 ID
  media_type     TEXT NOT NULL,     -- movie | tv
  name_zh        TEXT,
  name_en        TEXT,
  year           INTEGER,
  origin         TEXT,              -- KR / CN / US …
  genres         TEXT,              -- JSON 数组
  keywords       TEXT,              -- JSON 数组
  popularity     REAL,              -- 来自 TMDB
  state          TEXT NOT NULL,     -- 状态机当前状态
  discovered_from TEXT,             -- douban / tmdb_trending / manual / favorite
  discovered_at  INTEGER,
  updated_at     INTEGER,
  PRIMARY KEY (tmdb_id)
)`,
	},
	{
		table: "episode",
		statement: `
CREATE TABLE episode (
  tmdb_id   INTEGER,
  season    INTEGER,
  episode   INTEGER,
  name      TEXT,
  air_date  TEXT,                   -- 播出日期 YYYYMMDD（TMDB air_date；NULL = 未知）
  runtime_minutes INTEGER,          -- TMDB 单集时长（NULL = 未提供）
  state     TEXT,                   -- 单集级状态
  PRIMARY KEY (tmdb_id, season, episode)
)`,
	},
	{
		table: "source",
		statement: `
CREATE TABLE source (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  tmdb_id     INTEGER,
  season      INTEGER,
  episode     INTEGER,
  kind        TEXT,                 -- cms | pan | bt
  quality     TEXT,                 -- 2160p / 1080p / 720p
  locator     TEXT,
  alive       INTEGER DEFAULT 1,    -- 0 = 已探测失效
  priority    INTEGER,              -- 由 rules.yaml 算出
  checked_at  INTEGER
)`,
	},
	{
		table: "artifact",
		statement: `
CREATE TABLE artifact (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  tmdb_id    INTEGER, season INTEGER, episode INTEGER,
  path       TEXT,                  -- /vol2/…/tv/剧名 (年份)/剧名 S01E01.strm
  kind       TEXT,                  -- strm | mp4
  written_at INTEGER,
  scanned    INTEGER DEFAULT 0,     -- 飞牛是否已扫描确认
  verified_at INTEGER,              -- 最后一次 L1 结构校验通过的时间（NULL = 从未验证）
  task_id    INTEGER,               -- download_job that produced this artifact (NULL = no local download provenance)
  format     TEXT,                  -- container/format (NULL = no local download provenance)
  bytes      INTEGER,               -- file size in bytes (NULL = no local download provenance)
  UNIQUE(path)
)`,
	},
	{
		// the withdrawal marker is its own table, not a title state.
		// A title marker has NULL season/episode (covers every episode, including
		// future ones); an episode marker requires both and they must be > 0. The
		// CHECK mirrors registry.ValidWithdrawal so a hand-written INSERT cannot
		// create a half-scoped marker.
		table: "withdrawal",
		statement: `
CREATE TABLE withdrawal (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  tmdb_id    INTEGER NOT NULL,
  media_type TEXT,                  -- tv | movie（记录/报告用；registry 以 tmdb_id 为键）
  scope      TEXT NOT NULL,         -- title | episode
  season     INTEGER,
  episode    INTEGER,
  intent_id  TEXT,                  -- 产生该标记的计划 intent；NULL = 非计划写入
  note       TEXT,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  restored_at INTEGER,              -- NULL = 生效；有值 = 已恢复（保留为历史）
  CHECK (media_type IS NULL OR media_type != 'movie' OR scope = 'title'),
  CHECK (scope IN ('title', 'episode')),
  CHECK ((scope = 'title' AND season IS NULL AND episode IS NULL)
      OR (scope = 'episode' AND season IS NOT NULL AND season > 0
          AND episode IS NOT NULL AND episode > 0))
)`,
	},
	{
		// One *active* marker per (work, scope, coordinates); restored rows are
		// history and may repeat. COALESCE is required for the title scope: SQLite
		// treats NULLs as distinct, so a plain UNIQUE would allow two title markers
		// for one work. See EnsureWithdrawalIntent.
		table: "ux_withdrawal_scope",
		statement: `
CREATE UNIQUE INDEX ux_withdrawal_scope
ON withdrawal (tmdb_id, scope, COALESCE(season, -1), COALESCE(episode, -1))
WHERE restored_at IS NULL`,
	},
	{
		// Old-plan protection looks up (scope, intent) in history; keep it cheap.
		table: "ix_withdrawal_intent",
		statement: `
CREATE INDEX ix_withdrawal_intent
ON withdrawal (tmdb_id, scope, intent_id, restored_at)`,
	},
	{
		table: "user_state",
		statement: `
CREATE TABLE user_state (
  tmdb_id    INTEGER PRIMARY KEY,
  favorited  INTEGER DEFAULT 0,
  watched_to INTEGER,               -- 看到第几集
  last_seen  INTEGER
)`,
	},
	{
		table: "decision_queue",
		statement: `
CREATE TABLE decision_queue (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  kind        TEXT,                 -- match_ambiguous | no_source | scan_failed | download_stuck
  payload     TEXT,                 -- JSON：候选、原始文件名、错误
  created_at  INTEGER,
  resolved_at INTEGER,
  resolution  TEXT,
  dedupe_key  TEXT                  -- 未 resolve 的去重键（见 internal/store/decision.go）
)`,
	},
	{
		table: "ux_decision_queue_pending_dedupe",
		statement: `CREATE UNIQUE INDEX ux_decision_queue_pending_dedupe
ON decision_queue (kind, dedupe_key)
WHERE resolved_at IS NULL AND dedupe_key IS NOT NULL`,
	},
	{
		table: "event",
		statement: `
CREATE TABLE event (
  id      INTEGER PRIMARY KEY AUTOINCREMENT,
  at      INTEGER,
  topic   TEXT,                     -- title.available / episode.materialized / source.probe …
  payload TEXT
)`,
	},
	{
		// NULL-safe uniqueness for source. A plain UNIQUE(tmdb_id, season, ...)
		// would be useless: SQLite treats NULLs as distinct, so any row with a
		// NULL column escapes the constraint. COALESCE folds NULL into a sentinel
		// so the index really enforces one row per identity even when some parts
		// are unknown. UpsertSource compares using `IS ?` for the same NULL-safe reason.
		table: "ux_source_identity",
		statement: `
CREATE UNIQUE INDEX ux_source_identity
ON source (
  COALESCE(tmdb_id, -1),
  COALESCE(season, -1),
  COALESCE(episode, -1),
  COALESCE(kind, ''),
  COALESCE(quality, ''),
  COALESCE(locator, '')
)`,
	},
	{
		table: "alias",
		statement: `
CREATE TABLE alias (
  raw     TEXT PRIMARY KEY,         -- 原始标题（CMS / 种子里的）
  tmdb_id INTEGER,
  note    TEXT
)`,
	},
	{
		// Usage counters stay in the registry instead of being written back to
		// corrections.yaml: the rule text lives in YAML, its usage evidence
		// lives here, so AI can delete dead rules without touching git on every hit.
		table: "correction_stat",
		statement: `
CREATE TABLE correction_stat (
  pattern     TEXT PRIMARY KEY,
  hits        INTEGER NOT NULL DEFAULT 0,
  last_hit_at INTEGER
)`,
	},
	{
		// One explicit save decision per active/paused scope; the
		// partial index below folds NULL coordinates so a title/season intent
		// cannot be duplicated. Canceled rows are history.
		table: "local_save_intent",
		statement: `
CREATE TABLE local_save_intent (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  tmdb_id        INTEGER NOT NULL,
  media_type     TEXT NOT NULL,
  scope          TEXT NOT NULL,      -- title | season | episode
  season         INTEGER,
  episode        INTEGER,
  mode           TEXT NOT NULL,      -- off | on | follow_favorite（首版只启用 on）
  target_quality TEXT NOT NULL DEFAULT '',
  state          TEXT NOT NULL,      -- active | paused | canceled
  revision       INTEGER NOT NULL DEFAULT 1,
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL,
  canceled_at    INTEGER,
  CHECK (media_type IN ('tv', 'movie')),
  CHECK (scope IN ('title', 'season', 'episode')),
  CHECK (mode IN ('off', 'on', 'follow_favorite')),
  CHECK (state IN ('active', 'paused', 'canceled')),
  CHECK (media_type = 'tv' OR scope = 'title'),
  CHECK ((scope = 'title' AND season IS NULL AND episode IS NULL)
      OR (scope = 'season' AND season IS NOT NULL AND season > 0 AND episode IS NULL)
      OR (scope = 'episode' AND season IS NOT NULL AND season > 0
          AND episode IS NOT NULL AND episode > 0))
)`,
	},
	{
		table: "ux_local_save_intent_active",
		statement: `
CREATE UNIQUE INDEX ux_local_save_intent_active
ON local_save_intent (
  tmdb_id, media_type, scope, COALESCE(season, -1), COALESCE(episode, -1)
)
WHERE state IN ('active', 'paused')`,
	},
	{
		table: "ix_local_save_intent_tmdb",
		statement: `
CREATE INDEX ix_local_save_intent_tmdb
ON local_save_intent (tmdb_id, state)`,
	},
	{
		// An exclusion is a persisted "do not auto-save" decision;
		// restored rows are history. NULL season/episode covers the whole work.
		table: "local_save_exclusion",
		statement: `
CREATE TABLE local_save_exclusion (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  tmdb_id     INTEGER NOT NULL,
  media_type  TEXT NOT NULL DEFAULT '',
  season      INTEGER,
  episode     INTEGER,
  reason      TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  restored_at INTEGER,
  CHECK ((season IS NULL AND episode IS NULL)
      OR (season IS NOT NULL AND season > 0
          AND episode IS NOT NULL AND episode > 0))
)`,
	},
	{
		table: "ux_local_save_exclusion_active",
		statement: `
CREATE UNIQUE INDEX ux_local_save_exclusion_active
ON local_save_exclusion (tmdb_id, COALESCE(season, -1), COALESCE(episode, -1))
WHERE restored_at IS NULL`,
	},
	{
		table: "ix_local_save_exclusion_tmdb",
		statement: `
CREATE INDEX ix_local_save_exclusion_tmdb
ON local_save_exclusion (tmdb_id, restored_at)`,
	},
	{
		// One active job per (media_type, tmdb_id, season, episode,
		// target_quality). Terminal rows stay as history, so the partial index
		// excludes completed/failed/canceled instead of using a table UNIQUE.
		table:     "download_job",
		statement: createDownloadJob,
	},
	{
		table: "ux_download_job_active",
		statement: `
CREATE UNIQUE INDEX ux_download_job_active
ON download_job (
  media_type, tmdb_id, COALESCE(season, -1), COALESCE(episode, -1),
  target_quality
)
WHERE state NOT IN ('completed', 'failed', 'canceled')`,
	},
	{
		table: "ix_download_job_state_next",
		statement: `
CREATE INDEX ix_download_job_state_next
ON download_job (state, next_attempt_at, id)`,
	},
	{
		table: "ix_download_job_tmdb",
		statement: `
CREATE INDEX ix_download_job_tmdb
ON download_job (tmdb_id, season, episode)`,
	},
	{
		// Downloader-specific facts belong here, not in the job
		// state machine. external_id is the downloader's handle (for qB, the
		// infohash recorded in download_torrent).
		table: "download_attempt",
		statement: `
CREATE TABLE download_attempt (
  id                     INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id                 INTEGER NOT NULL,
  generation             INTEGER NOT NULL,
  candidate_snapshot     TEXT,
  prowlarr_guid          TEXT,
  payload_ref            TEXT,
  payload_sha256         TEXT,
  downloader_kind        TEXT NOT NULL DEFAULT '',
  downloader_instance_id TEXT NOT NULL DEFAULT '',
  external_id            TEXT,
  external_state         TEXT,
  save_path              TEXT,
  tags                   TEXT,
  category               TEXT,
  submission_state       TEXT NOT NULL DEFAULT 'pending',
  submitted_at           INTEGER,
  submit_count           INTEGER NOT NULL DEFAULT 0,
  last_seen_at           INTEGER,
  stall_since            INTEGER,
  last_downloaded        INTEGER NOT NULL DEFAULT 0,
  failure_class          TEXT,
  created_at             INTEGER NOT NULL,
  updated_at             INTEGER NOT NULL,
  CHECK (generation > 0),
  CHECK (submission_state IN ('pending', 'submitted', 'confirmed', 'unknown', 'failed'))
)`,
	},
	{
		table: "ux_download_attempt_generation",
		statement: `
CREATE UNIQUE INDEX ux_download_attempt_generation
ON download_attempt (job_id, generation)`,
	},
	{
		table: "ix_download_attempt_external",
		statement: `
CREATE INDEX ix_download_attempt_external
ON download_attempt (downloader_kind, downloader_instance_id, external_id)`,
	},
	{
		// The infohash is a torrent fact; the attempt references it
		// through external_id. ownership records what is known, and unresolved is
		// the default: nothing is imported or adopted automatically.
		table: "download_torrent",
		statement: `
CREATE TABLE download_torrent (
  id                     INTEGER PRIMARY KEY AUTOINCREMENT,
  downloader_kind        TEXT NOT NULL,
  downloader_instance_id TEXT NOT NULL,
  infohash               TEXT NOT NULL,
  ownership              TEXT NOT NULL DEFAULT 'unresolved',
  expected_save_path     TEXT,
  expected_category      TEXT,
  created_at             INTEGER NOT NULL,
  last_observed_at       INTEGER,
  CHECK (ownership IN ('managed', 'external', 'unresolved'))
)`,
	},
	{
		table: "ux_download_torrent_identity",
		statement: `
CREATE UNIQUE INDEX ux_download_torrent_identity
ON download_torrent (downloader_kind, downloader_instance_id, infohash)`,
	},
	{
		// Per-episode ledger for pack recovery. Packs stay disabled
		// initially, but the ledger lets a later release record partial progress
		// without re-downloading the whole pack.
		table: "download_attempt_episode",
		statement: `
CREATE TABLE download_attempt_episode (
  attempt_id        INTEGER NOT NULL,
  season            INTEGER NOT NULL,
  episode           INTEGER NOT NULL,
  state             TEXT NOT NULL,
  source_file_index INTEGER,
  source_rel_path   TEXT,
  library_path      TEXT,
  bytes             INTEGER,
  sha256            TEXT,
  artifact_id       INTEGER,
  error_class       TEXT,
  updated_at        INTEGER NOT NULL,
  PRIMARY KEY (attempt_id, season, episode),
  CHECK (season > 0 AND episode > 0),
  CHECK (state IN ('planned', 'verified', 'published', 'registered',
                   'retired', 'not_in_release', 'rejected', 'withdrawn'))
)`,
	},
	{
		table: "ix_download_attempt_episode_state",
		statement: `
CREATE INDEX ix_download_attempt_episode_state
ON download_attempt_episode (state, updated_at)`,
	},
	{
		// Publish/rollback evidence. prepared must be written before
		// the file is visible; version is the optimistic CAS counter.
		table: "library_ingest",
		statement: `
CREATE TABLE library_ingest (
  id                    INTEGER PRIMARY KEY AUTOINCREMENT,
  attempt_id            INTEGER NOT NULL,
  media_type            TEXT NOT NULL,
  tmdb_id               INTEGER NOT NULL,
  season                INTEGER,
  episode               INTEGER,
  state                 TEXT NOT NULL,
  media_root_id         TEXT,
  staging_path          TEXT NOT NULL,
  staged_dev            INTEGER NOT NULL CHECK (staged_dev > 0),
  staged_ino            INTEGER NOT NULL CHECK (staged_ino > 0),
  staged_sha256         TEXT NOT NULL,
  staged_bytes          INTEGER NOT NULL DEFAULT 0,
  format                TEXT NOT NULL DEFAULT '',
  final_path            TEXT NOT NULL,
  old_strm_artifact_id  INTEGER,
  old_strm_path         TEXT,
  old_strm_sha256       TEXT,
  rollback_archive_path TEXT,
  version               INTEGER NOT NULL DEFAULT 1,
  prepared_version      INTEGER NOT NULL DEFAULT 1,
  committed_version     INTEGER,
  rollback_reason       TEXT,
  cleaned_at            INTEGER,
  scan_notified_at      INTEGER,
  created_at            INTEGER NOT NULL,
  updated_at            INTEGER NOT NULL,
  finished_at           INTEGER,
  CHECK (media_type IN ('tv', 'movie')),
  CHECK (state IN ('prepared', 'published', 'committed',
                   'rolling_back', 'rolled_back')),
  CHECK ((media_type = 'tv' AND season IS NOT NULL AND season > 0
          AND episode IS NOT NULL AND episode > 0)
      OR (media_type = 'movie' AND season IS NULL AND episode IS NULL))
)`,
	},
	{
		table: "ux_library_ingest_open",
		statement: `
CREATE UNIQUE INDEX ux_library_ingest_open
ON library_ingest (attempt_id)
WHERE state IN ('prepared', 'published', 'rolling_back')`,
	},
	{
		table: "ix_library_ingest_attempt",
		statement: `
CREATE INDEX ix_library_ingest_attempt
ON library_ingest (attempt_id, state)`,
	},
	{
		table: "ix_library_ingest_state",
		statement: `
CREATE INDEX ix_library_ingest_state
ON library_ingest (state, id)`,
	},
}

const createDownloadJob = `
CREATE TABLE download_job (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  idem_key        TEXT NOT NULL DEFAULT '',
  media_type      TEXT NOT NULL,
  tmdb_id         INTEGER NOT NULL,
  season          INTEGER,
  episode         INTEGER,
  target_quality  TEXT NOT NULL,
  state           TEXT NOT NULL,
  version         INTEGER NOT NULL DEFAULT 1,
  intent_id       INTEGER,
  intent_revision INTEGER,
  attempt_no      INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER,
  resume_state    TEXT,
  wait_reason     TEXT,
  error_class     TEXT,
  error_detail    TEXT,
  created_at      INTEGER NOT NULL,
  updated_at      INTEGER NOT NULL,
  finished_at     INTEGER,
  authorization   TEXT NOT NULL,
  CHECK (media_type IN ('tv', 'movie')),
  CHECK (state IN ('requested', 'searching', 'queued', 'downloading',
                   'verifying', 'ingesting', 'completed', 'waiting',
                   'failed', 'canceled')),
  CHECK ((media_type = 'tv' AND season IS NOT NULL AND season > 0
          AND episode IS NOT NULL AND episode > 0)
      OR (media_type = 'movie' AND season IS NULL AND episode IS NULL))
)`
