package pan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
)

type childOutput struct {
	data     bytes.Buffer
	overflow bool
}

func (out *childOutput) Write(data []byte) (int, error) {
	if len(data) > panwire.MaxResponse-out.data.Len() {
		out.overflow = true
		return 0, ErrBuiltinFailed
	}
	return out.data.Write(data)
}

func (b *builtinSearch) run(ctx context.Context, req panwire.Request) (panwire.Response, error) {
	var response panwire.Response
	payload, err := json.Marshal(req)
	if err != nil || len(payload) > panwire.MaxRequest {
		return response, errors.New("pan: search request too large")
	}
	if ctx.Err() != nil {
		return response, ctx.Err()
	}
	path := b.path
	if path == "" {
		exe, err := os.Executable()
		if err != nil {
			return response, ErrBuiltinUnavailable
		}
		path = filepath.Join(filepath.Dir(exe), "rk-pansearch")
	}
	dir, err := os.MkdirTemp("", "rk-search-")
	if err != nil {
		return response, ErrBuiltinUnavailable
	}
	defer os.RemoveAll(dir)
	var out childOutput
	cmd := exec.CommandContext(ctx, path)
	cmd.Env = []string{"HOME=.", "TMPDIR=.", "CACHE_PATH=.", "CACHE_ENABLED=false", "GOMAXPROCS=2", "GOMEMLIMIT=128MiB", "GOTRACEBACK=none"}
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stdout = &out
	cmd.WaitDelay = 500 * time.Millisecond
	// stderr stays disconnected. A plugin error can contain the query, a
	// share code, a signed URL or a whole upstream response.
	err = cmd.Run()
	if ctx.Err() != nil {
		return response, ctx.Err()
	}
	if cmd.Process == nil {
		return response, ErrBuiltinUnavailable
	}
	if err != nil || out.overflow || decodeReply(out.data.Bytes(), &response) != nil {
		return response, ErrBuiltinFailed
	}
	if response.Protocol != req.Protocol || response.Commit != req.Commit || len(response.Sources) != len(req.Sources) {
		return response, ErrBuiltinFailed
	}
	for i, source := range response.Sources {
		if source.ID != req.Sources[i] || !panwire.ValidStatus(source.Status) || len(source.Hits) > panwire.MaxHits {
			return response, ErrBuiltinFailed
		}
		for _, hit := range source.Hits {
			switch hit.Type {
			case "title":
				if hit.URL != "" || hit.Password != "" {
					return response, ErrBuiltinFailed
				}
			case "magnet":
				if !strings.HasPrefix(strings.ToLower(hit.URL), "magnet:?") {
					return response, ErrBuiltinFailed
				}
			default:
				if !slices.Contains(req.Types, hit.Type) {
					return response, ErrBuiltinFailed
				}
			}
		}
	}
	return response, nil
}
