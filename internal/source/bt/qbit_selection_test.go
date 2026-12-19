package bt

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func newSelectionQB(t *testing.T, handle http.HandlerFunc) *QBClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			if r.Method != http.MethodPost || r.FormValue("username") != "tester" || r.FormValue("password") != "secret" {
				t.Error("invalid login request")
			}
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-ok", Path: "/"})
			_, _ = io.WriteString(w, "Ok.")
			return
		}
		if !hasSID(r) {
			t.Error("request missing the login cookie")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	return newTestQB(t, &qbServer{srv: srv})
}

func TestQBSelectionSupported(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
		wantErr bool
	}{
		{"2.8.1", false, false},
		{"2.8.2", true, false},
		{"2.9.3", true, false},
		{"2.11.2\n", true, false},
		{"2.17.0", true, false},
		{"2.18.0", false, false},
		{"3.0.0", false, false},
		{"", false, true},
		{"v5.0.3", false, true},
		{"2.8.2-beta", false, true},
		{"2.11.-1", false, true},
		{"2.11.2.0", false, true},
		{"2.11.2" + strings.Repeat(" ", 256) + "junk", false, true},
	} {
		t.Run(tc.version, func(t *testing.T) {
			client := newSelectionQB(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.RequestURI() != "/api/v2/app/webapiVersion" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				_, _ = io.WriteString(w, tc.version)
			})
			got, err := client.SelectionSupported(context.Background())
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("SelectionSupported = %v, %v", got, err)
			}
			if !got {
				err := client.AddFileWithOptions(context.Background(), "test", []byte("torrent"), AddOptions{Stopped: true})
				if err == nil {
					t.Fatal("stopped add succeeded without confirmed file selection support")
				}
			}
		})
	}
}

func TestQBStoppedAdd(t *testing.T) {
	const magnet = "magnet:?xt=urn:btih:" + testHash
	for _, file := range []bool{false, true} {
		var adds atomic.Int32
		client := newSelectionQB(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v2/app/webapiVersion" {
				_, _ = io.WriteString(w, "2.8.2")
				return
			}
			if r.Method != http.MethodPost || r.URL.RequestURI() != "/api/v2/torrents/add" {
				t.Errorf("unexpected request %s %s", r.Method, r.URL)
				return
			}
			adds.Add(1)
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			want := url.Values{
				"paused": {"true"}, "stopped": {"true"}, "contentLayout": {"Original"},
				"autoTMM": {"false"}, "savepath": {"/downloads"}, "category": {"rk"}, "tags": {"managed,job-1"},
			}
			if file {
				part, header, err := r.FormFile("torrents")
				if err != nil {
					t.Error(err)
					return
				}
				defer part.Close()
				data, err := io.ReadAll(part)
				if err != nil || string(data) != "torrent" || header.Filename != "show.torrent" {
					t.Errorf("wrong torrent part: %s %q %v", header.Filename, data, err)
				}
			} else {
				want.Set("urls", magnet)
			}
			if !reflect.DeepEqual(r.PostForm, want) {
				t.Errorf("add form = %v, want %v", r.PostForm, want)
			}
			_, _ = io.WriteString(w, "Ok.")
		})
		opts := AddOptions{Stopped: true, SavePath: "/downloads", Category: "rk", Tags: []string{"managed", "job-1"}}
		var err error
		if file {
			err = client.AddFileWithOptions(context.Background(), "show", []byte("torrent"), opts)
		} else {
			err = client.AddWithOptions(context.Background(), magnet, "", opts)
		}
		if err != nil || adds.Load() != 1 {
			t.Fatalf("file=%t, adds=%d, err=%v", file, adds.Load(), err)
		}
	}
}

func TestQBStoppedAddNoFallback(t *testing.T) {
	for _, tc := range []struct {
		probeStatus int
		addStatus   int
		wantAdds    int32
	}{
		{404, 200, 0},
		{500, 200, 0},
		{200, 409, 1},
		{200, 500, 1},
	} {
		var adds atomic.Int32
		client := newSelectionQB(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v2/app/webapiVersion" {
				w.WriteHeader(tc.probeStatus)
				_, _ = io.WriteString(w, "2.11.2")
				return
			}
			adds.Add(1)
			if r.Method != http.MethodPost || r.URL.Path != "/api/v2/torrents/add" ||
				r.FormValue("paused") != "true" || r.FormValue("stopped") != "true" {
				t.Errorf("unexpected command %s %s", r.Method, r.URL)
			}
			w.WriteHeader(tc.addStatus)
		})
		err := client.AddFileWithOptions(context.Background(), "show", []byte("torrent"), AddOptions{Stopped: true})
		if err == nil || adds.Load() != tc.wantAdds || errors.Is(err, ErrCommandNotSent) != (tc.wantAdds == 0) {
			t.Errorf("probe %d add %d: adds=%d err=%v", tc.probeStatus, tc.addStatus, adds.Load(), err)
		}
	}
}

func TestQBFilesKeepExplicitIndexes(t *testing.T) {
	server := newQBServer(t)
	server.onFiles = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RawQuery != "hash="+testHash {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		_, _ = io.WriteString(w, `[{"index":13,"priority":0},{"index":0,"priority":1},{},{"index":null}]`)
	}
	files, err := newTestQB(t, server).Files(context.Background(), strings.ToUpper(testHash))
	if err != nil || len(files) != 4 || files[0].Index == nil || *files[0].Index != 13 ||
		files[1].Index == nil || *files[1].Index != 0 || files[2].Index != nil || files[3].Index != nil || files[2].Priority != -1 || files[0].Priority != 0 || files[1].Priority != 1 {
		t.Fatalf("Files = %+v, %v", files, err)
	}
}

func TestQBInfoRejectsAmbiguousIdentity(t *testing.T) {
	for _, body := range []string{
		`null`, `[{}]`, `[{"hash":"` + strings.Repeat("a", 40) + `"}]`,
		`[{"hash":"` + testHash + `"},{"hash":"` + testHash + `"}]`,
	} {
		server := newQBServer(t)
		server.onInfo = func(_ int32, w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery != "hashes="+testHash {
				t.Errorf("wrong torrent query %v", r.URL)
			}
			_, _ = io.WriteString(w, body)
		}
		info, err := newTestQB(t, server).Info(context.Background(), testHash)
		if info != nil || err == nil || errors.Is(err, ErrTorrentNotFound) {
			t.Fatalf("Info for %s = %+v, %v", body, info, err)
		}
	}
}

func TestQBSelectionRejectsInvalidTargetsBeforeLogin(t *testing.T) {
	server := newQBServer(t)
	client := newTestQB(t, server)
	ctx := context.Background()
	if err := client.AddWithOptions(ctx, "magnet:?xt=urn:btih:"+testHash+"\nhttps://example.invalid/extra", "", AddOptions{Stopped: true}); err == nil {
		t.Error("accepted more than one URL")
	}
	if err := client.AddFileWithOptions(ctx, "test\r\nextra", []byte("torrent"), AddOptions{Stopped: true}); err == nil {
		t.Error("accepted a multiline multipart filename")
	}
	for _, hash := range []string{"", "all", "ALL", testHash + "|" + testHash, strings.Repeat("g", 40), testHash + "&hashes=all"} {
		if client.Start(ctx, hash) == nil || client.Stop(ctx, hash) == nil || client.SetFilePriority(ctx, hash, []int{0}, 0) == nil {
			t.Errorf("accepted invalid target %q", hash)
		}
	}
	badIndexes := [][]int{nil, {}, {-1}, {0, -1}, {5, 5}}
	if math.MaxInt > math.MaxInt32 {
		badIndexes = append(badIndexes, []int{math.MaxInt})
	}
	for _, indexes := range badIndexes {
		if err := client.SetFilePriority(ctx, testHash, indexes, 0); err == nil {
			t.Errorf("accepted invalid indexes %v", indexes)
		}
	}
	for _, priority := range []int{-1, 2, 6, 7} {
		if err := client.SetFilePriority(ctx, testHash, []int{0}, priority); err == nil {
			t.Errorf("accepted priority %d", priority)
		}
	}
	if server.loginHits.Load() != 0 {
		t.Fatal("invalid input reached qBittorrent")
	}
}

func checkQBCommand(t *testing.T, r *http.Request, command string, want url.Values) {
	t.Helper()
	if r.Method != http.MethodPost || r.URL.RequestURI() != "/api/v2/torrents/"+command ||
		r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		t.Errorf("unexpected request %s %s %s", r.Method, r.URL, r.Header.Get("Content-Type"))
	}
	if err := r.ParseForm(); err != nil || !reflect.DeepEqual(r.PostForm, want) {
		t.Errorf("%s form = %v, want %v, err=%v", command, r.PostForm, want, err)
	}
}

func TestQBSetFilePriorityReplaysOnlyOnExpiredLogin(t *testing.T) {
	for priority, value := range []string{"0", "1"} {
		var attempts atomic.Int32
		client := newSelectionQB(t, func(w http.ResponseWriter, r *http.Request) {
			checkQBCommand(t, r, "filePrio", url.Values{
				"hash": {testHash}, "id": {"13|0|7"}, "priority": {value},
			})
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusForbidden)
			}
		})
		err := client.SetFilePriority(context.Background(), strings.ToUpper(testHash), []int{13, 0, 7}, priority)
		if err != nil || attempts.Load() != 2 || client.LoginCount() != 2 {
			t.Fatalf("attempts=%d logins=%d err=%v", attempts.Load(), client.LoginCount(), err)
		}
	}
}

func TestQBStartStopOneTorrent(t *testing.T) {
	for _, tc := range []struct{ version, start, stop string }{
		{"v4.6.7", "resume", "pause"},
		{"v5.0.3.10", "start", "stop"},
	} {
		var posts atomic.Int32
		hash := strings.Repeat("a", 64)
		client := newSelectionQB(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.RequestURI() == "/api/v2/app/version" {
				_, _ = io.WriteString(w, tc.version)
				return
			}
			method := tc.start
			if posts.Add(1) > 1 {
				method = tc.stop
			}
			checkQBCommand(t, r, method, url.Values{"hashes": {hash}})
			_, _ = io.WriteString(w, "Ok.")
		})
		if err := client.Start(context.Background(), strings.ToUpper(hash)); err != nil {
			t.Fatal(err)
		}
		if err := client.Stop(context.Background(), hash); err != nil {
			t.Fatal(err)
		}
		if posts.Load() != 2 || client.LoginCount() != 1 {
			t.Fatalf("%s: posts=%d logins=%d", tc.version, posts.Load(), client.LoginCount())
		}
	}
}

func TestQBSelectionUnknownVersionNeverWrites(t *testing.T) {
	for _, version := range []string{"v6.0.0", "v4.bad", "5.0.0-beta", "5.0", ""} {
		client := newSelectionQB(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v2/app/version" {
				t.Errorf("unexpected request %s %v", r.Method, r.URL)
			}
			_, _ = io.WriteString(w, version)
		})
		if !errors.Is(client.Start(context.Background(), testHash), ErrCommandNotSent) || !errors.Is(client.Stop(context.Background(), testHash), ErrCommandNotSent) {
			t.Errorf("accepted unknown version %q", version)
		}
	}
}

func TestQBSelectionFailuresDoNotBroadenCommand(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{401, ""}, {403, ""}, {404, ""}, {405, ""}, {409, ""}, {500, "internal detail"},
		{307, ""}, {200, "Fails."}, {200, "<html>login</html>"},
	} {
		var posts atomic.Int32
		client := newSelectionQB(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/api/v2/app/version" {
				_, _ = io.WriteString(w, "v5.0.0")
				return
			}
			posts.Add(1)
			checkQBCommand(t, r, "start", url.Values{"hashes": {testHash}})
			if tc.status == http.StatusTemporaryRedirect {
				w.Header().Set("Location", "/api/v2/torrents/delete?hashes=all")
			}
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		})
		err := client.Start(context.Background(), testHash)
		if err == nil || strings.Contains(err.Error(), "internal detail") {
			t.Fatalf("unexpected result for HTTP %d %q: %v", tc.status, tc.body, err)
		}
		want := int32(1)
		if tc.status == 401 || tc.status == 403 {
			want = 2
			if !errors.Is(err, ErrUnauthorized) {
				t.Errorf("expected ErrUnauthorized, got %v", err)
			}
		}
		if posts.Load() != want {
			t.Errorf("HTTP %d: got %d commands, want %d", tc.status, posts.Load(), want)
		}
	}
}
