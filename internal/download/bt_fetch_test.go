package download

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

func btFirstFixture(t *testing.T) (*fixture, *testDriveClient) {
	t.Helper()
	f, drive, _ := remoteFixture(t, "quark")
	f.policy.cfg.Kinds = []string{"bt", "pan"}
	route := f.policy.decisions[101]
	route.DownloadKinds = f.policy.cfg.Kinds
	f.policy.decisions[101] = route
	return f, drive
}

func TestBTTorrentFetchControlsFallback(t *testing.T) {
	for _, tc := range []struct {
		name              string
		skip, partial     bool
		wantBT, wantDrive int
	}{
		{"unavailable", false, true, 0, 0},
		{"timeout", false, true, 0, 0},
		{"skip", true, true, 0, 1},
		{"invalid", false, false, 0, 1},
		{"alternative", false, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, drive := btFirstFixture(t)
			f.policy.cfg.SkipFailedSources = tc.skip
			var downloads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if serveIndexList(w, r) {
					return
				}
				switch r.URL.Path {
				case "/api/v1/search":
					fmt.Fprint(w, `[{"guid":"first","title":"Test Show S01E01 1080p","size":123,"seeders":10,"protocol":"torrent","downloadUrl":"/torrent","categories":[{"id":5000}]}`)
					if tc.name == "alternative" {
						fmt.Fprint(w, `,{"guid":"second","title":"Test Show S01E01 1080p WEB","size":123,"seeders":5,"protocol":"torrent","downloadUrl":"/valid","categories":[{"id":5000}]}`)
					}
					fmt.Fprint(w, "]")
				case "/valid":
					w.Write(f.payload)
				case "/torrent":
					downloads.Add(1)
					switch tc.name {
					case "timeout":
						<-r.Context().Done()
					case "invalid":
						fmt.Fprint(w, "not a torrent")
					default:
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
					}
				default:
					t.Error("unexpected index request")
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := bt.NewProwlarr(bt.ProwlarrConfig{URL: server.URL, APIKey: "fixture", Timeout: time.Second})
			if err != nil {
				t.Fatal(err)
			}
			f.cfg.Indexer = ReleaseIndex{ID: "test", Client: client}
			var partial bool
			f.cfg.ObserveIndex = func(id string, result bt.SearchResult) {
				if id == "test" && result.Status == bt.SearchPartial {
					partial = true
				}
			}
			f.plan(t)
			want := registry.JobCompleted
			if tc.wantDrive+tc.wantBT == 0 {
				want = registry.JobWaiting
			}
			job := driveRun(t, f, want)
			info, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 1, Limit: 1})
			if err != nil || info.LastSearch == nil || info.LastSearch.Partial != tc.partial || partial != tc.partial || downloads.Load() == 0 {
				t.Errorf("fetches=%d search=%+v partial receipt=%v err=%v", downloads.Load(), info.LastSearch, partial, err)
			}
			if drive.search != tc.wantDrive || drive.sent != tc.wantDrive || drive.fetches != tc.wantDrive || f.adapter.submit != tc.wantBT {
				t.Fatalf("drive search/transfer/fetch=%d/%d/%d BT adds=%d", drive.search, drive.sent, drive.fetches, f.adapter.submit)
			}
			if want == registry.JobWaiting && (job.NextAttemptAt == nil || *job.NextAttemptAt <= f.now.Unix() || strValue(job.ResumeState) != "searching") {
				t.Fatal("incomplete search did not schedule a later search")
			}
		})
	}
}
