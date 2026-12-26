package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/fntv"
)

// The exact wording is part of the operations contract:
// without a token the command must not pretend it triggered anything, and it
// must remind the operator that the normal inotify path still works.
const scanMissingTokenHint = "FNTV_TOKEN missing. Cannot trigger a scan. FNTV still detects new local files via inotify"

const scanAuthExpiredHint = "FNTV_TOKEN may have expired. Sign in to FNTV and copy the authorization header from a /v/api/v1 request in browser developer tools"

// scanTriggerOptions is the testable input of "rk scan trigger".
type scanTriggerOptions struct {
	library     string
	base        string
	timeout     time.Duration
	sourcesPath string
}

// scanTriggerResult is the --json document. Failure states set triggered=false
// and carry error/hint so scripts do not have to parse stderr.
type scanTriggerResult struct {
	Triggered   bool   `json:"triggered"`
	Libraries   int    `json:"libraries"`
	Scope       string `json:"scope,omitempty"`
	LibraryGUID string `json:"library,omitempty"`
	Base        string `json:"base,omitempty"`
	Error       string `json:"error,omitempty"`
	Hint        string `json:"hint,omitempty"`
	Warning     string `json:"warning,omitempty"`
}

// newScanCmd builds the "rk scan" command group.
func newScanCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scan",
		Short: "Manage FNTV scans",
	}
	cmd.AddCommand(newScanTriggerCmd())
	return cmd
}

// newScanTriggerCmd builds "rk scan trigger".
func newScanTriggerCmd() *cobra.Command {
	opts := &scanTriggerOptions{}
	cmd := &cobra.Command{
		Use:   "trigger",
		Short: "Trigger an FNTV library scan",
		Long:  "Rescan libraries to pick up missed changes and remove stale entries. FNTV detects new local files automatically.\nSet FNTV_TOKEN, FNTV_AUTHX_SALT and FNTV_AUTHX_API_KEY in the environment.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			global := globalFlags(cmd)
			opts.sourcesPath = resolveSourcesPath(global, "")
			return runScanTrigger(cmd.Context(), opts, cmd.OutOrStdout(), cmd.ErrOrStderr(), global.json)
		},
	}

	cmd.Flags().StringVar(&opts.library, "library", "",
		"Scan only this library GUID from mdb/list (default all)")
	cmd.Flags().StringVar(&opts.base, "base", "",
		"FNTV API base URL. Defaults to fntv.base, then FNTV_BASE, then "+fntv.DefaultBase)
	cmd.Flags().DurationVar(&opts.timeout, "timeout", 20*time.Second,
		"Timeout per FNTV API request")
	return cmd
}

// runScanTrigger executes the command, writing --json success/failure
// documents to out and human diagnostics to errOut.
func runScanTrigger(ctx context.Context, opts *scanTriggerOptions, out, errOut io.Writer, asJSON bool) error {
	if opts == nil {
		opts = &scanTriggerOptions{}
	}
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}

	base, warning := resolveScanBase(opts)
	settings, err := scanSettings(opts.sourcesPath, base)
	if err != nil {
		return err
	}
	if settings.Token == "" {
		hint := scanMissingTokenHint
		result := scanTriggerResult{
			Triggered: false,
			Libraries: 0,
			Base:      base,
			Error:     "missing_token",
			Hint:      hint,
			Warning:   warning,
		}
		writeScanFailure(out, errOut, result, asJSON)
		err := invalidArgument("scan trigger: %s", hint)
		if asJSON {
			return reportedError{err}
		}
		return err
	}

	settings.Timeout = opts.timeout
	client := fntv.New(settings)

	library := strings.TrimSpace(opts.library)
	result := scanTriggerResult{
		Triggered: true,
		Libraries: 1,
		Base:      base,
		Warning:   warning,
	}

	if library != "" {
		result.Scope = "library"
		result.LibraryGUID = library
	} else {
		result.Scope = "all"
		// mdb/list is only used to report a truthful library count. A failure
		// here must not block the scan itself; the scanall response is the
		// authoritative success signal.
		count, countErr := client.LibraryCount(ctx)
		if countErr != nil {
			if isScanAuthFailure(countErr) || errors.Is(countErr, fntv.ErrSigningConfigMissing) {
				return failScanTrigger(out, errOut, result, countErr, asJSON)
			}
			result.Warning = joinScanWarning(result.Warning,
				fmt.Sprintf("cannot list libraries. Counting the full scan as one library: %v", countErr))
		} else {
			result.Libraries = count
		}
	}

	if library != "" {
		err = client.ScanLibrary(ctx, library)
	} else {
		err = client.ScanAll(ctx)
	}
	if err != nil {
		return failScanTrigger(out, errOut, result, err, asJSON)
	}

	if asJSON {
		if err := encodeJSON(out, result); err != nil {
			return fmt.Errorf("scan trigger: encode JSON: %w", err)
		}
		return nil
	}
	if result.Warning != "" {
		fmt.Fprintf(errOut, "warn: scan trigger: %s\n", result.Warning)
	}
	if library != "" {
		fmt.Fprintf(out, "scan trigger: scan request accepted for %s (base=%s). Progress is not monitored.\n", library, base)
	} else {
		fmt.Fprintf(out, "scan trigger: full scan request accepted (libraries=%d, base=%s). Progress is not monitored.\n", result.Libraries, base)
	}
	return nil
}

// resolveScanBase picks the API base and reports whether sources.yaml carries
// a token that this command deliberately ignores (it only reads FNTV_TOKEN).
// A broken sources.yaml is a warning, not a failure: --base or FNTV_BASE may
// be enough, and the default keeps the command usable on the NAS.
func resolveScanBase(opts *scanTriggerOptions) (base, warning string) {
	base = strings.TrimSpace(opts.base)
	if base == "" && strings.TrimSpace(opts.sourcesPath) != "" {
		sources, err := config.LoadSources(opts.sourcesPath)
		if err != nil {
			if !errors.Is(err, config.ErrNotFound) {
				warning = fmt.Sprintf("sources.yaml unavailable. Using the environment or default URL: %v", err)
			}
		} else {
			base = strings.TrimSpace(sources.FNTv.Base)
		}
	}
	if base == "" {
		base = fntv.BaseFromEnv()
	}
	if base == "" {
		base = fntv.DefaultBase
	}
	return base, warning
}

// failScanTrigger turns a client error into a JSON failure document plus a
// non-nil error, with the expired-token hint when the server rejected auth.
func failScanTrigger(out, errOut io.Writer, result scanTriggerResult, err error, asJSON bool) error {
	result.Triggered = false
	result.Libraries = 0

	if isScanAuthFailure(err) {
		result.Error = "auth_failed"
		result.Hint = scanAuthExpiredHint
		writeScanFailure(out, errOut, result, asJSON)
		return fmt.Errorf("scan trigger: %w. %s", err, scanAuthExpiredHint)
	}
	result.Error = "request_failed"
	if errors.Is(err, fntv.ErrSigningConfigMissing) {
		result.Error = "missing_authx"
	}
	result.Hint = err.Error()
	writeScanFailure(out, errOut, result, asJSON)
	if errors.Is(err, fntv.ErrSigningConfigMissing) {
		err = usageError{err}
	}
	if asJSON {
		return reportedError{err}
	}
	return fmt.Errorf("scan trigger: %w", err)
}

func isScanAuthFailure(err error) bool {
	return errors.Is(err, fntv.ErrAuthFailed) || errors.Is(err, fntv.ErrTokenMissing)
}

func writeScanFailure(out, errOut io.Writer, result scanTriggerResult, asJSON bool) {
	if asJSON {
		if err := encodeJSON(out, result); err != nil {
			// Same as rules_apply: a --json failure report that cannot be encoded
			// must not end silently — stderr says so (the exit code is already non-zero).
			fmt.Fprintf(errOut, "error: scan trigger: encode JSON report: %v\n", err)
		}
		return
	}
	if result.Warning != "" {
		fmt.Fprintf(errOut, "warn: scan trigger: %s\n", result.Warning)
	}
}

func joinScanWarning(existing, next string) string {
	if existing == "" {
		return next
	}
	if next == "" {
		return existing
	}
	return existing + ". " + next
}
