package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// quark-clouddrive/quarkclouddrive_offical@3f156ae, references/
// auth.md, file-share.md, file-saveas.md, file-ops.md and file-read.md.
const quarkSkill = "1.0.26"

var quarkAuthMarkers = [...]string{"未授权", "认证", "token"}

func quarkProgress(line []byte) bool {
	var msg struct {
		Action, Type string
		Code         int
	}
	return json.Unmarshal(line, &msg) == nil && msg.Action == "read-file" && msg.Type == "progress" && msg.Code == 0
}

func quarkResult(out officialOutput, action string, dest any) error {
	dec := json.NewDecoder(bytes.NewReader(out.raw))
	for {
		var msg struct {
			Code              *int
			Type, Action, Msg string
			Data              json.RawMessage
		}
		if dec.Decode(&msg) != nil {
			return officialToolError(out)
		}
		if msg.Action == "not_authenticated" && msg.Code != nil && *msg.Code < 0 {
			return ErrOfficialAuth
		}
		if msg.Action != action {
			return officialToolError(out)
		}
		if msg.Type == "result" && len(msg.Data) != 0 && json.Unmarshal(msg.Data, dest) != nil {
			return officialToolError(out)
		}
		if msg.Code != nil && *msg.Code != 0 {
			switch *msg.Code {
			case 32003:
				return ErrOfficialQuota
			case -118:
				if action == "login" {
					return nil
				}
			}
			if *msg.Code < 0 {
				message := strings.ToLower(msg.Msg)
				for _, marker := range quarkAuthMarkers {
					if strings.Contains(message, marker) {
						return ErrOfficialAuth
					}
				}
			}
			return officialToolError(out)
		}
		if action == "read-file" && (msg.Type == "progress" || msg.Type == "list") {
			continue
		}
		if out.err != nil || msg.Type != "result" || msg.Code == nil || len(msg.Data) == 0 ||
			dec.Decode(&struct{}{}) != io.EOF {
			return officialToolError(out)
		}
		return nil
	}
}

func (d *Official) quarkAuthorize(ctx context.Context, code string) (OfficialAuth, error) {
	args := []string{"login"}
	if code != "" {
		if !d.supports(ctx, "login", "--token") {
			return OfficialAuth{}, ErrOfficialUnsupported
		}
		args = append(args, "--token", code)
	}
	out := d.command(ctx, "", args...)
	var data struct {
		AuthURL string `json:"auth_url"`
		URL     string `json:"url"`
	}
	err := quarkResult(out, "login", &data)
	if err != nil && code == "" {
		if data.AuthURL == "" {
			data.AuthURL = data.URL
		}
		if strings.HasPrefix(data.AuthURL, "https://") {
			return OfficialAuth{Status: "authorization_required", authURL: data.AuthURL}, ErrOfficialAuth
		}
	}
	return OfficialAuth{}, err
}

func (d *Official) quarkAccount(ctx context.Context) (string, error) {
	var user struct {
		ID officialWireID `json:"user_id"`
	}
	if err := quarkResult(d.command(ctx, "", "get-user-info"), "get-user-info", &user); err != nil {
		return "", err
	}
	return string(user.ID), nil
}

type quarkEntry struct {
	ID      string `json:"fid"`
	Parent  string `json:"parent_fid"`
	Name    string `json:"filename"`
	Kind    string `json:"file_type"`
	Size    int64
	Updated int64  `json:"updated_at"`
	Hash    string `json:"content_hash"`
}

func (row quarkEntry) entry() (officialEntry, error) {
	if !officialID.MatchString(row.ID) || row.ID == "0" || !officialName(row.Name) {
		return officialEntry{}, ErrOfficialEvidence
	}
	e := officialEntry{OfficialFile: OfficialFile{ID: row.ID, Name: row.Name, Size: row.Size}}
	switch row.Kind {
	case "0":
		e.folder = row.ID
	case "1":
		if row.Updated < 0 {
			return officialEntry{}, ErrOfficialEvidence
		}
		e.setVersion(row.Hash, row.Updated)
	default:
		return officialEntry{}, ErrOfficialEvidence
	}
	return e, nil
}

func (d *Official) canListQuark(ctx context.Context) bool {
	return d.supports(ctx, "share-detail", "--url", "--page", "--size", "--pdir-fid")
}

func (d *Official) quarkManifest(ctx context.Context, link string) ([]OfficialFile, error) {
	if !d.canListQuark(ctx) {
		return nil, ErrOfficialUnsupported
	}
	return walkOfficial("0", func(dir string, n int) (officialPage, error) {
		var data struct {
			Count *int `json:"file_count"`
			Files []quarkEntry
			Info  struct {
				Total *int `json:"file_num"`
			} `json:"share_info"`
		}
		out := d.command(ctx, "", "share-detail", "--url", link, "--page", strconv.Itoa(n), "--size", "50", "--pdir-fid", dir)
		if err := quarkResult(out, "share-detail", &data); err != nil {
			return officialPage{}, err
		}
		if data.Count == nil || *data.Count != len(data.Files) || len(data.Files) > 50 {
			return officialPage{}, ErrOfficialEvidence
		}
		page := officialPage{more: len(data.Files) == 50}
		if dir == "0" && data.Info.Total != nil {
			count := (n-1)*50 + len(data.Files)
			if count > *data.Info.Total || count < *data.Info.Total && !page.more {
				return officialPage{}, ErrOfficialEvidence
			}
			page.more = count < *data.Info.Total
		}
		for _, row := range data.Files {
			e, err := row.entry()
			if err != nil || row.Parent != "" && row.Parent != dir {
				return officialPage{}, ErrOfficialEvidence
			}
			page.entries = append(page.entries, e)
		}
		return page, nil
	})
}

func (d *Official) canSelectQuark(ctx context.Context) bool {
	return d.supports(ctx, "saveas", "--url", "--fid-list", "--to-pdir-fid")
}

func (d *Official) quarkTransfer(ctx context.Context, r OfficialTransfer, link, ids string) (OfficialTransfer, error) {
	if !d.canSelectQuark(ctx) {
		return r, ErrOfficialUnsupported
	}
	if err := d.checkAccount(ctx); err != nil {
		return r, err
	}
	out := d.command(ctx, "", "saveas", "--url", link, "--fid-list", ids, "--to-pdir-fid", d.cfg.Destination)
	if out.started {
		r.State = Unknown
	}
	var task struct {
		ID     officialWireID `json:"task_id"`
		Kind   int            `json:"task_type"`
		Status int
		Save   struct {
			Dir string `json:"to_pdir_fid"`
		} `json:"save_as"`
	}
	err := quarkResult(out, "saveas", &task)
	r.TaskID = string(task.ID)
	if err != nil {
		return r, err
	}
	if task.Kind != 17 || task.ID == "" || task.Save.Dir != d.cfg.Destination || task.Status != 2 {
		return r, ErrOfficialPending
	}
	r.State, r.Complete = Confirmed, true
	return r, nil
}

func (d *Official) canBrowseQuark(ctx context.Context) bool {
	return d.supports(ctx, "browse", "--parent-fid", "--all", "--task-dir")
}

// The bounded stdout preview is not a directory listing. Read the complete
// JSONL artifact only from this invocation's private task directory.
func (d *Official) quarkFiles(ctx context.Context) (map[string]OfficialFile, error) {
	if !d.canBrowseQuark(ctx) {
		return nil, ErrOfficialUnsupported
	}
	dir, err := os.MkdirTemp(d.home.Real(), "browse-")
	if err != nil {
		return nil, ErrOfficialProfile
	}
	defer os.RemoveAll(dir)
	guard, err := officialPrivateDir(dir, "drive_profile")
	if err != nil {
		return nil, err
	}
	out := d.command(ctx, "", "browse", "--parent-fid", d.cfg.Destination, "--all", "--task-dir", dir)
	var report struct {
		Path    string `json:"file_path"`
		Parent  string `json:"parent_fid"`
		Count   *int
		HasMore *bool
	}
	if err := quarkResult(out, "browse", &report); err != nil {
		return nil, err
	}
	if report.Parent != d.cfg.Destination || report.Count == nil || *report.Count < 0 || *report.Count > maxOfficialEntries ||
		report.HasMore == nil || *report.HasMore || filepath.Dir(report.Path) != filepath.Join(dir, "browse") {
		return nil, ErrOfficialEvidence
	}
	f, err := guard.OpenRegular(report.Path)
	if err != nil {
		return nil, ErrOfficialEvidence
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !singleOfficialLink(info) || info.Size() > 32<<20 {
		return nil, ErrOfficialEvidence
	}
	dec := json.NewDecoder(io.LimitReader(f, 32<<20))
	files := make(map[string]OfficialFile, *report.Count)
	for i := 0; i < *report.Count; i++ {
		var row quarkEntry
		if dec.Decode(&row) != nil || row.Parent != report.Parent || files[row.Name].ID != "" {
			return nil, ErrOfficialEvidence
		}
		e, err := row.entry()
		if err != nil {
			return nil, err
		}
		files[e.Name] = e.OfficialFile
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		return nil, ErrOfficialEvidence
	}
	return files, nil
}

func (d *Official) quarkFetch(ctx context.Context, t OfficialTarget, dir, local string) (bool, error) {
	if !d.supports(ctx, "read-file", "--fid") {
		return false, ErrOfficialUnsupported
	}
	out := d.command(ctx, dir, "read-file", "--fid", t.ID)
	var result struct {
		TotalCount, SuccessCount, FailCount int
		Files                               []struct {
			FID, FileName, FilePath string
			FileSize                int64
			Success                 bool
		}
	}
	if err := quarkResult(out, "read-file", &result); err != nil {
		return out.started, err
	}
	if result.TotalCount != 1 || result.SuccessCount != 1 || result.FailCount != 0 || len(result.Files) != 1 {
		return out.started, ErrOfficialEvidence
	}
	f := result.Files[0]
	if !f.Success || f.FID != t.ID || f.FileName != t.Name || f.FilePath != local || f.FileSize != t.Size {
		return out.started, ErrOfficialEvidence
	}
	return out.started, nil
}
