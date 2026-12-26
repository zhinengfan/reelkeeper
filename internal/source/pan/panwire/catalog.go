// Package panwire is shared, without module dependencies, by rk and its search child.
package panwire

import (
	_ "embed"
	"strings"
)

//go:embed sources.tsv
var inventory string

type Source struct {
	ID, Feature, ImportLine, ComposeIndex, Default, Fingerprint, Policy, Methods, Origins string
}

func (s Source) Selectable() bool {
	return s.Policy == "anonymous" || s.Policy == "guest_session"
}

func (s Source) Row() string {
	return strings.Join([]string{s.ID, s.Feature, s.ImportLine, s.ComposeIndex, s.Default, s.Fingerprint, s.Policy, s.Methods, s.Origins}, "\t")
}

const Header = "id\tfeature\tmain_line\tcompose_index\tconfig_default\tcode\tpolicy\tmethods\torigins"

// Catalog returns a private copy. Only a complete, reviewed table can build the child.
func Catalog() (string, []Source) {
	lines := strings.Split(strings.TrimSuffix(inventory, "\n"), "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "# ") || lines[1] != Header {
		return "", nil
	}
	rows := make([]Source, 0, len(lines)-2)
	for _, line := range lines[2:] {
		c := strings.Split(line, "\t")
		if len(c) != 9 {
			return "", nil
		}
		rows = append(rows, Source{c[0], c[1], c[2], c[3], c[4], c[5], c[6], c[7], c[8]})
	}
	return strings.TrimPrefix(lines[0], "# "), rows
}
