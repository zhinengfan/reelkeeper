package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/zhinengfan/reelkeeper/internal/source/pan/panwire"
	"gopkg.in/yaml.v3"
)

type entry struct {
	panwire.Source
	name    string
	origins map[string]bool
	post    bool
}

func digest(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))[:16]
}

var sourceName = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type inventory map[string]*entry

func (byID inventory) add(kind, name string) (*entry, error) {
	name = strings.TrimSpace(name)
	if !sourceName.MatchString(name) {
		return nil, errors.New("invalid upstream source name")
	}
	id := kind + ":" + digest(kind+":"+strings.ToLower(name))
	if e := byID[id]; e != nil {
		if name != e.name {
			return nil, fmt.Errorf("conflicting source %s", id)
		}
		return e, nil
	}
	e := &entry{name: name, Source: panwire.Source{ID: id, Feature: "search", ImportLine: "-", ComposeIndex: "-", Default: "no", Policy: "unreviewed", Methods: "-", Origins: "-", Fingerprint: "-"}}
	byID[id] = e
	return e, nil
}

func (byID inventory) imports(dir string) error {
	files := token.NewFileSet()
	main, err := parser.ParseFile(files, filepath.Join(dir, "main.go"), nil, parser.ImportsOnly)
	if err != nil {
		return errors.New("cannot read upstream imports")
	}
	for _, imp := range main.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		name, ok := strings.CutPrefix(path, "pansou/plugin/")
		if !ok {
			continue
		}
		if imp.Name == nil || imp.Name.Name != "_" {
			return errors.New("unexpected plugin import")
		}
		e, err := byID.add("plugin", name)
		if err != nil {
			return err
		}
		if e.ImportLine != "-" {
			return fmt.Errorf("duplicate import %s", e.ID)
		}
		e.ImportLine = strconv.Itoa(files.Position(imp.Pos()).Line)
	}
	return nil
}

func (byID inventory) deployment(dir string) error {
	var compose struct {
		Services struct {
			PanSou struct {
				Environment []string `yaml:"environment"`
			} `yaml:"pansou"`
		} `yaml:"services"`
	}
	y, err := os.ReadFile(filepath.Join(dir, "docker-compose.yml"))
	if err != nil || yaml.Unmarshal(y, &compose) != nil {
		return errors.New("cannot read Compose settings")
	}
	lists := map[string]string{"ENABLED_PLUGINS": "plugin", "CHANNELS": "tg"}
	seen := map[string]bool{}
	for _, item := range compose.Services.PanSou.Environment {
		key, value, _ := strings.Cut(item, "=")
		kind, ok := lists[key]
		if !ok {
			continue
		}
		if seen[key] {
			return errors.New("ambiguous Compose list")
		}
		seen[key] = true
		if value == "" {
			continue
		}
		for i, name := range strings.Split(value, ",") {
			e, err := byID.add(kind, name)
			if err != nil {
				return err
			}
			if e.ComposeIndex != "-" {
				return fmt.Errorf("duplicate Compose source %s", e.ID)
			}
			e.ComposeIndex = strconv.Itoa(i + 1)
		}
	}
	if len(seen) != len(lists) {
		return errors.New("missing upstream Compose lists")
	}
	return nil
}

func (byID inventory) defaults(dir string) error {
	cfg, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, "config/config.go"), nil, 0)
	if err != nil {
		return errors.New("cannot read config defaults")
	}
	getters := map[string]string{"getEnabledPlugins": "plugin", "getDefaultChannels": "tg"}
	for _, decl := range cfg.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		kind, ok := getters[fn.Name.Name]
		if !ok {
			continue
		}
		delete(getters, fn.Name.Name)
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			ret, ok := n.(*ast.ReturnStmt)
			if !ok || err != nil {
				return err == nil
			}
			var names []string
			names, err = literalDefaults(ret)
			for _, name := range names {
				var e *entry
				e, err = byID.add(kind, name)
				if err != nil {
					return false
				}
				e.Default = "yes"
			}
			return false
		})
		if err != nil {
			return err
		}
	}
	if len(getters) != 0 {
		return errors.New("missing config default getters")
	}
	return nil
}

func literalDefaults(ret *ast.ReturnStmt) ([]string, error) {
	if len(ret.Results) == 1 {
		switch v := ret.Results[0].(type) {
		case *ast.Ident:
			if v.Name == "nil" || v.Name == "result" {
				return nil, nil
			}
		case *ast.CallExpr:
			if f, ok := v.Fun.(*ast.SelectorExpr); ok && f.Sel.Name == "Split" {
				if len(v.Args) == 2 {
					if env, ok := v.Args[0].(*ast.Ident); ok && env.Name == "channelsEnv" {
						return nil, nil
					}
				}
			}
		case *ast.CompositeLit:
			var names []string
			for _, item := range v.Elts {
				names = append(names, strval(item))
			}
			return names, nil
		}
	}
	return nil, errors.New("changed default expression requires review")
}

func discover(dir string) ([]*entry, error) {
	byID := inventory{}
	for _, read := range []func(string) error{byID.imports, byID.deployment, byID.defaults} {
		if err := read(dir); err != nil {
			return nil, err
		}
	}
	tg, err := inspect(dir, "util")
	if err != nil || len(tg.origins) != 1 {
		return nil, errors.New("review channel endpoint")
	}
	entries := make([]*entry, 0, len(byID))
	for _, e := range byID {
		if e.ImportLine != "-" {
			scan, err := inspect(dir, filepath.Join("plugin", e.name))
			if err != nil || scan.registration != 1 || scan.pluginName != e.name {
				return nil, fmt.Errorf("unrecognized registration %s", e.ID)
			}
			e.origins = scan.origins
			e.post = scan.post
			e.Fingerprint = scan.fingerprint
		} else if strings.HasPrefix(e.ID, "tg:") {
			e.origins = tg.origins
			e.Fingerprint = tg.fingerprint
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, nil
}

type scan struct {
	registration int
	pluginName   string
	fingerprint  string
	origins      map[string]bool
	post         bool
}

func strval(expr ast.Expr) string {
	if lit, ok := expr.(*ast.BasicLit); ok && lit.Kind == token.STRING {
		s, _ := strconv.Unquote(lit.Value)
		return s
	}
	return ""
}

func inspect(dir, subdir string) (scan, error) {
	data := scan{origins: map[string]bool{}}
	hash := sha256.New()
	paths, err := filepath.Glob(filepath.Join(dir, subdir, "*.go"))
	if err != nil {
		return scan{}, err
	}
	files := token.NewFileSet()
	values := map[string]string{}
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			return scan{}, err
		}
		hash.Write(b)
		f, err := parser.ParseFile(files, path, b, 0)
		if err != nil {
			return scan{}, err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.FuncDecl:
				return subdir != "util" || node.Name.Name == "BuildSearchURL"
			case *ast.ValueSpec:
				if len(node.Values) == 1 && len(node.Names) == 1 {
					values[node.Names[0].Name] = strval(node.Values[0])
				}
			case *ast.SelectorExpr:
				if node.Sel.Name == "MethodPost" {
					data.post = true
				}
			case *ast.BasicLit:
				s := strval(node)
				if s == "POST" {
					data.post = true
				}
				if !strings.HasPrefix(s, "https://") && !strings.HasPrefix(s, "http://") {
					break
				}
				u, err := url.Parse(strings.SplitN(s, "%", 2)[0])
				if err != nil || u.User != nil || u.Hostname() == "" {
					break
				}
				origin := u.Scheme + "://" + strings.ToLower(u.Host)
				data.origins[digest(origin)] = true
			case *ast.CallExpr:
				f, ok := node.Fun.(*ast.SelectorExpr)
				if !ok {
					break
				}
				switch f.Sel.Name {
				case "RegisterGlobalPlugin":
					data.registration++
				case "NewBaseAsyncPlugin", "NewBaseAsyncPluginWithFilter":
					if len(node.Args) == 0 {
						return false
					}
					data.pluginName = strval(node.Args[0])
					if ref, ok := node.Args[0].(*ast.Ident); ok {
						data.pluginName = values[ref.Name]
					}
				}
			}
			return true
		})
	}
	data.fingerprint = fmt.Sprintf("%x", hash.Sum(nil))[:16]
	return data, nil
}

func audit(commit string, entries []*entry, previous string, rows []panwire.Source, out io.Writer) error {
	review := make(map[string]panwire.Source)
	for _, row := range rows {
		if _, ok := review[row.ID]; ok {
			return fmt.Errorf("duplicate review %s", row.ID)
		}
		review[row.ID] = row
	}
	var proposed bytes.Buffer
	fmt.Fprintf(&proposed, "# %s\n%s\n", commit, panwire.Header)
	changed := previous != commit
	for _, e := range entries {
		old, ok := review[e.ID]
		delete(review, e.ID)
		e.Policy, e.Feature, e.Methods, e.Origins = "unreviewed", "search", "-", "-"
		if ok && old.Fingerprint == e.Fingerprint && previous == commit {
			e.Policy, e.Feature, e.Methods, e.Origins = old.Policy, old.Feature, old.Methods, old.Origins
		} else {
			var origins []string
			for k := range e.origins {
				origins = append(origins, k)
			}
			sort.Strings(origins)
			if len(origins) > 0 {
				e.Origins = strings.Join(origins, ",")
			}
		}
		if !ok || old != e.Source || !validPolicy(e) {
			fmt.Fprintln(os.Stderr, "review", e.ID)
			changed = true
		}
		fmt.Fprintln(&proposed, e.Row())
	}
	for id := range review {
		fmt.Fprintln(os.Stderr, "removed", id)
		changed = true
	}
	if _, err := io.Copy(out, &proposed); err != nil {
		return err
	}
	if changed {
		return errors.New("PanSou inventory differs or lacks review")
	}
	return nil
}

func validPolicy(e *entry) bool {
	if !e.Selectable() {
		switch e.Policy {
		case "login", "challenge", "access_check", "no_registration", "protected_links", "duplicate":
			return e.Origins == "-" && e.Methods == "-" && e.Feature == "search"
		}
		return false
	}
	if e.Feature != "search" && e.Feature != "titles" && e.Feature != "direct" && e.Feature != "magnet" {
		return false
	}
	if strings.HasPrefix(e.ID, "plugin:") && e.ImportLine == "-" {
		return false
	}
	if e.Methods != "get" && !(e.Methods == "get+post" && e.post && (e.Feature == "search" || e.Feature == "magnet")) {
		return false
	}
	for _, key := range strings.Split(e.Origins, ",") {
		if _, ok := e.origins[key]; !ok {
			return false
		}
	}
	return true
}
