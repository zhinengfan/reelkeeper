package bt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTransmissionRPC(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	for _, modern := range []bool{false, true} {
		t.Run(map[bool]string{false: "rpc17", true: "jsonrpc6"}[modern], func(t *testing.T) {
			var starts, stops, sets atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, pass, auth := r.BasicAuth()
				if !auth || user != "test" || pass != "demo" || r.Method != "POST" || r.URL.Path != "/proxy/rpc" {
					t.Error("wrong endpoint or HTTP authentication")
				}
				if r.Header.Get("X-Transmission-Session-Id") != "fixture" {
					w.Header().Set("X-Transmission-Session-Id", "fixture")
					if modern {
						w.Header().Set("X-Transmission-Rpc-Version", "6.0.1")
					}
					w.WriteHeader(http.StatusConflict)
					return
				}
				var in struct {
					Method            string
					JSONRPC           string
					ID                int
					Params, Arguments json.RawMessage
				}
				if json.NewDecoder(r.Body).Decode(&in) != nil {
					t.Error("invalid RPC body")
					return
				}
				wire := func(old, current string) string {
					if modern {
						return current
					}
					return old
				}
				args := in.Arguments
				if modern {
					if in.JSONRPC != "2.0" || in.ID == 0 || in.Arguments != nil {
						t.Error("expected JSON-RPC 2.0")
					}
					args = in.Params
				} else if in.JSONRPC != "" || in.Params != nil {
					t.Error("expected legacy RPC")
				}
				var params struct {
					Fields, IDs []string
					Want        []int `json:"files_wanted"`
					Skip        []int `json:"files_unwanted"`
					OldWant     []int `json:"files-wanted"`
					OldSkip     []int `json:"files-unwanted"`
				}
				if err := json.Unmarshal(args, &params); err != nil {
					t.Error("invalid RPC parameters")
				}
				result := "{}"
				switch in.Method {
				case wire("session-get", "session_get"):
					result = wire(`{"rpc-version":17,"rpc-version-semver":"5.3.0"}`, `{"rpc_version":19,"rpc_version_semver":"6.0.1"}`)
				case wire("torrent-get", "torrent_get"):
					if !slices.Contains(params.Fields, wire("hashString", "hash_string")) {
						t.Error("missing stable hash")
					}
					switch {
					case len(params.IDs) == 0:
						result = `{"torrents":[]}`
					case slices.Contains(params.Fields, "files"):
						if !slices.Contains(params.Fields, "wanted") {
							t.Error("missing selection flags")
						}
						result = wire(
							`{"torrents":[{"hashString":"`+hash+`","files":[{"name":"A","length":4,"bytesCompleted":1},{"name":"B","length":8,"bytesCompleted":8}],"wanted":[0,1]}]}`,
							`{"torrents":[{"hash_string":"`+hash+`","files":[{"name":"A","length":4,"bytes_completed":1},{"name":"B","length":8,"bytes_completed":8}],"wanted":[false,true]}]}`)
					default:
						result = wire(
							`{"torrents":[{"hashString":"`+hash+`","downloadDir":"/incoming","labels":["test"],"status":4,"error":0,"sizeWhenDone":8,"leftUntilDone":5,"activityDate":34,"file-count":2}]}`,
							`{"torrents":[{"hash_string":"`+hash+`","download_dir":"/incoming","labels":["test"],"status":4,"error":0,"size_when_done":8,"left_until_done":5,"activity_date":34,"file_count":2}]}`)
					}
				case wire("torrent-set", "torrent_set"):
					sets.Add(1)
					want, skip := params.OldWant, params.OldSkip
					if modern {
						want, skip = params.Want, params.Skip
					}
					if !(slices.Equal(want, []int{0}) && skip == nil || slices.Equal(skip, []int{1}) && want == nil) {
						t.Error("wanted and unwanted must contain only explicit zero-based indexes")
					}
				case wire("torrent-start", "torrent_start"):
					starts.Add(1)
				case wire("torrent-stop", "torrent_stop"):
					stops.Add(1)
				default:
					t.Errorf("unexpected method %q", in.Method)
				}
				if !strings.HasPrefix(in.Method, "session") && len(params.Fields) == 0 && !slices.Equal(params.IDs, []string{hash}) {
					t.Error("write not scoped to the hash")
				}
				if modern {
					fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, in.ID, result)
				} else {
					fmt.Fprintf(w, `{"result":"success","arguments":%s}`, result)
				}
			}))
			defer server.Close()
			c, err := NewTransmission(TransmissionConfig{URL: server.URL + "/proxy/rpc", Username: "test", Password: "demo"})
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := c.Probe(ctx); err != nil {
				t.Fatal(err)
			}
			if ok, err := c.SelectionSupported(ctx); err != nil || !ok {
				t.Fatalf("selection=%t err=%v", ok, err)
			}
			row, err := c.Info(ctx, hash)
			if err != nil || row.Hash != hash || row.SavePath != "/incoming" || row.Status != 4 || row.Size != 8 || row.Left != 5 || row.Activity != 34 || !slices.Equal(row.Labels, []string{"test"}) {
				t.Fatalf("unexpected torrent %+v, %v", row, err)
			}
			files, err := c.Files(ctx, hash)
			if err != nil || len(files) != 2 || files[0].Wanted || files[0].Completed != 1 || files[0].Size != 4 || !files[1].Wanted || files[1].Name != "B" || files[1].Completed != 8 {
				t.Fatalf("unexpected files %+v, %v", files, err)
			}
			for _, ids := range [][]int{nil, {}, {-1}, {0, 0}, {0, 2}, {0, 10001}} {
				if err := c.SetFilePriority(ctx, row, ids, 1); !errors.Is(err, ErrCommandNotSent) {
					t.Fatalf("invalid indexes %v: %v", ids, err)
				}
			}
			if c.Start(ctx, TransmissionTorrent{}) == nil || c.Stop(ctx, TransmissionTorrent{Hash: hash}) == nil || c.SetFilePriority(ctx, row, []int{1}, 7) == nil {
				t.Fatal("unsafe request accepted")
			}
			if err := c.SetFilePriority(ctx, row, []int{0}, 1); err != nil {
				t.Fatal(err)
			}
			if err := c.SetFilePriority(ctx, row, []int{1}, 0); err != nil {
				t.Fatal(err)
			}
			if c.Start(ctx, row) != nil || c.Stop(ctx, row) != nil || sets.Load() != 2 || starts.Load() != 1 || stops.Load() != 1 {
				t.Fatal("wrong control requests")
			}
		})
	}
}

func TestTransmissionUnsentAndAmbiguous(t *testing.T) {
	data := manifestTorrent("6:lengthi9e4:name5:a.mkv")
	hash, err := InfoHashV1(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		status   int
		response string
		notSent  bool
	}{
		{"unsupported before submit", 0, `{"result":"success","arguments":{"rpc-version":16}}`, true},
		{"unknown protocol", 0, `{"result":"success","arguments":{"rpc-version":25,"rpc-version-semver":"7.0.0"}}`, true},
		{"malformed version", 0, `{}`, true},
		{"lost reply", 502, "private-response", false},
		{"invalid success", 200, `{"result":"success","arguments":{}}`, false},
		{"incomplete receipt", 200, `{"result":"success","arguments":{"torrent-added":{"hashString":"` + hash + `"}}}`, false},
		{"wrong receipt", 200, `{"result":"success","arguments":{"torrent-added":{"hashString":"0123456789abcdef0123456789abcdef01234567","id":32,"name":"a.mkv"}}}`, false},
		{"upstream error", 200, `{"result":"private-response"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var adds atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Method string }
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Method == "session-get" {
					if tc.status == 0 {
						fmt.Fprint(w, tc.response)
					} else {
						fmt.Fprint(w, `{"result":"success","arguments":{"rpc-version":17}}`)
					}
					return
				}
				if req.Method != "torrent-add" || tc.status == 0 {
					t.Errorf("unexpected mutation %q", req.Method)
					return
				}
				adds.Add(1)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.response)
			}))
			defer srv.Close()
			c, err := NewTransmission(TransmissionConfig{URL: srv.URL, Timeout: 2 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			err = c.Add(context.Background(), hash, data, AddOptions{SavePath: "/incoming", Tags: []string{"sample"}})
			if err == nil || errors.Is(err, ErrCommandNotSent) != tc.notSent || strings.Contains(err.Error(), "private-response") || adds.Load() > 1 || (adds.Load() == 0) != tc.notSent {
				t.Fatalf("adds=%d error=%v", adds.Load(), err)
			}
		})
	}
}

func TestTransmissionExpiredSession(t *testing.T) {
	const known = "0123456789abcdef0123456789abcdef01234567"
	var active atomic.Int32
	active.Store(1)
	var written atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := fmt.Sprintf("session-%d", active.Load())
		if r.Header.Get("X-Transmission-Session-Id") != token {
			w.Header().Set("X-Transmission-Session-Id", token)
			w.WriteHeader(http.StatusConflict)
			return
		}
		var req struct{ Method string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "session-get":
			fmt.Fprint(w, `{"result":"success","arguments":{"rpc-version":17}}`)
		case "torrent-get":
			fmt.Fprint(w, `{"result":"success","arguments":{"torrents":[{"hashString":"`+known+`","downloadDir":"/incoming","labels":["test"],"status":0,"error":0,"sizeWhenDone":8,"leftUntilDone":5,"activityDate":34,"file-count":2}]}}`)
		default:
			written.Add(1)
			fmt.Fprint(w, `{"result":"success"}`)
		}
	}))
	defer server.Close()
	c, err := NewTransmission(TransmissionConfig{URL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	before, err := c.Info(ctx, known)
	if err != nil {
		t.Fatal(err)
	}
	active.Store(2)
	after, err := c.Info(ctx, known)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(c.Start(ctx, before), ErrCommandNotSent) || !errors.Is(c.Stop(ctx, before), ErrCommandNotSent) ||
		!errors.Is(c.SetFilePriority(ctx, before, []int{1}, 1), ErrCommandNotSent) || written.Load() != 0 {
		t.Fatal("accepted evidence from an old daemon session")
	}
	if err := c.Start(ctx, after); err != nil || written.Load() != 1 {
		t.Fatalf("cannot control a freshly inspected task after reconnect: %v", err)
	}
	active.Store(3)
	data := manifestTorrent("6:lengthi9e4:name5:a.mkv")
	hash, err := InfoHashV1(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Add(ctx, hash, data, AddOptions{Tags: []string{"demo"}, SavePath: "/incoming"}); !errors.Is(err, ErrCommandNotSent) || written.Load() != 1 {
		t.Fatalf("replayed a control on a restarted server: %v", err)
	}
	if err := c.Probe(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTransmissionRejectsUntrustedResponses(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct {
		name, version, body string
	}{
		{"invalid version", `{"rpc-version":17,"rpc-version-semver":52}`, `{"torrents":[]}`},
		{"bad version suffix", `{"rpc-version":17,"rpc-version-semver":"5.3.invalid"}`, `{"torrents":[]}`},
		{"missing task list", "", `{}`},
		{"different hash", "", `{"torrents":[{"hashString":"1111111111111111111111111111111111111111","files":[{"name":"f","length":1,"bytesCompleted":1}],"wanted":[1]}]}`},
		{"unknown file flag", "", `{"torrents":[{"hashString":"` + hash + `","files":[{"name":"f","length":1,"bytesCompleted":1}],"wanted":[2]}]}`},
		{"partial flags", "", `{"torrents":[{"hashString":"` + hash + `","files":[{"name":"f","length":1,"bytesCompleted":1}],"wanted":[]}]}`},
		{"conflicting file evidence", "", `{"torrents":[{"hashString":"` + hash + `","files":[{"name":"f","length":1,"bytesCompleted":2}],"wanted":[true]}]}`},
		{"unsafe path", "", `{"torrents":[{"hashString":"` + hash + `","files":[{"name":"../f","length":1,"bytesCompleted":1}],"wanted":[true]}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Method string }
				_ = json.NewDecoder(r.Body).Decode(&req)
				body := tc.body
				if req.Method == "session-get" {
					body = tc.version
					if body == "" {
						body = `{"rpc-version":17}`
					}
				}
				fmt.Fprintf(w, `{"result":"success","arguments":%s}`, body)
			}))
			defer srv.Close()
			c, err := NewTransmission(TransmissionConfig{URL: srv.URL})
			if err != nil {
				t.Fatal(err)
			}
			if tc.version != "" {
				if ok, err := c.SelectionSupported(context.Background()); ok || err == nil {
					t.Fatalf("unverified version: %v %v", ok, err)
				}
			} else if _, err := c.Files(context.Background(), hash); err == nil || errors.Is(err, ErrTorrentNotFound) {
				t.Fatalf("accepted untrusted response: %v", err)
			}
		})
	}
}

func TestTransmissionNoRedirectOrSecretEcho(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	defer other.Close()
	from := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/private-response", http.StatusTemporaryRedirect)
	}))
	defer from.Close()
	c, err := NewTransmission(TransmissionConfig{URL: from.URL, Username: "demo", Password: "private-response"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Probe(context.Background()); err == nil || leaked.Load() || strings.Contains(err.Error(), "private-response") {
		t.Fatalf("redirect or error leak: %v", err)
	}
}
