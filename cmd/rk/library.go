package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
	"github.com/zhinengfan/reelkeeper/internal/lifecycle"
	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// newLibraryCmd builds the "rk library" command group.
func newLibraryCmd(global *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "library",
		Short: "Inspect and manage the media library",
	}
	cmd.AddCommand(newInventoryCmd(false), newInventoryCmd(true), newLibrarySyncCmd(), newLibraryCheckCmd(), newLibraryReconcileCmd(),
		newLibraryCapacityCmd(), newLibraryCleanupCmd(), newLibraryStateCmd(),
		newLibraryWithdrawCmd(), newLibraryRestoreCmd(), newCheckWriteCmd(),
		newLibrarySaveCmd(global))
	return cmd
}

// librarySyncOptions holds the flags of "rk library sync".
type librarySyncOptions struct {
	base    string
	timeout time.Duration
}

// newLibrarySyncCmd builds "rk library sync".
func newLibrarySyncCmd() *cobra.Command {
	opts := &librarySyncOptions{}
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Sync favorites and watch progress from FNTV",
		Long: `Sync FNTV favorites and progress into user_state. Progress moves Available titles to Watching.
Without FNTV_TOKEN the command skips sync and exits successfully.
Set the API address with --base, FNTV_BASE or fntv.base in sources.yaml, in that order.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runLibrarySync(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.base, "base", "",
		"FNTV API base URL (defaults to FNTV_BASE or fntv.base in sources.yaml)")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 20*time.Second, "Timeout per FNTV API request")
	return cmd
}

// runLibrarySync executes the command and renders its result.
func runLibrarySync(cmd *cobra.Command, opts *librarySyncOptions) error {
	global := globalFlags(cmd)

	token := fntv.TokenFromEnv()
	base, warnings, baseErr := resolveLibraryBase(opts.base, token, global)
	libraryWarnings(cmd.ErrOrStderr(), "rk library sync", warnings)
	if baseErr != nil {
		return baseErr
	}

	settings, err := fntvSettings(resolveDataDir(global), sourceDocument(resolveSourcesPath(global, "")), base)
	if err != nil {
		return err
	}
	client := lifecycle.NewFeiniuClient(lifecycle.FeiniuConfig{
		BaseURL: base,
		Token:   settings.Token,
		Signing: settings.Signing,
		Timeout: opts.timeout,
	})

	ctx := cmd.Context()
	var engine *lifecycle.Engine
	if client.TokenConfigured() {
		if err := client.SigningError(); err != nil {
			return fmt.Errorf("library sync: %w", err)
		}
		// The registry is only needed when there is something to write. The
		// no-token path must not create files or fail on a missing data dir.
		dir := resolveDataDir(global)
		dbPath := filepath.Join(dir, "registry.db")

		registryStore, err := store.Open(dbPath)
		if err != nil {
			return fmt.Errorf("library sync: open registry %q: %w", dbPath, err)
		}
		defer registryStore.Close()

		aux, err := lifecycle.OpenRegistry(dbPath)
		if err != nil {
			return fmt.Errorf("library sync: open user_state store: %w", err)
		}
		defer aux.Close()

		var ruleEngine *rules.Engine
		if loaded, loadErr := rules.Load(dir); loadErr != nil {
			fmt.Fprintf(cmd.ErrOrStderr(),
				"warn: library sync: rules.yaml unavailable, syncing progress only (%v)\n", loadErr)
		} else {
			ruleEngine = loaded
			libraryWarnings(cmd.ErrOrStderr(), "rk library sync", loaded.Warnings())
		}

		engine = lifecycle.New(registryStore, ruleEngine,
			lifecycle.WithUserStates(aux),
			lifecycle.WithArtifacts(aux),
			lifecycle.WithSourceRows(aux),
			lifecycle.WithLogger(rklog.Default()),
		)
	}

	result, err := lifecycle.SyncLibrary(ctx, engine, client)
	if err != nil {
		printSyncMessages(cmd.ErrOrStderr(), result, "rk library sync: ")
		return fmt.Errorf("library sync: %w", err)
	}

	if global.json {
		// The warnings are part of the JSON document (`warnings`), so stdout stays
		// a single parseable object. Nothing is duplicated on stderr here.
		return encodeJSON(cmd.OutOrStdout(), result)
	}

	out := cmd.OutOrStdout()
	if !result.TokenConfigured {
		fmt.Fprintln(out, "library sync: skipped (FNTV_TOKEN is unset)")
		return nil
	}
	// the "N records had no tmdb id" warning has to be visible in
	// the text output too, not only in --json.
	printSyncMessages(cmd.ErrOrStderr(), result, "library sync: ")
	fmt.Fprintf(out, "library sync: records=%d user_states=%d watching=%d skipped=%d warnings=%d reachable=%t\n",
		result.Records, result.UserStates, result.Watching, result.Skipped,
		len(result.Warnings), result.FeiniuReachable)
	return nil
}

// resolveLibraryBase implements the address precedence:
// --base > FNTV_BASE > sources.yaml fntv.base > error. It deliberately has no
// loopback default: inside a container 127.0.0.1 is the container itself, which
// is why every real deployment used to need a hand-exported FNTV_BASE.
//
// Without a token nothing is ever sent (the sync is a local no-op), so a missing
// address is only an error when a request will actually be made.
func resolveLibraryBase(flagBase, token string, global *globalOptions) (string, []string, error) {
	if base := strings.TrimSpace(flagBase); base != "" {
		return base, nil, nil
	}
	var warnings []string
	if base := fntv.BaseFromEnv(); base != "" {
		return base, nil, nil
	}

	sourcesPath := resolveSourcesPath(global, "")
	sources, err := config.LoadSources(sourcesPath)
	switch {
	case err == nil:
		if base := strings.TrimSpace(sources.FNTv.Base); base != "" {
			return base, warnings, nil
		}
		if strings.TrimSpace(token) != "" {
			warnings = append(warnings,
				fmt.Sprintf("%s has no fntv.base", sourcesPath))
		}
	case !errors.Is(err, config.ErrNotFound):
		warnings = append(warnings, fmt.Sprintf("cannot read fntv.base from sources.yaml: %v", err))
	}

	if strings.TrimSpace(token) == "" {
		// No token → no network → the address is irrelevant.
		return "", warnings, nil
	}
	return "", warnings, fmt.Errorf(
		"library sync: set --base, FNTV_BASE or fntv.base in %s. "+
			"There is no default loopback address (http://127.0.0.1:8005).",
		sourcesPath)
}

// printSyncMessages renders the warnings and notes of one sync. "--json" keeps
// them in the document; the text command prints them where the operator reads.
func printSyncMessages(w io.Writer, result *lifecycle.SyncResult, prefix string) {
	if result == nil {
		return
	}
	for _, warning := range result.Warnings {
		fmt.Fprintf(w, "warn: %s%s\n", prefix, warning)
	}
	for _, note := range result.Notes {
		fmt.Fprintf(w, "hint: %s%s\n", prefix, note)
	}
}

func libraryWarnings(w io.Writer, command string, warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintf(w, "warn: %s: %s\n", command, warning)
	}
}
