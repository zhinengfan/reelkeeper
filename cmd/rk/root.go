// Package main implements the rk command-line interface. The shared
// orchestration lives in internal/pipeline and internal/lifecycle so that
// `rk auto`, `rk serve` and manual commands all walk the same state machine.
package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	rklog "github.com/zhinengfan/reelkeeper/internal/log"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

// globalOptions holds the flags shared by every rk subcommand.
type globalOptions struct {
	config   string // Config directory or file; empty = default data directory.
	json     bool   // Machine-readable output.
	logLevel string // Structured log level: debug / info / warn / error.
}

// parseLogLevel maps the --log-level flag onto a rklog.Level. The accepted
// names are the logger's own wire names (Level.String), so what the flag takes
// is exactly what a log line carries.
func parseLogLevel(value string) (rklog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "debug":
		return rklog.LevelDebug, nil
	case "info":
		return rklog.LevelInfo, nil
	case "warn":
		return rklog.LevelWarn, nil
	case "error":
		return rklog.LevelError, nil
	default:
		return rklog.LevelInfo, fmt.Errorf("--log-level %q: must be one of debug, info, warn, error", value)
	}
}

func buildRootCmd(started *bool) *cobra.Command {
	opts := &globalOptions{}
	var version bool
	cmd := &cobra.Command{
		Use:   "rk",
		Short: "Manage a ReelKeeper media library",
		Long:  "Discover and match titles, manage media files, and check playback.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if version {
				return printVersion(cmd.OutOrStdout(), opts.json)
			}
			return cmd.Help()
		},
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(opts.config) == "" {
				opts.config = strings.TrimSpace(os.Getenv("RK_CONFIG"))
			}
			// Minimal observability: structured lines go to stderr so
			// stdout stays machine-readable for --json. The packages that log
			// (store schema, lifecycle steps, download transitions, playback)
			// write through this default logger. --log-level decides how much
			// of a round they show: debug adds the no-op steps; warn/error
			// narrow the stream to what needs eyes.
			level, err := parseLogLevel(opts.logLevel)
			if err != nil {
				if isWithdrawCommand(cmd) {
					return new(withdrawRun).finish(cmd, opts.json, invalidArgument("%w", err), nil)
				}
				return err
			}
			rklog.SetDefault(rklog.New(os.Stderr, level))
			// --json keeps stdout machine-readable: log write-failure notes
			// stay on stderr only, never mixed into the JSON document.
			rklog.SetReportStdout(opts.json)
			return nil
		},
	}

	cmd.PersistentFlags().StringVar(&opts.config, "config", "", "Config file or directory (default RK_CONFIG, then "+defaultDataDir+")")
	cmd.PersistentFlags().BoolVar(&opts.json, "json", false, "Print JSON for scripts")
	cmd.PersistentFlags().StringVar(&opts.logLevel, "log-level", "info", "Log level: debug, info, warn, or error")

	cmd.Flags().BoolVar(&version, "version", false, "Show build information")
	cmd.AddCommand(
		&cobra.Command{Use: "version", Short: "Show build information", RunE: func(cmd *cobra.Command, _ []string) error {
			return printVersion(cmd.OutOrStdout(), opts.json)
		}},
		newServeCmd(opts),
		newPanelCmd(opts),
		newAgentCmd(opts),
		newAutoCmd(opts),
		newStatusCmd(),
		newDiscoverCmd(),
		newMatchCmd(),
		newSourceCmd(),
		newEpisodeCmd(opts),
		newLibraryCmd(opts),
		newDownloadCmd(opts),
		newScanCmd(),
		newQueueCmd(),
		newEventsCmd(),
		newRulesCmd(),
		newDoctorCmd(),
		newDBCmd(opts),
		newArtifactCmd(),
	)
	setCommandDefaults(cmd, started)
	return cmd
}

const sourcesHelp = "Path to sources.yaml (overrides --config and RK_CONFIG)"
const registryHint = "Check --config, RK_CONFIG and the config volume mount"

func setCommandDefaults(cmd *cobra.Command, started *bool) {
	if cmd.Args == nil {
		cmd.Args = cobra.NoArgs
	}
	if !cmd.Runnable() {
		cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	}
	// Cobra validates arguments and flag groups before calling RunE.
	if run := cmd.RunE; run != nil {
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			*started = true
			if !offlineCommand(cmd) && cmd.CommandPath() != "rk serve" {
				global := globalFlags(cmd)
				check := store.CheckStartup
				if cmd.CommandPath() == "rk rules apply" || cmd.CommandPath() == "rk rules rollback" {
					check = store.CheckConfigWrite
				}
				if err := check(cmd.Context(), resolveDataDir(global)); err != nil {
					return dbError(cmd, global, err)
				}
			}
			return run(cmd, args)
		}
	}
	for _, child := range cmd.Commands() {
		setCommandDefaults(child, started)
	}
}

// Offline copies remain available for inspection and explicit reconciliation.
// Do this before commands can start external clients or update documents.
func offlineCommand(cmd *cobra.Command) bool {
	if cmd.Parent() != nil && cmd.Parent().CommandPath() == "rk db maintenance" {
		return true
	}
	switch cmd.CommandPath() {
	case "rk", "rk version", "rk status", "rk db check", "rk db preflight", "rk source catalog",
		"rk download list", "rk download show", "rk download why", "rk events recent", "rk events tail",
		"rk rules list", "rk rules validate", "rk panel status", "rk panel close", "rk agent status":
		return true
	case "rk db snapshot", "rk rules rollback":
		list, _ := cmd.Flags().GetBool("list")
		return list
	}
	return false
}

func execute() error {
	var started bool
	root := buildRootCmd(&started)
	cmd, err := root.ExecuteC()
	if err != nil && (cmd == root || cmd.Name() == "library") {
		// Cobra treats a bare unknown option as taking the next word. If
		// that word was a command name, recover only the error destination.
		if leaf := withdrawErrorDestination(root, os.Args[1:]); leaf != nil {
			return rejectWithdrawFlags(leaf, os.Args[1:], invalidArgument("invalid global option before command: %w", err))
		}
	}
	if err != nil && !started {
		return usageError{err}
	}
	return err
}

func isWithdrawCommand(cmd *cobra.Command) bool {
	return cmd.Parent() != nil && cmd.Parent().Name() == "library" && (cmd.Name() == "withdraw" || cmd.Name() == "restore")
}

func withdrawErrorDestination(root *cobra.Command, args []string) *cobra.Command {
	var words []string
	for i := 0; i < len(args) && len(words) < 2; i++ {
		arg := args[i]
		if arg == "--" {
			return nil
		}
		if !strings.HasPrefix(arg, "-") {
			words = append(words, arg)
			continue
		}
		opt := root.PersistentFlags().Lookup(strings.TrimPrefix(arg, "--"))
		if opt != nil && opt.NoOptDefVal == "" {
			i++
		}
	}
	cmd, _, err := root.Find(words)
	if err == nil && isWithdrawCommand(cmd) {
		return cmd
	}
	return nil
}
