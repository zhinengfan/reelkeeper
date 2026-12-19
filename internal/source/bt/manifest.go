package bt

import (
	"bytes"
	"errors"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ManifestFile is keyed by its unmodified, slash-separated qB relative path.
type ManifestFile struct {
	Name string
	Size int64
}

var errManifest = errors.New("bt: invalid or unsupported v1 manifest")

// TorrentManifest reads only v1 torrents with an unambiguous original layout.
func TorrentManifest(data []byte) ([]ManifestFile, error) {
	metadata, info, err := torrentInfo(data)
	if err != nil {
		return nil, err
	}
	if metadata["piece layers"] != nil || info["meta version"] != nil || info["file tree"] != nil || !regularEntry(info, "name") {
		return nil, errManifest
	}
	root := string(info["name"].bytes())
	if !validComponent(root) {
		return nil, ErrUnsafePath
	}
	var files []ManifestFile
	if info["files"] == nil {
		files = []ManifestFile{{root, info["length"].positiveInt()}}
	} else {
		entries, err := info["files"].list(maxBencodeItems)
		if err != nil || info["length"] != nil {
			return nil, errManifest
		}
		for _, entry := range entries {
			fields, err := entry.dict()
			if err != nil || !regularEntry(fields, "path") {
				return nil, errManifest
			}
			path, err := fields["path"].list(32)
			if err != nil {
				return nil, errManifest
			}
			parts := []string{root}
			for _, part := range path {
				component := string(part.bytes())
				if !validComponent(component) {
					return nil, ErrUnsafePath
				}
				parts = append(parts, component)
			}
			files = append(files, ManifestFile{strings.Join(parts, "/"), fields["length"].positiveInt()})
		}
	}
	total, err := ValidateManifest(files)
	if err != nil {
		return nil, err
	}
	pieceLength, pieces := info["piece length"].positiveInt(), info["pieces"].bytes()
	if pieceLength <= 0 || len(pieces)%20 != 0 || int64(len(pieces)/20) != 1+(total-1)/pieceLength {
		return nil, errManifest
	}
	return files, nil
}

func regularEntry(fields map[string]bvalue, key string) bool {
	if alt := fields[key+".utf-8"]; alt != nil && !bytes.Equal(alt, fields[key]) {
		return false
	}
	attr := fields["attr"]
	return fields["symlink path"] == nil && (attr == nil || attr.bytes() != nil && !bytes.ContainsAny(attr.bytes(), "lp"))
}

// ValidateManifest checks the complete file list before filtering even samples
// and subtitles. The returned total is safe to use for the package size limit.
func ValidateManifest(files []ManifestFile) (int64, error) {
	if len(files) == 0 || len(files) > maxBencodeItems {
		return 0, errManifest
	}
	var total int64
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if file.Size <= 0 || file.Size > math.MaxInt64-total {
			return 0, errManifest
		}
		total += file.Size
		if len(file.Name) > 4096 || strings.Count(file.Name, "/") > 32 {
			return 0, ErrUnsafePath
		}
		for _, part := range strings.Split(file.Name, "/") {
			if !validComponent(part) {
				return 0, ErrUnsafePath
			}
		}
		name := strings.ToLower(file.Name)
		if seen[name] {
			return 0, errManifest
		}
		seen[name] = true
	}
	for name := range seen {
		for i := range name {
			if name[i] == '/' && seen[name[:i]] {
				return 0, errManifest
			}
		}
	}
	return total, nil
}

func validComponent(s string) bool {
	return s != "" && len(s) <= 255 && utf8.ValidString(s) && strings.TrimSpace(s) == s &&
		!strings.HasSuffix(s, ".") && !strings.ContainsAny(s, "/\\:*?\"<>|") &&
		strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) < 0
}
