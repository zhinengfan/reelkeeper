package setup

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

var ErrInvalid = errors.New("invalid setup fields")
var ErrManaged = errors.New("credential is managed by the deployment")
var ErrIdentity = errors.New("use a new instance ID for a different destination")
var ErrLegacy = errors.New("review and migrate bt entries first")
var ErrRoutes = errors.New("review the affected save rules first")

type document struct {
	root  *yaml.Node
	err   error
	dirty bool
}

func parse(raw []byte) (*document, error) {
	doc := &document{}
	if len(bytes.TrimSpace(raw)) == 0 {
		doc.root = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		return doc, nil
	}
	var file yaml.Node
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	if dec.Decode(&file) != nil || len(file.Content) != 1 || file.Content[0].Kind != yaml.MappingNode || dec.Decode(&yaml.Node{}) != io.EOF {
		return nil, ErrInvalid
	}
	doc.root = file.Content[0]
	return doc, nil
}

func field(node *yaml.Node, name string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i < len(node.Content)-1; i += 2 {
		if node.Content[i].Value == name {
			return node.Content[i+1]
		}
	}
	return nil
}

func value(node *yaml.Node, name string) string {
	if n := field(node, name); n != nil {
		return n.Value
	}
	return ""
}

func (d *document) remove(n *yaml.Node, k string) {
	for i := 0; i < len(n.Content)-1; i += 2 {
		if n.Content[i].Value == k {
			n.Content = slices.Delete(n.Content, i, i+2)
			d.dirty = true
			return
		}
	}
}

func (d *document) set(n *yaml.Node, k string, v any) *yaml.Node {
	var next yaml.Node
	if err := next.Encode(v); err != nil {
		d.err = ErrInvalid
		return &next
	}
	if n == nil || n.Kind != yaml.MappingNode || n.Anchor != "" {
		d.err = ErrInvalid
		return &next
	}
	old := field(n, k)
	if old == nil {
		n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: k}, &next)
		d.dirty = true
		return &next
	}
	if old.Anchor != "" || old.Kind == yaml.AliasNode {
		d.err = ErrInvalid
		return &next
	}
	if old.Kind == yaml.ScalarNode && next.Kind == old.Kind && next.Tag == old.Tag && next.Value == old.Value {
		return old
	}
	next.HeadComment, next.LineComment, next.FootComment = old.HeadComment, old.LineComment, old.FootComment
	*old = next
	d.dirty = true
	return old
}

func (d *document) child(parent *yaml.Node, key string, kind yaml.Kind) *yaml.Node {
	node := field(parent, key)
	if node == nil || node.Tag == "!!null" {
		if kind == yaml.SequenceNode {
			node = d.set(parent, key, []any{})
		} else {
			node = d.set(parent, key, map[string]any{})
		}
		node.Style = 0
	}
	if node.Kind != kind || node.Anchor != "" || node.Kind == yaml.AliasNode {
		d.err = ErrInvalid
		return &yaml.Node{Kind: kind}
	}
	return node
}

func (d *document) section(key string) *yaml.Node { return d.child(d.root, key, yaml.MappingNode) }

func (d *document) instance(group, key, id string) *yaml.Node {
	seq := d.child(d.root, group, yaml.SequenceNode)
	for _, row := range seq.Content {
		if value(row, key) == id {
			return row
		}
	}
	row := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	seq.Content = append(seq.Content, row)
	d.set(row, key, id)
	return row
}

func (d *document) bytes() ([]byte, error) {
	if d.err != nil {
		return nil, d.err
	}
	if len(d.root.Content) > 0 {
		d.root.Style = 0
	}
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(d.root); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func safeText(fields ...string) bool {
	for _, s := range fields {
		if strings.ContainsAny(s, "\x00\r\n") || strings.Contains(s, "${") || strings.TrimSpace(s) != s || len(s) > 2048 {
			return false
		}
	}
	return true
}
