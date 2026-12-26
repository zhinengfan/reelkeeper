package drive

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// baidu-netdisk/bdpan-storage@68cf5c7, skills/baidu-drive/VERSION,
// scripts/login.sh and reference/{authentication,bdpan-commands}.md.
const baiduSkill = "v1.7.8"

func baiduDirectory(dir string) bool {
	return (dir == "/apps/bdpan" || strings.HasPrefix(dir, "/apps/bdpan/")) &&
		path.Clean(dir) == dir && !strings.ContainsAny(dir, "%\\\x00\r\n")
}

func (d *Official) baiduAuthorize(ctx context.Context, confirmed bool) (OfficialAuth, error) {
	args := []string{filepath.Join(d.cfg.SkillDir, "scripts", "login.sh")}
	if confirmed {
		args = append(args, "--confirmed")
	}
	out := d.run(ctx, "/bin/bash", "", args...)
	var resp struct {
		Code *int
		Data struct {
			Status string
			URL    string `json:"auth_url"`
		}
	}
	if json.Unmarshal(out.raw, &resp) != nil {
		return OfficialAuth{}, officialToolError(out)
	}
	auth := OfficialAuth{Status: resp.Data.Status}
	switch auth.Status {
	case "confirmation_required":
		return auth, ErrOfficialConsent
	case "authorization_required":
		auth.authURL = resp.Data.URL
		return auth, ErrOfficialAuth
	case "upgrade_required":
		return auth, ErrOfficialUnsupported
	case "authenticated":
		if out.err == nil && resp.Code != nil && *resp.Code == 0 {
			return auth, nil
		}
	}
	return OfficialAuth{}, officialToolError(out)
}

func (d *Official) baiduAccount(ctx context.Context) (string, error) {
	out := d.command(ctx, "", "whoami")
	var state struct {
		Code          int
		Authenticated *bool
		Valid         *bool          `json:"has_valid_token"`
		Owner         officialWireID `json:"owner_uid"`
		UK            officialWireID `json:"uk"`
	}
	if out.err != nil || json.Unmarshal(out.raw, &state) != nil || state.Code != 0 || state.Authenticated == nil || state.Valid == nil {
		return "", officialToolError(out)
	}
	if !*state.Authenticated || !*state.Valid {
		return "", ErrOfficialAuth
	}
	if state.Owner != "" && state.UK != "" && state.Owner != state.UK {
		return "", ErrOfficialAccount
	}
	if state.Owner != "" || state.UK != "" {
		return string(firstID(state.Owner, state.UK)), nil
	}
	// Some whoami builds report only token validity. The CLI's return link
	// carries owner_uid; uid is optional host attribution, never the owner.
	list := d.command(ctx, "", "ls", "/apps/bdpan")
	var rows []struct {
		URL string `json:"return_url"`
	}
	if list.err != nil || json.Unmarshal(list.raw, &rows) != nil {
		return "", officialToolError(list)
	}
	var owner string
	for _, row := range rows {
		u, err := url.Parse(row.URL)
		if err != nil {
			return "", ErrOfficialAccount
		}
		if id := u.Query().Get("owner_uid"); id != "" {
			if owner != "" && owner != id {
				return "", ErrOfficialAccount
			}
			owner = id
		}
	}
	return owner, nil
}

func firstID(a, b officialWireID) officialWireID {
	if a != "" {
		return a
	}
	return b
}

// bdpan uses both native JSON and a code/data envelope. A failed status
// query may carry the only copy of a transfer task ID.
func baiduResult(out officialOutput, dest any) error {
	var env struct {
		Code   *int
		Errno  int
		Error  string
		Status string
		Data   json.RawMessage
	}
	if json.Unmarshal(out.raw, &env) != nil {
		return officialToolError(out)
	}
	body := out.raw
	var data struct {
		Status string
		Errno  int
	}
	if len(env.Data) != 0 {
		body = env.Data
		if json.Unmarshal(body, &data) != nil {
			return officialToolError(out)
		}
		if env.Errno == 0 {
			env.Errno = data.Errno
		}
	}
	if json.Unmarshal(body, dest) != nil {
		return officialToolError(out)
	}
	for _, status := range []string{env.Status, data.Status} {
		switch status {
		case "confirmation_required":
			return ErrOfficialConsent
		case "authorization_required":
			return ErrOfficialAuth
		case "upgrade_required":
			return ErrOfficialUnsupported
		}
	}
	switch env.Errno {
	case -6, 13998, 13070, 13080, 13081:
		return ErrOfficialPending
	}
	if out.err != nil || env.Code != nil && *env.Code != 0 || env.Errno != 0 || env.Error != "" ||
		len(env.Data) != 0 && env.Code == nil {
		return officialToolError(out)
	}
	return nil
}

func (d *Official) baiduQuota(ctx context.Context) (int64, error) {
	if !d.supports(ctx, "quota", "--json") {
		return 0, ErrOfficialUnsupported
	}
	var q struct {
		Total *int64 `json:"total_bytes"`
		Used  *int64 `json:"used_bytes"`
		Free  *int64 `json:"free_bytes"`
	}
	if err := baiduResult(d.command(ctx, "", "quota"), &q); err != nil {
		return 0, err
	}
	if q.Total == nil || q.Used == nil || q.Free == nil || *q.Total <= 0 || *q.Used < 0 ||
		*q.Used > *q.Total || *q.Free != *q.Total-*q.Used {
		return 0, ErrOfficialEvidence
	}
	return *q.Free, nil
}

type baiduEntry struct {
	ID       officialWireID `json:"fs_id"`
	FSID     officialWireID `json:"fsid"`
	Path     string
	Name     string
	Filename string `json:"server_filename"`
	IsDir    *bool  `json:"is_dir"`
	Dir      *bool  `json:"isdir"`
	Size     int64
	MD5      string
	Modified json.RawMessage `json:"server_mtime"`
}

func (row baiduEntry) entry() (officialEntry, error) {
	id := string(firstID(row.ID, row.FSID))
	if !decimalID(id) || row.ID != "" && row.FSID != "" && row.ID != row.FSID ||
		row.IsDir != nil && row.Dir != nil && *row.IsDir != *row.Dir {
		return officialEntry{}, ErrOfficialEvidence
	}
	isDir := row.IsDir
	if isDir == nil {
		isDir = row.Dir
	}
	name := path.Base(row.Path)
	if isDir == nil || !officialName(name) || !path.IsAbs(row.Path) || len(row.Path) > 4096 || path.Clean(row.Path) != row.Path ||
		row.Name != "" && name != row.Name || row.Filename != "" && name != row.Filename {
		return officialEntry{}, ErrOfficialEvidence
	}
	e := officialEntry{OfficialFile: OfficialFile{ID: id, Name: name, Size: row.Size}}
	if *isDir {
		e.folder = row.Path
	} else {
		var modified int64
		if len(row.Modified) != 0 {
			raw := strings.Trim(string(row.Modified), "\"")
			if stamp, err := time.Parse(time.RFC3339, raw); err == nil {
				modified = stamp.UnixMilli()
			} else if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n >= 0 {
				modified = n
			} else {
				return officialEntry{}, ErrOfficialEvidence
			}
		}
		if hash, err := hex.DecodeString(row.MD5); row.MD5 != "" && (err != nil || len(hash) != 16) {
			return officialEntry{}, ErrOfficialEvidence
		}
		e.setVersion(strings.ToLower(row.MD5), modified)
	}
	return e, nil
}

func (d *Official) canListBaidu(ctx context.Context) bool {
	return d.supports(ctx, "transfer list", "--source-dir", "--page", "--page-size", "--json")
}

func (d *Official) baiduManifest(ctx context.Context, link string) ([]OfficialFile, error) {
	if !d.canListBaidu(ctx) {
		return nil, ErrOfficialUnsupported
	}
	return walkOfficial("", func(dir string, n int) (officialPage, error) {
		args := []string{"transfer", "list", link, "--page", strconv.Itoa(n), "--page-size", "100"}
		if dir != "" {
			args = append(args, "--source-dir", dir)
		}
		var data struct {
			Items []baiduEntry
			Count *int
			More  *bool `json:"has_more"`
		}
		if err := baiduResult(d.command(ctx, "", args...), &data); err != nil {
			return officialPage{}, err
		}
		if data.Count == nil || *data.Count != len(data.Items) || data.More == nil || len(data.Items) > 100 {
			return officialPage{}, ErrOfficialEvidence
		}
		page := officialPage{more: *data.More}
		for _, row := range data.Items {
			e, err := row.entry()
			if err != nil || row.ID == "" || dir != "" && path.Dir(row.Path) != dir {
				return officialPage{}, ErrOfficialEvidence
			}
			page.entries = append(page.entries, e)
		}
		return page, nil
	})
}

func (d *Official) canSelectBaidu(ctx context.Context) bool {
	return d.supports(ctx, "transfer select", "--fsid", "--dir", "--json")
}

func (d *Official) baiduTransfer(ctx context.Context, r OfficialTransfer, link, ids string, size int64) (OfficialTransfer, error) {
	if !d.canSelectBaidu(ctx) {
		return r, ErrOfficialUnsupported
	}
	free, err := d.baiduQuota(ctx)
	if err != nil {
		return r, err
	}
	if free < size {
		return r, ErrOfficialQuota
	}
	if err := d.checkAccount(ctx); err != nil {
		return r, err
	}
	out := d.command(ctx, "", "transfer", "select", link, "--fsid", ids, "--dir", d.cfg.Destination)
	if out.started {
		r.State = Unknown
	}
	var task struct {
		ID     officialWireID `json:"task_id"`
		Status string
		Dir    string
	}
	err = baiduResult(out, &task)
	r.TaskID = string(task.ID)
	if err != nil {
		return r, err
	}
	if task.Status != "submitted" || task.ID == "" || task.Dir != "" && task.Dir != d.cfg.Destination {
		return r, ErrOfficialPending
	}
	r.State = Confirmed
	return r, nil
}

func (d *Official) baiduFiles(ctx context.Context) (map[string]OfficialFile, error) {
	if !d.supports(ctx, "ls", "--json") {
		return nil, ErrOfficialUnsupported
	}
	out := d.command(ctx, "", "ls", d.cfg.Destination)
	var rows []baiduEntry
	if out.err != nil || json.Unmarshal(out.raw, &rows) != nil || rows == nil || len(rows) > maxOfficialEntries {
		return nil, officialToolError(out)
	}
	files := make(map[string]OfficialFile, len(rows))
	for _, row := range rows {
		e, err := row.entry()
		if err != nil || path.Dir(row.Path) != d.cfg.Destination || files[e.Name].ID != "" {
			return nil, ErrOfficialEvidence
		}
		files[e.Name] = e.OfficialFile
	}
	return files, nil
}

func (d *Official) baiduFetch(ctx context.Context, t OfficialTarget, dir, local string) (bool, error) {
	if !d.supports(ctx, "download", "--json") {
		return false, ErrOfficialUnsupported
	}
	remote := path.Join(d.cfg.Destination, t.Name)
	if !baiduDirectory(remote) || path.Dir(remote) != d.cfg.Destination {
		return false, ErrOfficialEvidence
	}
	out := d.command(ctx, dir, "download", remote, local)
	var result struct {
		FSID                  officialWireID
		Local, Remote, Status string
	}
	if err := baiduResult(out, &result); err != nil {
		return out.started, err
	}
	if string(result.FSID) != t.ID || result.Local != local || result.Status != "" ||
		result.Remote != remote && result.Remote != strings.TrimPrefix(remote, "/apps/bdpan/") {
		return out.started, ErrOfficialEvidence
	}
	return out.started, nil
}
