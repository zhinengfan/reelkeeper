package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/events"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// defaultEventPollInterval is the events.tail polling cadence. A long-lived
// connection is deliberately not used: this is a low-volume, single-user
// stream, and polling survives rk serve restarts for free.
const defaultEventPollInterval = time.Second

// eventsTailOptions holds the flags of "rk events tail".
type eventsTailOptions struct {
	since int64  // -1 = start at the current end of the stream.
	topic string // Topic filter, wildcards allowed.
	// limit > 0 makes the command exit after that many matching events instead
	// of following the stream. A one-shot query serves "what did the
	// last playback attempt fail with"; a long-running tail is the wrong tool for
	// an agent that only wants the rows.
	limit int
}

// newEventsCmd builds the "rk events" command group.
func newEventsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Read lifecycle events",
		Long:  "Use tail to follow new events or recent to inspect the latest matches.",
	}
	cmd.AddCommand(newEventsTailCmd())
	cmd.AddCommand(newEventsRecentCmd())
	return cmd
}

// newEventsTailCmd builds "rk events tail".
func newEventsTailCmd() *cobra.Command {
	opts := &eventsTailOptions{}
	cmd := &cobra.Command{
		Use:   "tail",
		Short: "Follow events in increasing ID order",
		Long: `Poll once a second until Ctrl-C or --limit. Start after the latest event by default.
Use --since 0 to replay everything or --since ID to resume. Use --json for NDJSON.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runEventsTail(cmd, opts)
		},
	}

	cmd.Flags().Int64Var(&opts.since, "since", -1,
		"Start after this event ID (default: latest, 0 replays all)")
	cmd.Flags().StringVar(&opts.topic, "topic", events.TopicAll,
		"Filter by topic pattern (title.* or *)")
	cmd.Flags().IntVar(&opts.limit, "limit", 0,
		"Stop after N matches (0 follows indefinitely)")
	return cmd
}

// runEventsTail opens the registry, wires Ctrl-C, and streams events to the
// command's stdout (which tests can redirect with cmd.SetOut).
func runEventsTail(cmd *cobra.Command, opts *eventsTailOptions) error {
	asJSON, err := cmd.Flags().GetBool("json")
	if err != nil {
		return fmt.Errorf("events tail: read --json: %w", err)
	}
	configPath, err := cmd.Flags().GetString("config")
	if err != nil {
		return fmt.Errorf("events tail: read --config: %w", err)
	}

	dbPath := registryDBPath(configPath)
	st, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("events tail: open registry %q: %w", dbPath, err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return tailEvents(ctx, st, cmd.OutOrStdout(), tailOptions{
		since: opts.since,
		topic: opts.topic,
		json:  asJSON,
		poll:  defaultEventPollInterval,
		limit: opts.limit,
	})
}

// eventsRecentOptions holds the flags of "rk events recent".
type eventsRecentOptions struct {
	topic string
	limit int
}

// recentScanLimit bounds how many rows `events recent` walks backwards while
// looking for topic matches. Playback/lifecycle streams are low-volume; the cap
// keeps a rare-topic query from scanning an arbitrarily large history.
const recentScanLimit = 10000

// newEventsRecentCmd builds "rk events recent".
func newEventsRecentCmd() *cobra.Command {
	opts := &eventsRecentOptions{}
	cmd := &cobra.Command{
		Use:   "recent",
		Short: "Print the latest matching events in chronological order",
		Long:  "Example: rk events recent --topic play.failed --limit 5 --json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runEventsRecent(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.topic, "topic", events.TopicAll,
		"Filter by topic pattern (play.* or *)")
	cmd.Flags().IntVar(&opts.limit, "limit", 20,
		"Number of recent matches (1-1000)")
	return cmd
}

// runEventsRecent opens the registry and prints the newest matching events.
func runEventsRecent(cmd *cobra.Command, opts *eventsRecentOptions) error {
	asJSON, err := cmd.Flags().GetBool("json")
	if err != nil {
		return fmt.Errorf("events recent: read --json: %w", err)
	}
	configPath, err := cmd.Flags().GetString("config")
	if err != nil {
		return fmt.Errorf("events recent: read --config: %w", err)
	}
	limit := opts.limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 1000 {
		limit = 1000
	}

	dbPath := registryDBPath(configPath)
	st, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("events recent: open registry %q: %w", dbPath, err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return recentEvents(ctx, st, cmd.OutOrStdout(), opts.topic, limit, asJSON)
}

// recentEvents walks the stream backwards until it has `limit` matches (or the
// scan cap) and prints them oldest-first. The backwards walk is what makes
// "recent" mean recent; tail's forward loop would return the earliest rows.
func recentEvents(ctx context.Context, st *store.Store, out io.Writer, topic string, limit int, asJSON bool) error {
	if st == nil {
		return errors.New("events recent: nil store")
	}
	if limit <= 0 {
		limit = 20
	}
	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)

	var matched []registry.Event
	cursor := int64(1 << 62) // All ids are below this; 0 is a real id.
	scanned := 0
	for len(matched) < limit && scanned < recentScanLimit {
		batch, err := st.EventsBefore(ctx, cursor, 200)
		if err != nil {
			return fmt.Errorf("events recent: read events before %d: %w", cursor, err)
		}
		if len(batch) == 0 {
			break
		}
		for _, row := range batch {
			scanned++
			cursor = row.ID
			if topicSelected(topic, row) {
				matched = append(matched, row)
				if len(matched) >= limit {
					break
				}
			}
		}
		if len(batch) < 200 {
			break
		}
	}
	// The walk collected newest-first; print in append order.
	for i := len(matched) - 1; i >= 0; i-- {
		if err := writeEventLine(out, encoder, matched[i], asJSON); err != nil {
			return fmt.Errorf("events recent: write output: %w", err)
		}
	}
	return nil
}

// tailOptions is the testable core of "rk events tail".
type tailOptions struct {
	since int64
	topic string
	json  bool
	poll  time.Duration // Default: 1s.
	batch int           // Rows per query; larger only affects catch-up speed.
	// limit > 0 stops after that many matching events (a one-shot query).
	limit int
}

// eventLine is the NDJSON shape. Payload is embedded as raw JSON rather than a
// quoted string so `jq .payload.tmdb_id` works directly.
type eventLine struct {
	ID      int64           `json:"id"`
	At      int64           `json:"at"`
	Topic   string          `json:"topic"`
	Payload json.RawMessage `json:"payload"`
}

// tailEvents polls EventsSince and writes one line per event until ctx is done.
// It returns nil on cancellation: Ctrl-C is a normal way to end a tail.
func tailEvents(ctx context.Context, st *store.Store, out io.Writer, opts tailOptions) error {
	if st == nil {
		return errors.New("events tail: nil store")
	}
	if opts.poll <= 0 {
		opts.poll = defaultEventPollInterval
	}
	if opts.batch <= 0 {
		opts.batch = 200
	}

	since := opts.since
	if since < 0 {
		latest, err := events.LatestEventID(ctx, st)
		if err != nil {
			return fmt.Errorf("events tail: find latest event id: %w", err)
		}
		since = latest
	}

	encoder := json.NewEncoder(out)
	encoder.SetEscapeHTML(false)
	printed := 0

	for {
		batch, err := st.EventsSince(ctx, since, opts.batch)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("events tail: read events after %d: %w", since, err)
		}

		for _, row := range batch {
			// Advance even when the topic filter skips the row, or a filtered
			// tail would keep re-reading the same rows forever.
			since = row.ID
			if !topicSelected(opts.topic, row) {
				continue
			}
			if err := writeEventLine(out, encoder, row, opts.json); err != nil {
				return fmt.Errorf("events tail: write output: %w", err)
			}
			printed++
			if opts.limit > 0 && printed >= opts.limit {
				return nil
			}
		}

		if ctx.Err() != nil {
			return nil
		}
		if len(batch) == opts.batch {
			continue // Still catching up on a backlog; do not sleep yet.
		}
		timer := time.NewTimer(opts.poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// topicSelected applies the --topic filter to one row.
func topicSelected(pattern string, row registry.Event) bool {
	topic := ""
	if row.Topic != nil {
		topic = *row.Topic
	}
	return events.MatchTopic(pattern, topic)
}

// writeEventLine renders one event as NDJSON or as a tab-separated text line.
func writeEventLine(out io.Writer, encoder *json.Encoder, row registry.Event, asJSON bool) error {
	id := row.ID
	var at int64
	if row.At != nil {
		at = *row.At
	}
	topic := ""
	if row.Topic != nil {
		topic = *row.Topic
	}
	payload := json.RawMessage("null")
	if row.Payload != nil {
		if json.Valid([]byte(*row.Payload)) {
			payload = json.RawMessage(*row.Payload)
		} else {
			// The column is written by json.Marshal, so this is defensive only.
			encoded, _ := json.Marshal(*row.Payload)
			payload = encoded
		}
	}

	if asJSON {
		return encoder.Encode(eventLine{ID: id, At: at, Topic: topic, Payload: payload})
	}
	_, err := fmt.Fprintf(out, "%d\t%s\t%s\t%s\n",
		id, time.Unix(at, 0).Format(time.RFC3339), topic, payload)
	return err
}

// registryDBPath resolves the registry database from the global --config flag.
// --config may name the data directory or any YAML file inside it; the database
// always lives next to the configuration as registry.db.
func registryDBPath(configPath string) string {
	return filepath.Join(resolveDataDir(&globalOptions{config: configPath}), "registry.db")
}
