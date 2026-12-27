package scripts

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestModuleContract(t *testing.T) {
	data, err := exec.Command("go", "mod", "edit", "-json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var mod struct {
		Go      string
		Require []struct {
			Path, Version string
			Indirect      bool
		}
		Replace []json.RawMessage
	}
	if err := json.Unmarshal(data, &mod); err != nil {
		t.Fatal(err)
	}
	if mod.Go != "1.25.0" || len(mod.Replace) > 0 {
		t.Errorf("expected Go 1.25.0 and no module replacements")
	}
	pinned := map[string]string{
		"modernc.org/sqlite": "v1.59.0",
		"golang.org/x/sys":   "v0.47.0",
		"modernc.org/libc":   "v1.75.7",
	}
	for _, r := range mod.Require {
		if r.Indirect {
			continue
		}
		if version, ok := pinned[r.Path]; ok {
			if r.Version != version {
				t.Errorf("expected direct %s %s, got %s", r.Path, version, r.Version)
			}
			delete(pinned, r.Path)
			continue
		}
		if r.Path != "github.com/spf13/cobra" && r.Path != "gopkg.in/yaml.v3" {
			t.Errorf("review new direct dependency %q", r.Path)
		}
	}
	for path, version := range pinned {
		t.Errorf("expected direct %s %s", path, version)
	}
}

// Check literal SQL, including multiline statements and constant concatenation.
var (
	titleUpdate     = regexp.MustCompile(`\b(?:update(?: or \w+)? (?:main\.)?title(?: as \w+)? set |insert into (?:main\.)?title\b[^;]*?do update set )([^;]*)`)
	stateAssignment = regexp.MustCompile(`(?:^|,) *(?:state|\([^)]*\bstate\b[^)]*\)) *=`)
	titleReplace    = regexp.MustCompile(`\b(?:insert or )?replace into (?:main\.)?title\b`)
	sqlQuotes       = strings.NewReplacer("`", "", "\"", "", "[", "", "]", "")
)

func changesTitleState(sql string) bool {
	sql = strings.ToLower(strings.Join(strings.Fields(sqlQuotes.Replace(sql)), " "))
	if titleReplace.MatchString(sql) {
		return true
	}
	for _, m := range titleUpdate.FindAllStringSubmatch(sql, -1) {
		assignments, _, _ := strings.Cut(m[1], " where ")
		if stateAssignment.MatchString(assignments) {
			return true
		}
	}
	return false
}

func sqlText(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.BasicLit:
		if x.Kind == token.STRING {
			s, _ := strconv.Unquote(x.Value)
			return s
		}
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			return sqlText(x.X) + sqlText(x.Y)
		}
	case *ast.ParenExpr:
		return sqlText(x.X)
	}
	return ""
}

func TestTitleStateWriter(t *testing.T) {
	files := token.NewFileSet()
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir("../"+dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(files, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, decl := range f.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && filepath.ToSlash(path) == "../internal/store/title.go" && fn.Name.Name == "transitionTitleWithEvent" {
					continue
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch x := n.(type) {
					case ast.Expr:
						if sql := sqlText(x); sql != "" && changesTitleState(sql) {
							t.Errorf("%s: use Store.TransitionTitle", files.Position(n.Pos()))
							return false
						}
					}
					return true
				})
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestTitleSQL(t *testing.T) {
	for sql, want := range map[string]bool{
		"UPDATE title\nSET updated_at=?, state = ?":                              true,
		"UPDATE \"title\" SET [state]=?":                                         true,
		"INSERT INTO title (...) VALUES (...) ON CONFLICT DO UPDATE SET state=?": true,
		"INSERT OR REPLACE INTO title VALUES (?)":                                true,
		"UPDATE title SET updated_at=? WHERE state=?":                            false,
		"UPDATE title SET (updated_at, state) = (?, ?)":                          true,
		"UPDATE episode SET state=?":                                             false,
		"UPDATE title SET tmdb_id=? WHERE tmdb_id=?":                             false,
		"INSERT INTO title (state) VALUES (?)":                                   false,
	} {
		if changesTitleState(sql) != want {
			t.Errorf("misclassified %s", sql)
		}
	}
}
