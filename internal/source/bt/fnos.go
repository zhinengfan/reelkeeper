package bt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// FNOSConfig uses an already authorized fnos-cli profile. With no URL the
// CLI restores the device saved for that profile.
type FNOSConfig struct {
	Profile, URL string
	Timeout      time.Duration
}

type FNOSClient struct {
	args    []string
	timeout time.Duration
}

var (
	ErrFNOSCLIUnavailable = errors.New("fnOS: fnos-cli is not installed in the service environment")
	errFNOSResponse       = errors.New("fnOS: incomplete or unsuccessful Download Center response")
	fnosProfile           = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
)

func NewFNOS(cfg FNOSConfig) (*FNOSClient, error) {
	if !fnosProfile.MatchString(cfg.Profile) {
		return nil, errors.New("fnOS: specify an authorized CLI profile")
	}
	args := []string{"--profile", cfg.Profile}
	if cfg.URL != "" {
		u, err := parseBaseURL(cfg.URL)
		if err != nil || u.Hostname() == "" || strings.HasPrefix(u.Hostname(), "-") || u.User != nil || u.ForceQuery || u.Path != "" && u.Path != "/" {
			return nil, errors.New("fnOS: specify the device origin without a path or credentials")
		}
		port := u.Port()
		if port == "" {
			port = "443"
			if u.Scheme == "http" {
				port = "80"
			}
		}
		args = append(args, "--host", u.Hostname(), "--port", port, "--scheme", u.Scheme)
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	return &FNOSClient{args: append(args, "download"), timeout: cfg.Timeout}, nil
}

type fnosOutput []byte

func (out *fnosOutput) Write(p []byte) (int, error) {
	if len(*out)+len(p) > 8<<20 {
		return 0, errFNOSResponse
	}
	*out = append(*out, p...)
	return len(p), nil
}

func (c *FNOSClient) read(ctx context.Context, dst any, args ...string) error {
	cmd := exec.CommandContext(ctx, "fnos-cli", slices.Concat(c.args, args)...)
	if cmd.Err != nil {
		return ErrFNOSCLIUnavailable
	}
	cmd.Env = []string{"LC_ALL=C"}
	for _, key := range []string{
		"PATH", "HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
		"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "FNOS_CLI_CONFIG_DIR",
	} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	var out fnosOutput
	cmd.Stdout = &out
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("fnOS: cannot read Download Center with this CLI profile")
	}
	return decodeFNOS(out, dst)
}

// The CLI can unwrap data.rsp, data.body or a JSON string inside a block.
// A transport success alone says nothing about the inner operation.
func decodeFNOS(raw []byte, dst any) error {
unwrap:
	for depth := 0; ; depth++ {
		raw = bytes.TrimSpace(raw)
		if depth > 4 || len(raw) == 0 {
			return errFNOSResponse
		}
		if raw[0] == '[' {
			break
		}
		if raw[0] != '{' {
			return errFNOSResponse
		}
		var msg struct {
			Result          string
			Errno, Code     int
			Errors, Errs    []json.RawMessage
			Data, Rsp, Body json.RawMessage
			Block           *struct {
				Offset *int
				Total  int `json:"total_size"`
				Data   string
			}
		}
		if json.Unmarshal(raw, &msg) != nil || msg.Result != "" && msg.Result != "succ" ||
			msg.Errno != 0 || msg.Code != 0 && msg.Code != 200 || len(msg.Errors)+len(msg.Errs) > 0 {
			return errFNOSResponse
		}
		switch {
		case msg.Data != nil:
			raw = msg.Data
		case msg.Rsp != nil:
			raw = msg.Rsp
		case msg.Body != nil:
			raw = msg.Body
		case msg.Block != nil:
			b := msg.Block
			if b.Offset == nil || *b.Offset != 0 || b.Total != len(b.Data) {
				return errFNOSResponse
			}
			raw = []byte(b.Data)
		default:
			break unwrap
		}
	}
	if json.Unmarshal(raw, dst) != nil {
		return errFNOSResponse
	}
	return nil
}

type fnosTask struct {
	ID        int64
	SaveDir   string `json:"save_dir"`
	ErrorCode int    `json:"error_code"`
}

func (c *FNOSClient) list(ctx context.Context) ([]fnosTask, error) {
	var result struct{ Tasks []fnosTask }
	if err := c.read(ctx, &result, "ls"); err != nil {
		return nil, err
	}
	if result.Tasks == nil {
		return nil, errFNOSResponse
	}
	seen := make(map[int64]bool, len(result.Tasks))
	for _, task := range result.Tasks {
		if task.ID <= 0 || seen[task.ID] {
			return nil, errFNOSResponse
		}
		seen[task.ID] = true
	}
	return result.Tasks, nil
}

func (c *FNOSClient) Probe(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	_, err := c.list(ctx)
	return err
}

type FNOSFile struct {
	Name     string
	Size     int64
	Progress float64
	Priority *int // An omitted priority is not evidence the file was skipped.
}

// CompletedFiles only supplies mount evidence. A local task number is not
// proof that ReelKeeper created the task or can control it by infohash.
func (c *FNOSClient) CompletedFiles(ctx context.Context, root string) ([]FNOSFile, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	tasks, err := c.list(ctx)
	if err != nil {
		return nil, err
	}
tasks:
	for _, task := range tasks {
		if task.SaveDir != root || task.ErrorCode != 0 {
			continue
		}
		id := strconv.FormatInt(task.ID, 10)
		var info struct {
			SavePath  string `json:"save_path"`
			Completed int64  `json:"completion_date"`
		}
		if err := c.read(ctx, &info, "info", id); err != nil {
			return nil, err
		}
		if info.SavePath != root || info.Completed <= 0 {
			continue
		}
		var files []FNOSFile
		if err := c.read(ctx, &files, "files", id); err != nil {
			return nil, err
		}
		if len(files) == 0 || len(files) > maxBencodeItems {
			return nil, errFNOSResponse
		}
		selected := false
		for _, file := range files {
			if file.Priority == nil || *file.Priority < 0 {
				continue tasks
			}
			if *file.Priority == 0 {
				continue
			}
			if file.Progress != 1 || file.Size <= 0 || file.Name == "" {
				continue tasks
			}
			selected = true
		}
		if selected {
			return files, nil
		}
	}
	return nil, nil
}
