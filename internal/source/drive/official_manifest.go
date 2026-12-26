package drive

import (
	"encoding/json"
	"path"
	"strconv"
	"strings"
)

// IDs may be quoted strings or JSON integers. Never round-trip a file ID
// through float64, even when the tool reports both representations.
type officialWireID string

func (id *officialWireID) UnmarshalJSON(raw []byte) error {
	var value string
	if len(raw) > 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
	} else {
		value = string(raw)
		if !decimalID(value) {
			return ErrOfficialEvidence
		}
	}
	if value == "0" || !officialID.MatchString(value) {
		return ErrOfficialEvidence
	}
	*id = officialWireID(value)
	return nil
}

func decimalID(s string) bool {
	return s != "" && s[0] != '0' && strings.Trim(s, "0123456789") == ""
}

type officialEntry struct {
	OfficialFile
	folder string
}

type officialPage struct {
	entries []officialEntry
	more    bool
}

const maxOfficialEntries = 10000

func walkOfficial(root string, read func(string, int) (officialPage, error)) ([]OfficialFile, error) {
	type directory struct{ id, name string }
	pending := []directory{{id: root}}
	seen := make(map[string]bool)
	var files []OfficialFile
	pages := 0
	for len(pending) != 0 {
		dir := pending[0]
		pending = pending[1:]
		for n := 1; ; n++ {
			pages++
			if pages > 256 {
				return nil, ErrOfficialEvidence
			}
			page, err := read(dir.id, n)
			if err != nil {
				return nil, err
			}
			if len(page.entries) == 0 && page.more || len(seen)+len(page.entries) > maxOfficialEntries {
				return nil, ErrOfficialEvidence
			}
			for _, e := range page.entries {
				if seen[e.ID] {
					return nil, ErrOfficialEvidence
				}
				seen[e.ID] = true
				if e.folder != "" {
					pending = append(pending, directory{e.folder, path.Join(dir.name, e.Name)})
					continue
				}
				e.Directory = dir.name
				files = append(files, e.OfficialFile)
			}
			if !page.more {
				break
			}
		}
	}
	return files, nil
}

func (f OfficialFile) identity() string {
	return officialRef(f.ID, f.Name, f.Directory, strconv.FormatInt(f.Size, 10), f.Version, strconv.FormatInt(f.UpdatedAt, 10))
}

func (f *OfficialFile) setVersion(hash string, modified int64) {
	// Quark share-detail reports Unix seconds and browse reports milliseconds.
	if modified > 0 && modified < 10000000000 {
		modified *= 1000
	}
	f.UpdatedAt = modified
	if hash != "" {
		f.Version = "hash:" + officialRef(hash)
	} else if modified > 0 {
		f.Version = "time:" + strconv.FormatInt(modified, 10)
	}
}

func (f OfficialFile) matchesCopy(dest OfficialFile) bool {
	if f.Size <= 0 || f.Size != dest.Size || f.Version == "" || dest.Version == "" {
		return false
	}
	if strings.HasPrefix(f.Version, "hash:") {
		return f.Version == dest.Version
	}
	return f.ID == dest.ID && f.UpdatedAt > 0 && f.UpdatedAt == dest.UpdatedAt
}
