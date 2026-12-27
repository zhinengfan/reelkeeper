package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"

	"github.com/spf13/cobra"
)

func hasChineseText(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool {
		return unicode.Is(unicode.Han, r) || strings.ContainsRune("：，。！？、；（）", r)
	}) >= 0
}

func TestCommandHelpEnglish(t *testing.T) {
	root := newRootCmd()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	var visit func(*cobra.Command)
	visit = func(cmd *cobra.Command) {
		args := strings.Fields(cmd.CommandPath())[1:]
		out, diag, err := runRoot(t, append(args, "--help")...)
		if err != nil || diag != "" || !strings.Contains(out, "Usage:") || hasChineseText(out) {
			t.Errorf("%s --help: %v %s\n%s", cmd.CommandPath(), err, diag, out)
		}
		if f := cmd.Flags().Lookup("verbose"); f != nil && (f.Shorthand != "v" || f.Value.Type() != "bool" || f.DefValue != "false") {
			t.Errorf("%s: expected -v, --verbose with default false", cmd.CommandPath())
		}
		for _, child := range cmd.Commands() {
			visit(child)
		}
	}
	visit(root)
}

// These declarations hold search vocabulary, filenames and schema text.
// User data flows through variables. Only source literals are checked.
var dataDeclarations = map[string][]string{
	"internal/config/schema.go":           {"DefaultPlaybackQualityKeywords"},
	"internal/discover/cms.go":            {"inferCMSMediaType"},
	"internal/discover/douban.go":         {"DoubanDefaultTag", "DoubanOriginFromTag"},
	"internal/discover/mikan.go":          {"mikanChineseNumeral", "mikanLeadingBracketIsGroup", "mikanNormalizeSeasons", "mikanOrigin", "mikanSeasonSuffix", "mikanTrimTitleEdges", "mikanUsableTitle"},
	"internal/download/pack/identify.go":  {"episodeNumber", "episodeJoin", "endpoint"},
	"internal/libraryfile/libraryfile.go": {"SafeName"},
	"internal/match/normalize.go":         {"chineseSeason"},
	"internal/play/lineup.go":             {"chineseSeason", "searchQueries"},
	"internal/select/region.go":           {"areaPatterns", "originAreas"},
	"internal/select/rules.go":            {"DefaultTypeWhitelist", "DefaultTypeBlacklist", "DefaultPanNoise"},
	"internal/source/cms/lines.go":        {"fallbackLineName"},
	"internal/source/bt/candidate.go":     {"noiseMarkers"},
	"internal/source/bt/media.go":         {"sampleMarkers", "sanitizeMediaName"},
	"internal/source/bt/release_facts.go": {"trimReleaseSeparators"},
	"internal/source/pan/download.go":     {"sanitizeMediaName"},
	"internal/source/drive/quark.go":      {"quarkAuthMarkers"},
	"internal/store/schema.go":            {"schemaStatements"},
}

func TestEnglishMessages(t *testing.T) {
	for _, root := range []string{"cmd/rk", "internal"} {
		err := filepath.WalkDir(filepath.Join("../..", root), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				return err
			}
			file := strings.TrimPrefix(filepath.ToSlash(path), "../../")
			ast.Inspect(f, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.FuncDecl:
					return !slices.Contains(dataDeclarations[file], n.Name.Name)
				case *ast.ValueSpec:
					return !slices.Contains(dataDeclarations[file], n.Names[0].Name)
				case *ast.CallExpr:
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
						if id, ok := sel.X.(*ast.Ident); ok && id.Name == "regexp" && sel.Sel.Name == "MustCompile" {
							return false
						}
					}
				case *ast.KeyValueExpr:
					if key, ok := n.Key.(*ast.Ident); ok && file == "internal/select/rules.go" && key.Name == "Match" {
						return false
					}
				case *ast.BasicLit:
					if n.Kind != token.STRING && (n.Kind != token.CHAR || !strings.HasPrefix(file, "cmd/rk/")) {
						return true
					}
					s, err := strconv.Unquote(n.Value)
					if err != nil {
						t.Fatal(err)
					}
					if hasChineseText(s) && !matchingTerm(file, s) {
						t.Errorf("%s: %q", fset.Position(n.Pos()), s)
					}
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func matchingTerm(file, s string) bool {
	switch file {
	case "internal/select/engine.go":
		return s == "完结"
	case "internal/fntv/fntv.go":
		return slices.Contains([]string{"登录已过期", "未登录", "认证失败", "鉴权失败"}, s)
	case "internal/play/lineup.go":
		return slices.Contains([]string{"剧", "综艺", "电影", "影片", "正片", "高清", "完整版", "国语", "中字"}, s)
	}
	return false
}
