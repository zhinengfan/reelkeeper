package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"modernc.org/sqlite"

	"github.com/zhinengfan/reelkeeper/internal/rules"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func newDBMaintenanceCmd(global *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "maintenance",
		Short: "Back up, upgrade or restore a stopped registry in a new private directory",
		Long: `Stop all services, timers and writers first. Each operation is offline.
Use --config with the original directory for backup, the backup directory for
restore or upgrade, and the isolated copy for reconciliation. Keep the original
program and the matching credentials volume separately. Never start an older
program on the copy before reconciliation. It cannot enforce this barrier.
If interrupted, keep the unfinished copy and retry into a new directory.`,
		Example: `  rk db maintenance backup --config ./data --to ./backup --media-root /srv/media --program-version v1.2.3
  rk db maintenance verify --config ./backup --migration "$id"
  rk db maintenance restore --config ./backup --migration "$id" --to ./isolated --media-root /srv/media --program-version v1.2.3 --keys-from ./vault`,
	}
	for _, spec := range []struct{ name, short string }{
		{"backup", "Save the stopped database, configuration and downloads. Record private references only"},
		{"verify", "Check a sealed backup or isolated copy without changing it"},
		{"upgrade", "Upgrade a verified backup to schema v4 in a new directory with dispatch paused"},
		{"restore", "Restore the original schema and configuration to a new directory with dispatch paused"},
		{"reconcile", "Allow dispatch only after comparing all external work and files with this copy"},
	} {
		var m store.Maintenance
		var review store.MaintenanceReview
		sub := &cobra.Command{Use: spec.name, Short: spec.short, Args: cobra.NoArgs}
		flags := sub.Flags()
		if spec.name != "backup" {
			flags.StringVar(&m.MigrationID, "migration", "", "Migration ID printed by backup")
		}
		if spec.name != "verify" {
			flags.StringVar(&m.ProgramVersion, "program-version", "", "Exact version or commit of the original program")
			flags.StringVar(&m.MediaRoot, "media-root", "", "Existing absolute media directory for this registry")
		}
		if spec.name == "restore" || spec.name == "upgrade" {
			flags.StringVar(&m.KeysFrom, "keys-from", "", "Separate directory containing the matching credentials/ vault, if referenced")
		}
		if spec.name == "backup" || spec.name == "restore" || spec.name == "upgrade" {
			flags.StringVar(&m.Target, "to", "", "New directory outside the source and media directories")
		}
		if spec.name == "reconcile" {
			sub.Long = `Keep writers stopped. Check the original instances, accounts and files,
including work accepted after the backup. Use clear only if no action could
be repeated. An accepted, unknown or unsupported result keeps dispatch paused.
For restored absolute payload references, mount the restored private downloads
at the original path first. Unbound v3 jobs require one verified legacy bt[]
entry, its original environment and evidence that no request was sent.
This command never requests, retries, changes or cancels external work.`
			flags.StringVar(&review.Downloaders, "downloaders", "", "Original downloader tasks (clear, accepted or unknown)")
			flags.StringVar(&review.Drives, "drives", "", "Cloud transfers and downloads (clear, accepted or unknown)")
			flags.StringVar(&review.Selections, "selections", "", "Pending file selections (clear or unknown)")
			flags.StringVar(&review.Files, "files", "", "Staged, published and registered files (clear or unknown)")
		}
		sub.RunE = func(cmd *cobra.Command, _ []string) error {
			m.Dir = strings.TrimSpace(global.config)
			ctx := cmd.Context()
			var r store.MaintenanceReport
			var err error
			switch cmd.Name() {
			case "backup":
				r, err = m.Backup(ctx)
			case "verify":
				r, err = m.Verify(ctx)
			case "upgrade":
				m.Migrate = migrateLegacyBindings(m)
				r, err = m.Upgrade(ctx)
			case "restore":
				r, err = m.Restore(ctx)
			case "reconcile":
				m.ResolveLegacyBT = resolveRestoredBT
				r, err = m.Reconcile(ctx, review)
			}
			if err != nil {
				return dbError(cmd, global, maintenanceError(err))
			}
			if global.json {
				return encodeJSON(cmd.OutOrStdout(), r)
			}
			status := "paused"
			if r.Review.Downloaders == "clear" {
				status = "allowed"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s verified. Migration %s\nOriginal program %s. Schema %d. %d titles, %d jobs, %d attempts, %d private keys.\nDispatch %s. Check downloaders, drives, file selections and published files.\n", r.Operation, r.MigrationID, r.ProgramVersion, r.Registry.Version, r.Registry.Titles, r.Registry.Jobs, r.Registry.Attempts, r.CredentialCount, status)
			return err
		}
		cmd.AddCommand(sub)
	}
	return cmd
}

func maintenanceError(err error) error {
	switch {
	case errors.Is(err, os.ErrExist):
		return errors.New("target already exists. Choose a new directory")
	case errors.Is(err, os.ErrNotExist):
		return errors.New("missing registry, directory or backup file. Check --config and the target parent")
	case errors.Is(err, os.ErrPermission):
		return errors.New("permission denied. Check private directory and file permissions")
	case errors.Is(err, rules.ErrLocked), errors.Is(err, rules.ErrLockUnsupported):
		return errors.New("cannot lock configuration. Stop all writers and check lock support")
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return errors.New("registry verification or migration failed. Keep this copy offline")
	}
	var pathErr *os.PathError
	var linkErr *os.LinkError
	if errors.As(err, &pathErr) || errors.As(err, &linkErr) {
		return errors.New("cannot verify or persist a private file. Leave this copy offline")
	}
	return err
}
