package bt

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testHash = "0123456789abcdef0123456789abcdef01234567"

// qbServer is a minimal qBittorrent WebUI stub. It enforces the SID cookie so
// the client's cookie reuse is actually exercised, not just counted.
type qbServer struct {
	srv       *httptest.Server
	loginHits atomic.Int32

	onInfo  func(call int32, w http.ResponseWriter, r *http.Request)
	onFiles func(w http.ResponseWriter, r *http.Request)
	onAdd   func(w http.ResponseWriter, r *http.Request)
}

func newQBServer(t *testing.T) *qbServer {
	t.Helper()
	server := &qbServer{}
	server.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			server.loginHits.Add(1)
			if err := r.ParseForm(); err != nil {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if r.FormValue("username") != "tester" || r.FormValue("password") != "secret" {
				_, _ = io.WriteString(w, "Fails.")
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-ok", Path: "/"})
			_, _ = io.WriteString(w, "Ok.")
		case "/api/v2/app/version":
			if !hasSID(r) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = io.WriteString(w, "v5.0.3.10")
		case "/api/v2/torrents/info":
			if !hasSID(r) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if server.onInfo != nil {
				server.onInfo(server.loginHits.Load(), w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"hash":"`+testHash+`","name":"Show.S01E01.1080p","size":100,"progress":1,"state":"uploading","save_path":"/data/download"}]`)
		case "/api/v2/torrents/files":
			if !hasSID(r) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if server.onFiles != nil {
				server.onFiles(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"name":"Show.S01E01.1080p/Show.S01E01.1080p.mp4","size":100,"progress":1,"priority":1,"is_seed":true}]`)
		case "/api/v2/torrents/add":
			if !hasSID(r) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if server.onAdd != nil {
				server.onAdd(w, r)
				return
			}
			_, _ = io.WriteString(w, "Ok.")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.srv.Close)
	return server
}

func hasSID(r *http.Request) bool {
	cookie, err := r.Cookie("SID")
	return err == nil && cookie.Value == "sid-ok"
}

func newTestQB(t *testing.T, server *qbServer) *QBClient {
	t.Helper()
	client, err := NewQB(QBConfig{
		URL:      server.srv.URL,
		Username: "tester",
		Password: "secret",
		Timeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewQB: %v", err)
	}
	return client
}

func TestQBLoginCookieReused(t *testing.T) {
	server := newQBServer(t)
	client := newTestQB(t, server)

	ctx := context.Background()
	for i := 0; i < 2; i++ {
		version, err := client.Version(ctx)
		if err != nil {
			t.Fatalf("Version #%d: %v", i, err)
		}
		if version != "v5.0.3.10" {
			t.Fatalf("version = %q", version)
		}
	}
	if _, err := client.Info(ctx, testHash); err != nil {
		t.Fatalf("Info: %v", err)
	}

	if got := server.loginHits.Load(); got != 1 {
		t.Fatalf("server login hits = %d, want 1 (cookie must be reused)", got)
	}
	if got := client.LoginCount(); got != 1 {
		t.Fatalf("client LoginCount = %d, want 1", got)
	}
}

func TestQBLoginRejected(t *testing.T) {
	server := newQBServer(t)
	client, err := NewQB(QBConfig{URL: server.srv.URL, Username: "tester", Password: "wrong"})
	if err != nil {
		t.Fatalf("NewQB: %v", err)
	}
	_, err = client.Version(context.Background())
	if err == nil {
		t.Fatal("Version succeeded with wrong credentials")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("error = %v, want ErrUnauthorized", err)
	}
	if !strings.Contains(err.Error(), "QB_USERNAME") || !strings.Contains(err.Error(), "QB_PASSWORD") {
		t.Errorf("error %q should name the env vars to check", err)
	}
	if strings.Contains(err.Error(), "wrong") {
		t.Fatalf("error leaks the password: %q", err)
	}
}

func TestQBReLoginAfterForbidden(t *testing.T) {
	server := newQBServer(t)
	var infoCalls atomic.Int32
	server.onInfo = func(_ int32, w http.ResponseWriter, r *http.Request) {
		if infoCalls.Add(1) == 1 {
			// Simulate a WebUI restart: the SID is no longer valid.
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"hash":"`+testHash+`","name":"after-relogin","progress":1}]`)
	}
	client := newTestQB(t, server)

	info, err := client.Info(context.Background(), testHash)
	if err != nil {
		t.Fatalf("Info after 403: %v", err)
	}
	if info.Name != "after-relogin" {
		t.Fatalf("info = %+v", info)
	}
	if got := server.loginHits.Load(); got != 2 {
		t.Fatalf("login hits = %d, want 2 (one initial + one after 403)", got)
	}
}

func TestQBAddMagnet(t *testing.T) {
	server := newQBServer(t)
	var gotURLs, gotSavePath, gotAutoTMM, gotPaused, gotStopped string
	server.onAdd = func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, "bad multipart", http.StatusBadRequest)
			return
		}
		gotURLs = r.FormValue("urls")
		gotSavePath = r.FormValue("savepath")
		gotAutoTMM = r.FormValue("autoTMM")
		gotPaused = r.FormValue("paused")
		gotStopped = r.FormValue("stopped")
		_, _ = io.WriteString(w, "Ok.")
	}

	client := newTestQB(t, server)
	magnet := "magnet:?xt=urn:btih:" + testHash
	if err := client.Add(context.Background(), magnet, "/data/download"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if gotURLs != magnet {
		t.Errorf("urls = %q, want %q", gotURLs, magnet)
	}
	if gotSavePath != "/data/download" {
		t.Errorf("savepath = %q", gotSavePath)
	}
	if gotAutoTMM != "false" {
		t.Errorf("autoTMM = %q, want false so the savepath sticks", gotAutoTMM)
	}
	if gotPaused != "false" || gotStopped != "false" {
		t.Errorf("paused=%q stopped=%q, want both false so --wait does not hang", gotPaused, gotStopped)
	}
}

func TestQBAddRejected(t *testing.T) {
	server := newQBServer(t)
	server.onAdd = func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "Fails.")
	}
	client := newTestQB(t, server)
	err := client.Add(context.Background(), "magnet:?xt=urn:btih:"+testHash, "")
	if err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("error = %v, want a rejection error", err)
	}
}

func TestQBAddFile(t *testing.T) {
	server := newQBServer(t)
	var gotName string
	var gotData []byte
	server.onAdd = func(w http.ResponseWriter, r *http.Request) {
		file, header, err := r.FormFile("torrents")
		if err != nil {
			http.Error(w, "missing torrents field", http.StatusBadRequest)
			return
		}
		defer file.Close()
		gotName = header.Filename
		gotData, _ = io.ReadAll(file)
		_, _ = io.WriteString(w, "Ok.")
	}

	client := newTestQB(t, server)
	if err := client.AddFile(context.Background(), "release", []byte("d4:infod4:name1:xee"), "/tmp"); err != nil {
		t.Fatalf("AddFile: %v", err)
	}
	if gotName != "release.torrent" {
		t.Errorf("filename = %q, want release.torrent", gotName)
	}
	if string(gotData) != "d4:infod4:name1:xee" {
		t.Errorf("torrent data = %q", gotData)
	}
}

func TestQBInfoAndFiles(t *testing.T) {
	server := newQBServer(t)
	client := newTestQB(t, server)
	ctx := context.Background()

	info, err := client.Info(ctx, strings.ToUpper(testHash))
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if info.Hash != testHash || info.Name != "Show.S01E01.1080p" || info.Progress != 1 {
		t.Fatalf("info = %+v", info)
	}

	files, err := client.Files(ctx, testHash)
	if err != nil {
		t.Fatalf("Files: %v", err)
	}
	if len(files) != 1 || files[0].Name != "Show.S01E01.1080p/Show.S01E01.1080p.mp4" || !files[0].IsSeed {
		t.Fatalf("files = %+v", files)
	}
}

func TestQBInfoNotFound(t *testing.T) {
	server := newQBServer(t)
	server.onInfo = func(_ int32, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[]`)
	}
	client := newTestQB(t, server)
	_, err := client.Info(context.Background(), testHash)
	if !errors.Is(err, ErrTorrentNotFound) {
		t.Fatalf("error = %v, want ErrTorrentNotFound", err)
	}
}

func TestQBInfoRejectsBadHash(t *testing.T) {
	server := newQBServer(t)
	client := newTestQB(t, server)
	for _, hash := range []string{"", "abc", "../../etc/passwd", strings.Repeat("z", 40)} {
		if _, err := client.Info(context.Background(), hash); err == nil {
			t.Errorf("Info(%q) succeeded, want an error", hash)
		}
	}
}

func TestQBWaitCompletes(t *testing.T) {
	server := newQBServer(t)
	var polls atomic.Int32
	server.onInfo = func(_ int32, w http.ResponseWriter, r *http.Request) {
		call := polls.Add(1)
		progress := 0.25
		if call >= 2 {
			progress = 1
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"hash":"`+testHash+`","name":"Show","progress":`+formatFloat(progress)+`,"state":"downloading"}]`)
	}
	client := newTestQB(t, server)

	info, err := client.Wait(context.Background(), testHash, 2*time.Second, 5*time.Millisecond)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if info.Progress != 1 {
		t.Fatalf("progress = %v, want 1", info.Progress)
	}
	if polls.Load() < 2 {
		t.Fatalf("polls = %d, want at least 2", polls.Load())
	}
}

func TestQBWaitTimeout(t *testing.T) {
	server := newQBServer(t)
	server.onInfo = func(_ int32, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"hash":"`+testHash+`","name":"Show","progress":0.5,"state":"stalledDL","amount_left":1048576}]`)
	}
	client := newTestQB(t, server)

	start := time.Now()
	info, err := client.Wait(context.Background(), testHash, 40*time.Millisecond, 5*time.Millisecond)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("error = %v, want ErrTimeout", err)
	}
	if info == nil || info.Progress != 0.5 {
		t.Fatalf("last info = %+v, want progress 0.5", info)
	}
	if !strings.Contains(err.Error(), "keeps downloading") {
		t.Errorf("timeout error should say the download continues: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Wait took %v, want it to honour the 40ms timeout", elapsed)
	}
}

func TestQBWaitDetectsErrorState(t *testing.T) {
	server := newQBServer(t)
	server.onInfo = func(_ int32, w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"hash":"`+testHash+`","name":"Show","progress":0.5,"state":"error"}]`)
	}
	client := newTestQB(t, server)
	_, err := client.Wait(context.Background(), testHash, time.Second, 5*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "error") {
		t.Fatalf("error = %v, want a state error", err)
	}
}

// formatFloat avoids importing strconv in table-heavy tests.
func formatFloat(value float64) string {
	if value == 1 {
		return "1"
	}
	return "0.25"
}

func TestQBWaitDeadlineBeforeNextPoll(t *testing.T) {
	server := newQBServer(t)
	var polls atomic.Int32
	server.onInfo = func(_ int32, w http.ResponseWriter, _ *http.Request) {
		progress := "0.5"
		if polls.Add(1) > 1 {
			progress = "1"
		}
		_, _ = io.WriteString(w, `[{"hash":"`+testHash+`","progress":`+progress+`,"state":"downloading"}]`)
	}
	info, err := newTestQB(t, server).Wait(context.Background(), testHash, 100*time.Millisecond, 250*time.Millisecond)
	if !errors.Is(err, ErrTimeout) || info == nil || info.Progress != 0.5 {
		t.Fatalf("wait returned %+v, %v; want last progress 0.5 and ErrTimeout", info, err)
	}
}

func TestQBWaitCompleteButMissingFiles(t *testing.T) {
	server := newQBServer(t)
	server.onInfo = func(_ int32, w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"hash":"`+testHash+`","progress":1,"state":"missingFiles"}]`)
	}
	_, err := newTestQB(t, server).Wait(context.Background(), testHash, time.Second, time.Second)
	if err == nil {
		t.Fatal("Wait succeeded for missingFiles at 100%")
	}
}
