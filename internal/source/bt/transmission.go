package bt

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

// Transmission numbers can change on a daemon restart. Only the hash is a
// stable lookup key. Labels returned by the daemon carry ownership evidence.
type TransmissionTorrent struct {
	Hash, SavePath       string
	Labels               []string
	Status, Error        int
	Size, Left, Activity int64

	session   *transmissionSession
	fileCount int
}

type TransmissionFile struct {
	Name            string
	Size, Completed int64
	Wanted          bool
}

var ErrTransmissionDuplicate = errors.New("transmission: duplicate torrent")

// ReadOnly reports a restriction learned during negotiation. Add always
// checks the actual session, including when no probe has run yet.
func (c *TransmissionClient) ReadOnly() bool {
	s := c.session.Load()
	return s != nil && !s.addLabels
}

func (c *TransmissionClient) SelectionSupported(ctx context.Context) (bool, error) {
	session, err := c.protocol(ctx)
	return session != nil && session.addLabels, err
}

func (c *TransmissionClient) writeSession(ctx context.Context) (*transmissionSession, error) {
	s, err := c.protocol(ctx)
	if err != nil {
		return s, errors.Join(ErrCommandNotSent, err)
	}
	// RPC 16 could edit labels after adding a torrent but could not attach
	// them at creation. A later edit could claim somebody else's duplicate.
	if !s.addLabels {
		return s, errors.Join(ErrCommandNotSent, errors.New("transmission: adding with labels requires RPC 17 or later"))
	}
	return s, nil
}

func (c *TransmissionClient) Add(ctx context.Context, hash string, data []byte, opts AddOptions) error {
	actual, err := InfoHashV1(data)
	if err != nil || !strings.EqualFold(actual, hash) || len(opts.Tags) == 0 {
		return errors.Join(ErrCommandNotSent, ErrInvalidRelease)
	}
	if !filepath.IsAbs(opts.SavePath) || filepath.Clean(opts.SavePath) != opts.SavePath ||
		filepath.Dir(opts.SavePath) == opts.SavePath || strings.ContainsAny(opts.SavePath, "\x00\n\r") {
		return errors.Join(ErrCommandNotSent, ErrUnsafePath)
	}
	files, err := TorrentManifest(data)
	if err != nil || len(files) > 1 && !opts.Stopped {
		return errors.Join(ErrCommandNotSent, errManifest)
	}
	for _, tag := range opts.Tags {
		if tag == "" || strings.TrimSpace(tag) != tag || strings.ContainsAny(tag, ",\r\n\x00") {
			return errors.Join(ErrCommandNotSent, errors.New("transmission: invalid label"))
		}
	}
	s, err := c.writeSession(ctx)
	if err != nil {
		return err
	}
	out, err := c.call(ctx, s, "torrent_add", map[string]any{
		"metainfo": data, "paused": opts.Stopped, "labels": opts.Tags,
		s.key("download-dir", "download_dir"): opts.SavePath,
	})
	if err != nil {
		return err
	}
	if _, ok := out[s.key("torrent-duplicate", "torrent_duplicate")]; ok {
		return ErrTransmissionDuplicate
	}
	var added transmissionResult
	var id int64
	var name string
	if !out.read(s.key("torrent-added", "torrent_added"), &added) || s.hash(added) != actual ||
		!added.read("id", &id) || id <= 0 || !added.read("name", &name) || name == "" {
		return errTransmissionResponse
	}
	return nil
}

func (s transmissionSession) hash(row transmissionResult) string {
	var hash string
	if json.Unmarshal(row[s.key("hashString", "hash_string")], &hash) != nil || !transmissionHash(hash) {
		return ""
	}
	return strings.ToLower(hash)
}

func transmissionHash(hash string) bool {
	_, err := normalizeHash(hash)
	return len(hash) == 40 && err == nil
}

func (c *TransmissionClient) torrents(ctx context.Context, s *transmissionSession, hash string, fields ...string) ([]transmissionResult, *transmissionSession, error) {
	params := map[string]any{"fields": append(fields, s.key("hashString", "hash_string"))}
	if hash != "" {
		params["ids"] = []string{strings.ToLower(hash)}
	}
	out, err := c.call(ctx, s, "torrent_get", params)
	if challenge, ok := err.(*transmissionChallenge); ok {
		next, sessionErr := c.negotiate(ctx, challenge.session)
		if sessionErr != nil {
			return nil, nil, sessionErr
		}
		if next.modern != s.modern {
			return nil, nil, errors.New("transmission: RPC protocol changed")
		}
		s = next
		out, err = c.call(ctx, s, "torrent_get", params)
	}
	if err != nil {
		return nil, nil, err
	}
	var rows []transmissionResult
	if json.Unmarshal(out["torrents"], &rows) != nil || rows == nil {
		return nil, nil, errTransmissionResponse
	}
	if hash != "" {
		if len(rows) == 0 {
			return nil, nil, ErrTorrentNotFound
		}
		if len(rows) != 1 || !strings.EqualFold(s.hash(rows[0]), hash) {
			return nil, nil, errTransmissionResponse
		}
	}
	return rows, s, nil
}

func (c *TransmissionClient) Probe(ctx context.Context) error {
	s, err := c.protocol(ctx)
	if err != nil {
		return err
	}
	rows, s, err := c.torrents(ctx, s, "")
	if err != nil {
		return err
	}
	for _, row := range rows {
		if s.hash(row) == "" {
			return errTransmissionResponse
		}
	}
	return nil
}

func (c *TransmissionClient) Info(ctx context.Context, hash string) (TransmissionTorrent, error) {
	if !transmissionHash(hash) {
		return TransmissionTorrent{}, ErrInvalidRelease
	}
	rows, err := c.list(ctx, hash)
	if err != nil {
		return TransmissionTorrent{}, err
	}
	return rows[0], nil
}

func (c *TransmissionClient) List(ctx context.Context) ([]TransmissionTorrent, error) {
	return c.list(ctx, "")
}

func (c *TransmissionClient) list(ctx context.Context, hash string) ([]TransmissionTorrent, error) {
	s, err := c.protocol(ctx)
	if err != nil {
		return nil, err
	}
	dir := s.key("downloadDir", "download_dir")
	size := s.key("sizeWhenDone", "size_when_done")
	left := s.key("leftUntilDone", "left_until_done")
	activity := s.key("activityDate", "activity_date")
	count := s.key("file-count", "file_count")
	rows, s, err := c.torrents(ctx, s, hash, dir, "labels", "status", "error", size, left, activity, count)
	if err != nil {
		return nil, err
	}
	out := make([]TransmissionTorrent, 0, len(rows))
	for _, row := range rows {
		t := TransmissionTorrent{Hash: s.hash(row), session: s}
		if t.Hash == "" || !row.read(dir, &t.SavePath) || !filepath.IsAbs(t.SavePath) ||
			!row.read("labels", &t.Labels) || !row.read("status", &t.Status) || t.Status < 0 || t.Status > 6 ||
			!row.read("error", &t.Error) || t.Error < 0 || t.Error > 3 ||
			!row.read(size, &t.Size) || t.Size < 0 || !row.read(left, &t.Left) || t.Left < 0 || t.Left > t.Size ||
			!row.read(activity, &t.Activity) || s.addLabels && (!row.read(count, &t.fileCount) || t.fileCount < 0) {
			return nil, errTransmissionResponse
		}
		out = append(out, t)
	}
	return out, nil
}

func (r transmissionResult) read(key string, dst any) bool {
	b := r[key]
	return len(b) > 0 && string(b) != "null" && json.Unmarshal(b, dst) == nil
}

func (c *TransmissionClient) Files(ctx context.Context, hash string) ([]TransmissionFile, error) {
	if !transmissionHash(hash) {
		return nil, ErrInvalidRelease
	}
	s, err := c.protocol(ctx)
	if err != nil {
		return nil, err
	}
	rows, s, err := c.torrents(ctx, s, hash, "files", "wanted")
	if err != nil {
		return nil, err
	}
	var files []transmissionResult
	var wanted []json.RawMessage
	if !rows[0].read("files", &files) || !rows[0].read("wanted", &wanted) || len(files) != len(wanted) || len(files) == 0 || len(files) > maxBencodeItems {
		return nil, errTransmissionResponse
	}
	out := make([]TransmissionFile, len(files))
	manifest := make([]ManifestFile, len(files))
	for i, row := range files {
		f := &out[i]
		if !row.read("name", &f.Name) || !row.read("length", &f.Size) || !row.read(s.key("bytesCompleted", "bytes_completed"), &f.Completed) || f.Completed < 0 || f.Completed > f.Size {
			return nil, errTransmissionResponse
		}
		// RPC 17 used both numbers and booleans across patch releases.
		switch string(wanted[i]) {
		case "true", "1":
			f.Wanted = true
		case "false", "0":
		default:
			return nil, errTransmissionResponse
		}
		manifest[i] = ManifestFile{Name: f.Name, Size: f.Size}
	}
	if _, err := ValidateManifest(manifest); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *TransmissionClient) SetFilePriority(ctx context.Context, target TransmissionTorrent, indexes []int, priority int) error {
	// An empty file list means all files to Transmission.
	if len(indexes) == 0 || len(indexes) > maxBencodeItems || priority != 0 && priority != 1 {
		return ErrCommandNotSent
	}
	// Transmission can apply the valid subset of an out-of-range request.
	seen := make(map[int]bool, len(indexes))
	for _, i := range indexes {
		if i < 0 || i >= target.fileCount || seen[i] {
			return ErrCommandNotSent
		}
		seen[i] = true
	}
	return c.control(ctx, target, "torrent_set", indexes, priority)
}

func (c *TransmissionClient) Start(ctx context.Context, target TransmissionTorrent) error {
	return c.control(ctx, target, "torrent_start", nil, 0)
}

func (c *TransmissionClient) Stop(ctx context.Context, target TransmissionTorrent) error {
	return c.control(ctx, target, "torrent_stop", nil, 0)
}

// Bind a command to the session that returned the inspected task. A
// concurrent reconnect cannot transfer a write to a new daemon session.
func (c *TransmissionClient) control(ctx context.Context, target TransmissionTorrent, method string, indexes []int, priority int) error {
	s := target.session
	if s == nil || s != c.session.Load() || !s.addLabels || target.fileCount == 0 || !transmissionHash(target.Hash) {
		return ErrCommandNotSent
	}
	params := map[string]any{"ids": []string{target.Hash}}
	if method == "torrent_set" {
		field := s.key("files-unwanted", "files_unwanted")
		if priority == 1 {
			field = s.key("files-wanted", "files_wanted")
		}
		params[field] = indexes
	}
	_, err := c.call(ctx, s, method, params)
	return err
}
