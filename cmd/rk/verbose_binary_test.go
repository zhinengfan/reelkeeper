package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func (bin cliBinary) checkVerbose(t *testing.T) {
	t.Setenv("RK_SERVE_URL", "http://rk.test:7570")
	f := newArtifactVerifyFixture(t)
	f.writeArtifact(t, 901, "回环", "strm", "http://127.0.0.1:7570/hls?tmdb=901&type=tv&season=1&ep=1&probe=2", nil)
	env := newFullSeasonEnv(t, episodeNames(3)...)
	env.addSite(t, fakeCMSSite{key: "siteA", title: "古乐", vodID: 7788, remarks: "更新至3集", episodes: 3})
	seedLandedTitle(t, env, 20, "古乐", 2022, registry.StateAvailable)
	for _, tc := range []struct {
		dir, detail, field string
		args               []string
	}{
		{f.dir, "Recent events", "recent_events", []string{"status"}},
		{f.dir, "artifact verify: mode=", "items", []string{"artifact", "verify"}},
		{env.dir, "S01E01 skipped", "titles", []string{"episode", "backfill", "--sources", env.writeSources(t), "--media-root", env.mediaRoot, "--serve-url", "http://rk.test:7570", "--tmdb-base", env.tmdb.server.URL}},
	} {
		wantDiag := ""
		if tc.field == "titles" {
			wantDiag = "hint: use --apply to publish\n"
		}
		for _, flag := range []string{"", "-v", "--verbose", "--verbose=false"} {
			args := tc.args
			if flag != "" {
				args = append(args, flag)
			}
			out, diag := bin.run(t, tc.dir, 0, args...)
			t.Logf("%v\nstdout=%s\nstderr=%s", args, out, diag)
			if strings.Contains(out, tc.detail) != (flag == "-v" || flag == "--verbose") || diag != wantDiag {
				t.Fatalf("%v: unexpected detail or diagnostics", args)
			}
			out, diag = bin.run(t, tc.dir, 0, append(args, "--json")...)
			var report map[string]json.RawMessage
			if json.Unmarshal([]byte(out), &report) != nil || report[tc.field] == nil || diag != "" {
				t.Fatalf("%v --json: %q %q", args, out, diag)
			}
		}
	}
}
