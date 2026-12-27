package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestV3AcceptanceInterruptedRegistration(t *testing.T) {
	for _, cause := range []string{"registration_failure", "consent_revoked"} {
		t.Run(cause, func(t *testing.T) {
			f := newV3Run(t, false)
			f.rules(t, v3Rules("pan", "1080p"))
			f.follow(t, 2)
			want := map[string]string{"Harbor Lights S02E02.1080p.mp4": f.deliver(t, "quark", 2, "1080p", "1080p")}
			f.plan(t, 2)
			i := f.untilIngest(t, 1, registry.IngestPublished)[0]
			f.library(t, want, 0)
			f.open(t, "b")
			var db *sql.DB
			var err error
			if cause == "consent_revoked" {
				f.feed()
				if result := f.sync(t).Favorites; result == nil || result.Ended != 1 {
					t.Fatalf("failed to end authorization: %+v", result)
				}
			} else {
				f.sync(t)
				db, err = sql.Open("sqlite", filepath.Join(f.dir, "registry.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if _, err = db.Exec(`CREATE TRIGGER block_registration BEFORE INSERT ON artifact BEGIN SELECT RAISE(ABORT,'registration interrupted'); END`); err != nil {
					t.Fatal(err)
				}
			}
			report, err := f.stack.downloadRunner.Recover(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			current, err := f.stack.store.GetIngest(f.ctx, i.ID)
			_, fileErr := os.Stat(i.FinalPath)
			if err != nil || current.State != registry.IngestPublished || fileErr != nil {
				t.Fatalf("ingest=%s job=%s file_exists=%t recovery_errors=%d err=%v", current.State, f.jobs(t)[2].State, fileErr == nil, len(report.Errors), err)
			}
			f.library(t, want, 0)
			if db != nil {
				if _, err = db.Exec("DROP TRIGGER block_registration"); err != nil {
					t.Fatal(err)
				}
				f.recover(t)
				f.recover(t)
				f.library(t, want, 1)
			}
		})
	}
}
