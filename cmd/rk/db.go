package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/store"
)

func registryReadError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w. "+registryHint, err)
	}
	return err
}

func newDBCmd(opts *globalOptions) *cobra.Command {
	db := &cobra.Command{Use: "db",
		Short: "Check, snapshot or recover the local registry"}
	check := &cobra.Command{
		Use:   "check",
		Short: "Check registry.db integrity without creating or migrating it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := filepath.Join(resolveDataDir(opts), "registry.db")
			err := store.CheckRegistry(cmd.Context(), path)
			if errors.Is(err, os.ErrNotExist) {
				return dbError(cmd, opts, fmt.Errorf("registry missing at %s. "+registryHint, path))
			}
			if err != nil {
				return dbError(cmd, opts, fmt.Errorf("registry integrity check failed: %w", err))
			}
			if opts.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"registry_path": path, "ok": true})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s integrity check passed (ok)\n", path)
			return err
		},
	}
	var list bool
	snapshot := &cobra.Command{
		Use:   "snapshot [--list]",
		Short: "Create a verified snapshot (3 copies, 2-hour protection, 1 GiB total)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir := resolveDataDir(opts)
			r, err := store.RegistrySnapshots(cmd.Context(), dir, list)
			if !list && errors.Is(err, os.ErrNotExist) {
				path := filepath.Join(dir, "registry.db")
				if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
					return dbError(cmd, opts, fmt.Errorf("registry missing at %s. "+registryHint, path))
				}
			}
			if !list && cmd.Context().Err() == nil {
				if _, saveErr := recordSnapshot(dir, time.Now(), r, err); saveErr != nil {
					fmt.Fprintln(cmd.ErrOrStderr(), "warn: could not save snapshot health")
				}
			}
			if err != nil {
				return dbError(cmd, opts, fmt.Errorf("snapshot failed: %w", err))
			}
			if opts.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r)
			}
			var text bytes.Buffer
			if r.Created != nil {
				fmt.Fprintf(&text, "Created %s\n", r.Created.Path)
			}
			fmt.Fprintf(&text, "%s: %d snapshots, %d / %d bytes used, %d bytes free\n", r.Directory, len(r.Snapshots), r.UsedBytes, r.BudgetBytes, r.AvailableBytes)
			for _, s := range r.Snapshots {
				fmt.Fprintf(&text, "%s  %d bytes  %s\n", s.CreatedAt.Format(time.RFC3339Nano), s.Bytes, s.Path)
			}
			_, err = text.WriteTo(cmd.OutOrStdout())
			return err
		},
	}
	snapshot.Flags().BoolVar(&list, "list", false, "List snapshots and space without creating or removing files")
	db.AddCommand(check, snapshot, newPreflightCmd(opts), newDBMaintenanceCmd(opts))
	return db
}

func dbError(cmd *cobra.Command, opts *globalOptions, err error) error {
	if opts.json {
		if writeErr := json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"ok": false, "error": err.Error()}); writeErr != nil {
			return writeErr
		}
		return reportedError{err}
	}
	return err
}
