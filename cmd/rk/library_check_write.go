package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/download"
	"github.com/zhinengfan/reelkeeper/internal/libraryfile"
)

type checkWriteReport struct {
	libraryfile.WriteCheck
	Root   string `json:"media_root"`
	Reader string `json:"reader_limit"`
	Error  string `json:"error,omitempty"`
}

func newCheckWriteCmd() *cobra.Command {
	var root, sources, subdir string
	var publish bool
	cmd := &cobra.Command{
		Use:   "check-write",
		Short: "Test and remove a temporary file and hard link without changing the registry",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			global := globalFlags(cmd)
			r := checkWriteReport{
				Root:       strings.TrimSpace(root),
				Reader:     "Only tests the current process in this directory. Media server access remains unverified.",
				WriteCheck: libraryfile.WriteCheck{Stage: "load configuration", Cleanup: "not needed"},
			}
			cfg, err := config.LoadSources(resolveSourcesPath(global, sources))
			if errors.Is(err, config.ErrNotFound) && sources == "" && r.Root != "" {
				cfg, err = &config.Sources{}, nil
			}
			if err != nil {
				err = usageError{err}
			}
			if err == nil && cmd.Flags().Changed("subdir") && subdir == "" {
				err = invalidArgument("--subdir cannot be empty")
			}
			if err == nil {
				if r.Root == "" {
					r.Root = strings.TrimSpace(cfg.FNTv.MediaRoot)
				}
				policy := libraryfile.StrmPolicy{ZeroModeRoot: cfg.FNTv.StrmZeroModeRoot}
				r.WriteCheck, err = policy.CheckWrite(r.Root, subdir)
				if err == nil && publish {
					if err = download.ProbePublication(r.Root, r.Path); err != nil {
						r.Stage = "link from download staging"
					}
				}
			}
			if err != nil {
				r.Error = err.Error()
			}
			if global.json {
				if writeErr := encodeJSON(cmd.OutOrStdout(), r); writeErr != nil {
					return errors.Join(err, writeErr)
				}
				if err != nil {
					return reportedError{err}
				}
				return nil
			}
			if r.RootFallback {
				fmt.Fprintln(cmd.ErrOrStderr(), "hint: tv is absent, checking the media root only")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s  directory=%s  file=%s -> %s  %s  %s\n%s\n", firstNonEmptyString(r.Path, r.Root), firstNonEmptyString(r.DirectoryMode, "unknown"), firstNonEmptyString(r.Initial, "unknown"), firstNonEmptyString(r.Final, "unknown"), r.Stage, r.Cleanup, r.Reader)
			return err
		},
	}
	cmd.Flags().StringVar(&subdir, "subdir", "", "Existing relative directory under the media root (default tv, or root if tv is absent)")
	cmd.Flags().StringVar(&root, "media-root", "", "Existing absolute media root (default fntv.media_root)")
	cmd.Flags().StringVar(&sources, "sources", "", "Path to sources.yaml")
	cmd.Flags().BoolVar(&publish, "publish", false, "Also test a hard link from the download staging directory into the library")
	return cmd
}
