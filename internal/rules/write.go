package rules

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/zhinengfan/reelkeeper/internal/config"
)

// correctionsHeader is used when corrections.yaml has to be created.
const correctionsHeader = "# Title corrections override TMDB searches.\n" +
	"corrections:\n"

// AppendCorrectionFile validates c and appends it to the corrections document
// at path, preserving the existing text (comments and all) and keeping the
// file valid, human-readable YAML with a two-space sequence indent.
//
// Re-appending an identical rule is a no-op; the same pattern pointing at a
// different TMDB ID is an error, because LookupCorrection relies on patterns
// being unique and first-match-wins.
//
// It takes the same short critical section as `rk rules apply` / `rk rules
// rollback` (lock.go), and the read-modify-write happens inside it: this is the
// writer behind `rk rules add` and `rk match confirm`, so an append can never
// interleave with a document replacement and lose the other's change.
func AppendCorrectionFile(path string, c Correction) error {
	if err := normalizeCorrection(&c); err != nil {
		return err
	}
	return withLock(filepath.Dir(path), func(*Lock) error {
		return appendCorrectionFileLocked(path, c)
	})
}

// appendCorrectionFileLocked is AppendCorrectionFile's body; callers must hold
// the config directory's lock.
func appendCorrectionFileLocked(path string, c Correction) error {
	raw, err := config.ReadDocument(path)
	existed := err == nil
	if errors.Is(err, fs.ErrNotExist) {
		raw = []byte(correctionsHeader)
	} else if err != nil {
		return fmt.Errorf("read corrections %q: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = []byte(correctionsHeader)
	}

	var doc CorrectionsDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse corrections %q: %w", path, err)
	}
	for _, existing := range doc.Corrections {
		if existing.Pattern != c.Pattern {
			continue
		}
		if existing.TMDBID == c.TMDBID && existing.Year == c.Year && existing.EffectiveMediaType() == c.MediaType {
			return nil // Already recorded; confirm may be re-run safely.
		}
		return fmt.Errorf("duplicate correction pattern %q (existing %s/%d, year %d)", c.Pattern, existing.EffectiveMediaType(), existing.TMDBID, existing.Year)
	}

	item, err := marshalCorrectionItem(c)
	if err != nil {
		return fmt.Errorf("marshal correction %q: %w", c.Pattern, err)
	}

	body := string(raw)
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	// "corrections: []" / "corrections: null" are valid empty documents but a
	// block item cannot follow them. Rewrite the header line into block form
	// before appending; comments on that line are preserved.
	body = emptyCorrectionsLine.ReplaceAllStringFunc(body, func(line string) string {
		match := emptyCorrectionsLine.FindStringSubmatch(line)
		if len(match) > 1 && strings.TrimSpace(match[1]) != "" {
			return "corrections: " + match[1]
		}
		return "corrections:"
	})
	if !hasCorrectionsKey(body) {
		body += correctionsHeader
	}
	body += item

	// Verify before touching the real file: a malformed append would make
	// every later match fail to load.
	want := append(doc.Corrections, c)
	if !hasCorrections(body, want) {
		body, err = appendToYAMLSequence(raw, c)
		if err != nil {
			return fmt.Errorf("append to corrections: %w", err)
		}
		if !hasCorrections(body, want) {
			return errors.New("appended YAML does not contain the expected corrections")
		}
	}

	mode, err := existingMode(path)
	if err != nil {
		return err
	}
	if err := writeFileAtomicFor(path, []byte(body), mode, existed); err != nil {
		return fmt.Errorf("write corrections %q: %w", path, err)
	}
	return nil
}

func hasCorrections(body string, want []Correction) bool {
	var check CorrectionsDoc
	return yaml.Unmarshal([]byte(body), &check) == nil && slices.Equal(check.Corrections, want)
}

// Flow sequences and hand-indented lists cannot take a two-space item at EOF.
// Edit their YAML nodes to retain keys, order, quoting and comments.
func appendToYAMLSequence(raw []byte, c Correction) (string, error) {
	var doc yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	if err := decoder.Decode(&doc); err != nil {
		return "", err
	}
	if err := decoder.Decode(new(yaml.Node)); err != io.EOF {
		return "", errors.New("expected a single YAML document")
	}
	root := doc.Content[0]
	var seq *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "corrections" {
			seq = root.Content[i+1]
			break
		}
	}
	if seq == nil || seq.Kind != yaml.SequenceNode {
		return "", errors.New("expected a corrections sequence")
	}
	var item yaml.Node
	if err := item.Encode(c); err != nil {
		return "", err
	}
	seq.Content = append(seq.Content, &item)
	return encodeCorrectionYAML(&doc)
}

// normalizeCorrection applies defaults and rejects invalid corrections.
func normalizeCorrection(c *Correction) error {
	if strings.TrimSpace(c.Pattern) == "" {
		return errors.New("correction pattern is empty")
	}
	if _, err := regexp.Compile(c.Pattern); err != nil {
		return fmt.Errorf("compile pattern %q: %w", c.Pattern, err)
	}
	if c.TMDBID <= 0 {
		return fmt.Errorf("tmdb_id must be > 0, got %d", c.TMDBID)
	}
	if c.MediaType == "" {
		c.MediaType = MediaTypeTV
	}
	if c.MediaType != MediaTypeTV && c.MediaType != MediaTypeMovie {
		return fmt.Errorf("media_type %q must be tv or movie", c.MediaType)
	}
	if c.AddedBy == "" {
		c.AddedBy = AddedByHuman
	}
	if c.AddedBy != AddedByAI && c.AddedBy != AddedByHuman {
		return fmt.Errorf("added_by %q must be ai or human", c.AddedBy)
	}
	if c.AddedAt == "" {
		c.AddedAt = Today()
	}
	return nil
}

// marshalCorrectionItem renders exactly one sequence item (without the
// top-level "corrections:" line), indented by two spaces.
func marshalCorrectionItem(c Correction) (string, error) {
	doc := CorrectionsDoc{Corrections: []Correction{c}}
	body, err := encodeCorrectionYAML(&doc)
	if err != nil {
		return "", err
	}
	_, item, found := strings.Cut(body, "\n")
	if !found || item == "" {
		return "", fmt.Errorf("unexpected YAML encoding: %q", body)
	}
	return item, nil
}

func encodeCorrectionYAML(doc any) (string, error) {
	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(doc); err != nil {
		return "", err
	}
	if err := encoder.Close(); err != nil {
		return "", err
	}

	return buf.String(), nil
}

// emptyCorrectionsLine matches a top-level corrections key with an empty
// flow/null value, optionally followed by a comment.
var emptyCorrectionsLine = regexp.MustCompile(`(?m)^corrections:[ \t]*(?:\[[ \t]*\]|null|~)?[ \t]*(#.*)?$`)

// hasCorrectionsKey reports whether the document already has a top-level
// corrections sequence.
func hasCorrectionsKey(body string) bool {
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "corrections:") {
			return true
		}
	}
	return false
}

// LoadCorrectionsFile reads and validates one corrections document. It is the
// read-side counterpart of AppendCorrectionFile used by `rk rules validate`.
func LoadCorrectionsFile(path string) (*CorrectionsDoc, error) {
	raw, err := config.ReadDocument(path)
	if err != nil {
		return nil, err
	}
	var doc CorrectionsDoc
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse YAML: %w", err)
	}
	return &doc, nil
}
