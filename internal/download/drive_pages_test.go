package download

import (
	"context"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/pan"
)

func TestDriveSearchPagesAfterRestart(t *testing.T) {
	for _, tc := range []struct {
		name        string
		skip        bool
		badManifest bool
		wantBT      int
	}{
		{"complete_miss", false, false, 1},
		{"all_pages_before_fallback", true, false, 1},
		{"first_page_manifest_unavailable", false, true, 0},
		{"skip_failure_after_searching_all_sources", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, client, share := remoteFixture(t, "quark")
			f.policy.cfg.SkipFailedSources = tc.skip
			next := pan.SearchCursor{Scope: "reviewed", Offset: 4}
			calls := 0
			f.cfg.SearchShares = func(_ context.Context, title, cursor string) (SharePage, error) {
				calls++
				if calls == 1 {
					if cursor != "" {
						t.Fatal("new job started part way through the search")
					}
					page := SharePage{Partial: true, Next: next}
					if tc.badManifest {
						share.Password = ""
						page.Shares = []Share{share}
					}
					return page, nil
				}
				next.Failed = tc.badManifest
				if cursor != next.Token() || calls != 2 {
					t.Fatal("lost or repeated a source page", calls)
				}
				return SharePage{Partial: next.Failed}, nil
			}
			f.plan(t)
			job := driveRun(t, f, registry.JobWaiting)
			if job.PanCursor == "" || calls != 1 || f.adapter.search != 0 || client.sent > 0 {
				t.Fatal("did not preserve the remaining sources")
			}
			f.reopen(t)
			resumeDrive(t, f, job)
			target := registry.JobCompleted
			if tc.wantBT == 0 {
				target = registry.JobWaiting
			}
			out := driveRun(t, f, target)
			if out.ID != job.ID || out.PanCursor != "" || calls != 2 || f.adapter.search != tc.wantBT || f.adapter.submit != tc.wantBT || client.sent != 0 {
				t.Fatal("unexpected fallback", out.ID, out.State, calls, f.adapter.search, f.adapter.submit, client.sent)
			}
		})
	}
}
