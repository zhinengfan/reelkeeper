package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/bt"
)

type v3Release struct {
	title, hash string
	torrent     []byte
	files       []bt.FileInfo
	contents    []string
	size        int64
}

func v3Torrent(quality string, episodes ...int) v3Release {
	return v3TorrentWithVideo(quality, "", episodes...)
}

func v3TorrentWithVideo(quality, video string, episodes ...int) v3Release {
	title := "Harbor Lights S02 Complete " + quality
	if len(episodes) == 1 {
		title = fmt.Sprintf("Harbor Lights S02E%02d %s", episodes[0], quality)
	}
	r := v3Release{title: title}
	var info strings.Builder
	info.WriteString("d")
	if len(episodes) > 1 {
		info.WriteString("5:filesl")
	}
	for i, ep := range episodes {
		name := fmt.Sprintf("Harbor Lights S02E%02d.%s.mp4", ep, quality)
		body := video
		if body == "" {
			body = fmt.Sprintf("S02E%02d %s %s\n", ep, quality, title)
		}
		if len(episodes) == 1 {
			fmt.Fprintf(&info, "6:lengthi%de4:name%d:%s", len(body), len(name), name)
		} else {
			fmt.Fprintf(&info, "d6:lengthi%de4:pathl%d:%see", len(body), len(name), name)
			name = title + "/" + name
		}
		r.files = append(r.files, bt.FileInfo{Index: intPtrCLI(i), Name: name, Size: int64(len(body)), Priority: 1})
		r.contents = append(r.contents, body)
		r.size += int64(len(body))
	}
	if len(episodes) > 1 {
		fmt.Fprintf(&info, "e4:name%d:%s", len(title), title)
	}
	piece := sha1.Sum([]byte(strings.Join(r.contents, "")))
	length := int64(16384)
	for length < r.size {
		length *= 2
	}
	fmt.Fprintf(&info, "12:piece lengthi%de6:pieces20:%se", length, piece[:])
	sum := sha1.Sum([]byte(info.String()))
	r.hash = fmt.Sprintf("%x", sum)
	r.torrent = []byte("d4:info" + info.String() + "e")
	return r
}

type v3Index struct {
	url, redirect string
	mu            sync.Mutex
	requests      map[string]int
}

func newV3Index(t *testing.T, releases []v3Release, slow bool) *v3Index {
	idx := &v3Index{requests: make(map[string]int)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != wiringProwlarrKey {
			t.Error("index request missing fixture key")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		path := r.URL.Path
		id := r.URL.Query().Get("indexerIds")
		idx.mu.Lock()
		key := path
		if id != "" {
			key += "/" + id
		}
		idx.requests[key]++
		redirect := idx.redirect
		idx.mu.Unlock()
		switch path {
		case "/api/v1/indexer":
			fmt.Fprintf(w, `[{"id":1,"enable":%t},{"id":2,"enable":true},{"id":3,"enable":false},{"id":4,"enable":false},{"id":5,"enable":false},{"id":6,"enable":false}]`, slow)
		case "/api/v1/indexerstatus":
			fmt.Fprint(w, "[]")
		case "/api/v1/search":
			if id == "1" && slow {
				select {
				case <-r.Context().Done():
				case <-time.After(4 * time.Second):
					t.Error("slow indexer request was not canceled")
				}
				return
			}
			if id != "2" || len(r.URL.Query()["indexerIds"]) != 1 {
				t.Error("search included a disabled or unspecified indexer")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var results []map[string]any
			for _, rel := range releases {
				results = append(results, map[string]any{
					"indexerId": 2, "indexer": "fixture", "protocol": "torrent", "guid": "private-guid-" + rel.hash,
					"title": rel.title, "downloadUrl": "http://" + r.Host + "/torrent/" + rel.hash + "?apikey=" + wiringProwlarrKey,
					"size": rel.size, "seeders": 10, "categories": []map[string]int{{"id": 5000}},
				})
			}
			_ = json.NewEncoder(w).Encode(results)
		default:
			for _, rel := range releases {
				if path == "/torrent/"+rel.hash {
					if redirect != "" {
						http.SetCookie(w, &http.Cookie{Name: "session", Value: v3Token})
						http.Redirect(w, r, redirect+"?apikey="+wiringProwlarrKey, http.StatusFound)
						return
					}
					_, _ = w.Write(rel.torrent)
					return
				}
			}
			t.Error("unexpected index endpoint")
			http.NotFound(w, r)
		}
	}))
	idx.url = srv.URL
	t.Cleanup(srv.Close)
	return idx
}

func (i *v3Index) counts() map[string]int {
	i.mu.Lock()
	defer i.mu.Unlock()
	return maps.Clone(i.requests)
}

type v3Transfer struct {
	v3Release
	state, tags string
	progress    float64
	starts      [][]int
}

func (tr *v3Transfer) selected() []int {
	var indexes []int
	for _, f := range tr.files {
		if f.Priority > 0 {
			indexes = append(indexes, *f.Index)
		}
	}
	return indexes
}

type v3QB struct {
	url, root   string
	mu          sync.Mutex
	transfers   map[string]*v3Transfer
	requests    map[string]int
	loseReceipt atomic.Bool
	oldAPI      atomic.Bool
}

func newV3QB(t *testing.T, releases []v3Release) *v3QB {
	q := &v3QB{root: t.TempDir(), transfers: map[string]*v3Transfer{}, requests: map[string]int{}}
	for _, rel := range releases {
		rel.files = slices.Clone(rel.files)
		q.transfers[rel.hash] = &v3Transfer{v3Release: rel}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q.mu.Lock()
		defer q.mu.Unlock()
		endpoint := strings.TrimPrefix(r.URL.Path, "/api/v2/")
		q.requests[endpoint]++
		if r.Header.Get("X-Api-Key") != "" || strings.Contains(r.URL.RawQuery, wiringProwlarrKey) {
			t.Error("indexer credentials reached a downloader")
		}
		switch endpoint {
		case "auth/login":
			if r.FormValue("username") != wiringQBUser || r.FormValue("password") != wiringQBPass {
				t.Error("unexpected downloader credentials")
			}
			fmt.Fprint(w, "Ok.")
		case "app/webapiVersion":
			if q.oldAPI.Load() {
				fmt.Fprint(w, "2.7.0")
				return
			}
			fmt.Fprint(w, "2.11.4")
		case "app/version":
			fmt.Fprint(w, "v5.1.0")
		case "torrents/add":
			file, _, err := r.FormFile("torrents")
			if err != nil {
				t.Error("expected torrent upload")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			hash, hashErr := bt.InfoHashV1(data)
			tr := q.transfers[hash]
			if err != nil || hashErr != nil || tr == nil || !bytes.Equal(data, tr.torrent) || tr.state != "" {
				t.Error("unexpected or duplicate torrent upload")
				w.WriteHeader(http.StatusConflict)
				return
			}
			if r.FormValue("savepath") != q.root || r.FormValue("category") != "rk-tv" || r.FormValue("tags") == "" {
				t.Error("wrong download destination or missing ownership tag")
			}
			tr.tags = r.FormValue("tags")
			tr.state = "downloading"
			if r.FormValue("stopped") == "true" {
				tr.state = "stoppedDL"
			}
			if len(tr.files) > 1 && tr.state != "stoppedDL" {
				t.Error("started a pack before selecting files")
			}
			if q.loseReceipt.Load() {
				panic(http.ErrAbortHandler)
			}
			fmt.Fprint(w, "Ok.")
		case "torrents/info":
			filter := r.FormValue("hashes")
			rows := make([]map[string]any, 0)
			for _, tr := range q.transfers {
				if tr.state == "" || q.loseReceipt.Load() || filter != "" && filter != tr.hash {
					continue
				}
				rows = append(rows, map[string]any{
					"hash": tr.hash, "tags": tr.tags, "save_path": q.root, "category": "rk-tv",
					"state": tr.state, "progress": tr.progress, "size": tr.size,
				})
			}
			_ = json.NewEncoder(w).Encode(rows)
		case "torrents/files", "torrents/filePrio", "torrents/start", "torrents/stop":
			hash := r.FormValue("hash")
			if hash == "" {
				hash = r.FormValue("hashes")
			}
			tr := q.transfers[hash]
			if tr == nil || tr.state == "" {
				t.Error("addressed an absent torrent")
				w.WriteHeader(http.StatusNotFound)
				return
			}
			switch endpoint {
			case "torrents/files":
				// The Web API returns rows in a different order from the torrent.
				rows := slices.Clone(tr.files)
				slices.Reverse(rows)
				_ = json.NewEncoder(w).Encode(rows)
			case "torrents/filePrio":
				priority, err := strconv.Atoi(r.FormValue("priority"))
				if err != nil || priority < 0 || priority > 1 || priority == 1 && tr.state != "stoppedDL" {
					t.Error("unsafe priority change")
					return
				}
				for _, id := range strings.Split(r.FormValue("id"), "|") {
					i, err := strconv.Atoi(id)
					if err != nil || i < 0 || i >= len(tr.files) {
						t.Error("unknown file index")
						return
					}
					tr.files[i].Priority = priority
				}
			case "torrents/start":
				tr.starts = append(tr.starts, tr.selected())
				tr.state = "downloading"
			case "torrents/stop":
				tr.state = "stoppedDL"
			}
		default:
			t.Errorf("unexpected downloader request %q", endpoint)
			http.NotFound(w, r)
		}
	}))
	q.url = srv.URL
	t.Cleanup(srv.Close)
	return q
}

func (q *v3QB) counts() map[string]int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return maps.Clone(q.requests)
}

func (q *v3QB) checkStart(t *testing.T, rel v3Release, selected ...int) {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	starts := q.transfers[rel.hash].starts
	if len(starts) != 1 || !slices.Equal(starts[0], selected) {
		t.Fatalf("%s started with files %v, want one start with %v", rel.title, starts, selected)
	}
}

func (q *v3QB) finish(t *testing.T, rel v3Release, selected ...int) {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	tr := q.transfers[rel.hash]
	if tr.state != "downloading" || !slices.Equal(tr.selected(), selected) {
		t.Fatalf("%s state=%s selected=%v, want %v", rel.title, tr.state, tr.selected(), selected)
	}
	for _, i := range selected {
		file := &tr.files[i]
		path := filepath.Join(q.root, file.Name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(tr.contents[i]), 0600); err != nil {
			t.Fatal(err)
		}
		file.Progress = 1
	}
	tr.state, tr.progress = "uploading", 1
	t.Logf("%s selected=%v starts=%v", rel.title, tr.selected(), tr.starts)
}
