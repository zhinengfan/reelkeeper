package download

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/config"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/store"
)

func TestLegacyBindingAfterSwitch(t *testing.T) {
	for _, change := range []string{"default", "submitted", "device", "path", "category"} {
		t.Run(change, func(t *testing.T) {
			f := newFixture(t)
			job, err := f.st.CreateJob(f.ctx, registry.DownloadJob{MediaType: "tv", TMDBID: 101, Season: intPtr(1),
				Episode: intPtr(1), TargetQuality: "1080p", Authorization: registry.JobAuthorizationManual})
			if err != nil {
				t.Fatal(err)
			}
			d := config.Downloader{ID: f.adapter.InstanceID(), Driver: "qbittorrent", URL: "https://original.example",
				SavePath: f.savePath, Category: f.cfg.Category}
			if change == "submitted" {
				f.cfg.PrivateDir = filepath.Join(f.root, "downloads", "private")
				job = f.runUntil(t, f.runner(t), registry.JobDownloading, 6)
			}
			inspections := f.adapter.inspect
			if err := f.st.Close(); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			m := store.Maintenance{Dir: f.root, MediaRoot: f.mediaRoot, Target: filepath.Join(root, "backup"), ProgramVersion: "v2.0"}
			backup, err := m.Backup(f.ctx)
			if err != nil {
				t.Fatal(err)
			}
			m.MigrationID, m.Dir, m.Target = backup.MigrationID, m.Target, filepath.Join(root, "upgraded")
			m.Migrate = func(ctx context.Context, dir, id string) error {
				return m.FillLegacyBTRoutes(ctx, dir, id, func(*registry.DownloadAttempt) (string, error) {
					return LegacyBTRoute(d), nil
				})
			}
			if _, err := m.Upgrade(f.ctx); err != nil {
				t.Fatal(err)
			}
			m.Dir = m.Target
			if _, err := m.Reconcile(f.ctx, store.MaintenanceReview{Downloaders: "clear", Drives: "clear", Selections: "clear", Files: "clear"}); err != nil {
				t.Fatal(err)
			}
			staged, err := store.OpenExisting(f.ctx, filepath.Join(m.Dir, "registry.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer staged.Close()
			f.cfg.Store = staged
			f.cfg.PrivateDir = filepath.Join(m.Dir, "downloads", "private")
			other := otherDevice{newFakeAdapter()}
			f.cfg.Adapter, f.cfg.Indexer = other, f.adapter
			switch change {
			case "device":
				d.URL = "https://different.example"
			case "path":
				d.SavePath = t.TempDir()
			case "category":
				d.Category = "other"
			}
			f.cfg.Instances = map[string]Instance{
				d.ID:               {Driver: f.adapter, SavePath: d.SavePath, Category: d.Category, Identity: d.Identity()},
				other.InstanceID(): {Driver: other, SavePath: f.cfg.SavePath, Category: f.cfg.Category, Identity: "new"},
			}
			r := f.runner(t)
			for range 3 {
				job, _, err = r.AdvanceJob(f.ctx, job.ID)
				if err != nil {
					t.Fatal(err)
				}
				if change == "submitted" {
					break
				}
			}
			if other.submit != 0 || other.inspect != 0 {
				t.Fatal("the new default handled an old job")
			}
			if change == "default" || change == "submitted" {
				if f.adapter.submit != 1 || f.adapter.inspect <= inspections {
					t.Fatal("the original instance did not receive the old job")
				}
			} else if f.adapter.submit != 0 || f.adapter.inspect != 0 || job.WaitReason == nil || *job.WaitReason != "external_conflict" {
				t.Fatal("a changed target was not held for review")
			}
		})
	}
}
