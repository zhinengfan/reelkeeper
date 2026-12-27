package download

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zhinengfan/reelkeeper/internal/download/decision"
	"github.com/zhinengfan/reelkeeper/internal/registry"
)

func TestSeasonFromIndexThroughFileSelectionAndIngest(t *testing.T) {
	f, a := packFixture(t)
	hash := a.addPack(t, f, "A", 1, 14)
	c := a.candidates[0]
	e := &e2eServers{}
	e.prowlarr = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveIndexList(w, r) {
			return
		}
		switch r.URL.Path {
		case "/api/v1/search":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"title": c.Title, "indexer": "test", "protocol": "torrent", "size": c.Size, "seeders": c.Seeders,
				"guid": "magnet:?xt=urn:btih:" + hash, "downloadUrl": "http://" + r.Host + "/fixture.torrent",
				"categories": []map[string]int{{"id": 5000}},
			}})
		case "/fixture.torrent":
			_, _ = w.Write(c.Payload)
		default:
			t.Errorf("unexpected search endpoint %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer e.prowlarr.Close()
	phase := "stoppedDL"
	var changes, readbacks, starts int
	e.qb = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		switch strings.TrimPrefix(r.URL.Path, "/api/v2/") {
		case "auth/login":
			fmt.Fprint(w, "Ok.")
		case "app/webapiVersion":
			fmt.Fprint(w, "2.11.4")
		case "app/version":
			fmt.Fprint(w, "v5.1.0")
		case "torrents/add":
			e.adds++
			if r.ParseMultipartForm(1<<20) != nil || r.FormValue("stopped") != "true" || r.FormValue("paused") != "true" || len(r.MultipartForm.File["torrents"]) != 1 {
				t.Error("did not add a stopped torrent file")
			}
			e.tags = r.FormValue("tags")
			fmt.Fprint(w, "Ok.")
		case "torrents/info":
			if e.adds == 0 {
				fmt.Fprint(w, "[]")
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"hash": hash, "state": phase, "progress": 0.2, "tags": e.tags, "category": f.cfg.Category, "save_path": f.savePath, "size": c.Size}})
		case "torrents/files":
			if changes > 0 {
				readbacks++
			}
			_ = json.NewEncoder(w).Encode(a.fileMap[hash])
		case "torrents/filePrio":
			changes++
			if r.FormValue("priority") != "0" || r.FormValue("hash") != hash || phase != "stoppedDL" {
				t.Error("wrong selection request")
			}
			for _, val := range strings.Split(r.FormValue("id"), "|") {
				index, err := strconv.Atoi(val)
				if err != nil || index == 11 {
					t.Errorf("unexpected skipped index %q", val)
				}
				for i, row := range a.fileMap[hash] {
					if row.Index == index {
						a.fileMap[hash][i].Priority = 0
					}
				}
			}
		case "torrents/start":
			starts++
			if r.FormValue("hashes") != hash || readbacks == 0 || !slices.Equal(a.selected(hash), []int{12}) {
				t.Error("started without verified selection")
			}
			phase = "downloading"
			a.fileMap[hash][2].Progress = 1
			http.Error(w, "lost reply", http.StatusBadGateway)
		default:
			t.Errorf("unexpected qb endpoint %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer e.qb.Close()
	attachE2EAdapter(t, f, e, f.verifier)
	request := ManualRequest{TMDBID: 101, Season: 1, Episodes: []int{12}, DryRun: true}
	preview, err := f.runner(t).PlanEpisodes(f.ctx, f.now, request)
	if err != nil || len(preview.Candidates) != 1 || !slices.Equal(preview.Candidates[0].Selected, []int{12}) {
		t.Fatalf("preview %+v %v", preview, err)
	}
	if _, adds, _ := e.counts(); adds != 0 {
		t.Fatal("preview added a torrent")
	}
	ids := packJobs(t, f, 12)
	var job registry.DownloadJob
	for i := 0; i < 10 && job.State != registry.JobCompleted; i++ {
		job = packStep(t, f, ids, 0)
	}
	q, err := decision.Read(f.ctx, f.st, decision.Filter{TMDBID: 101, Season: 1, Episode: 12, Limit: 1})
	if err != nil || len(q.Jobs) != 1 || len(q.Jobs[0].Attempts) != 1 || job.State != registry.JobCompleted || len(q.Rounds) != 1 || q.Rounds[0].CandidateCount != 1 || q.Rounds[0].QueryCount != 4 {
		t.Fatalf("unexpected state %+v %v", q, err)
	}
	index := q.Jobs[0].Attempts[0].FileIndex
	e.mu.Lock()
	defer e.mu.Unlock()
	if index == nil || *index != 11 || e.adds != 1 || changes != 1 || starts != 1 {
		t.Fatalf("index=%v adds=%d writes=%d starts=%d", index, e.adds, changes, starts)
	}
}
