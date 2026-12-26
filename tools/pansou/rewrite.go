package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The upstream module owns each parser and its registration. Replace just
// the search callback, network boundary and the one eager session warmup.
func prepare(dir string, entries []*entry) error {
	var registry bytes.Buffer
	registry.WriteString("package main\nimport (\n")
	for _, e := range entries {
		if !e.Selectable() || e.ImportLine == "-" {
			continue
		}
		fmt.Fprintf(&registry, "_ %q\n", "pansou/plugin/"+e.name)
		files, err := filepath.Glob(filepath.Join(dir, "plugin", e.name, "*.go"))
		if err != nil {
			return err
		}
		var changes adaptations
		for _, file := range files {
			if err := changes.rewrite(file, e); err != nil {
				return fmt.Errorf("%s: %w", e.ID, err)
			}
		}
		if changes.requests == 0 || (e.Policy == "guest_session" && changes.warmups != 1) || (e.Feature == "titles" && changes.titleSearches != 1) {
			return fmt.Errorf("review search adaptation for %s", e.ID)
		}
	}
	registry.WriteString(")\nvar names = map[string]string{\n")
	for _, e := range entries {
		if e.Selectable() {
			fmt.Fprintf(&registry, "%q:%q,\n", e.ID, e.name)
		}
	}
	registry.WriteString("}\n")
	var base adaptations
	if err := base.rewrite(filepath.Join(dir, "plugin", "plugin.go"), nil); err != nil {
		return err
	}
	if base.callbacks != 2 {
		return errors.New("review asynchronous search entry points")
	}
	for _, folder := range []struct{ from, to string }{
		{"_worker", "rksearch"},
		{"_worker/guard", "rksearch/guard"},
		{"../../internal/source/pan/panwire", "internal/panwire"},
	} {
		dest := filepath.Join(dir, folder.to)
		if err := os.MkdirAll(dest, 0700); err != nil {
			return err
		}
		files, err := os.ReadDir(folder.from)
		if err != nil {
			return err
		}
		for _, f := range files {
			if f.IsDir() || (!strings.HasSuffix(f.Name(), ".go") && f.Name() != "sources.tsv") {
				continue
			}
			b, err := os.ReadFile(filepath.Join(folder.from, f.Name()))
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dest, f.Name()), b, 0600); err != nil {
				return err
			}
		}
	}
	return os.WriteFile(filepath.Join(dir, "rksearch", "registry.go"), registry.Bytes(), 0600)
}

func body(src string) *ast.BlockStmt {
	f, err := parser.ParseFile(token.NewFileSet(), "", "package main;func replace(){"+src+"}", 0)
	if err != nil {
		panic(err)
	}
	return f.Decls[0].(*ast.FuncDecl).Body
}

type adaptations struct {
	requests, warmups, titleSearches, callbacks int
}

func (a *adaptations) rewrite(path string, e *entry) error {
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, path, nil, 0)
	if err != nil {
		return errors.New("cannot parse upstream Go file")
	}
	before := *a
	var failed bool
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.ImportSpec:
			switch strval(node.Path) {
			case "os/exec", "syscall", "unsafe", "net/rpc", "C":
				failed = true
			}
		case *ast.FuncDecl:
			if e == nil {
				switch node.Name.Name {
				case "AsyncSearch":
					a.callbacks++
					node.Body = body("return searchFunc(p.GetClient(),keyword,ext)")
				case "AsyncSearchWithResult":
					a.callbacks++
					node.Body = body("hits,err:=searchFunc(p.GetClient(),keyword,ext);return model.PluginSearchResult{Results:hits, IsFinal:true},err")
				}
			} else if e.Feature == "titles" && node.Name.Name == "searchImpl" {
				a.titleSearches++
				node.Body = body(`items,err:=p.fetchSearch(client,nil,keyword)
				if err!=nil{return nil,err}
				var hits []model.SearchResult
				for _,item:=range items{ hits=append(hits,model.SearchResult{Title:item.Title}) }
				return hits,nil`)
			}
		case *ast.BlockStmt:
			if e != nil && e.Policy == "guest_session" {
				node.List = slices.DeleteFunc(node.List, func(stmt ast.Stmt) bool {
					if branch, ok := stmt.(*ast.IfStmt); ok && usesArgs(branch.Cond) {
						a.warmups++
						return true
					}
					return false
				})
			}
		case *ast.CallExpr:
			s, ok := node.Fun.(*ast.SelectorExpr)
			if !ok {
				break
			}
			switch s.Sel.Name {
			case "Do":
				if len(node.Args) == 0 {
					failed = true
					break
				}
				if _, once := node.Args[0].(*ast.FuncLit); once {
					break
				}
				if len(node.Args) == 2 {
					if _, group := node.Args[1].(*ast.FuncLit); group {
						break
					}
				}
				if e == nil || len(node.Args) != 1 {
					failed = true
					break
				}
				node.Fun = &ast.SelectorExpr{X: ast.NewIdent("rkguard"), Sel: ast.NewIdent("Do")}
				node.Args = []ast.Expr{&ast.BasicLit{Kind: token.STRING, Value: strconv.Quote(e.ID)}, s.X, node.Args[0]}
				a.requests++
			case "Dial", "DialContext", "RoundTrip", "Listen", "ListenAndServe", "Post", "PostForm", "Head", "NewDocument":
				failed = true
			case "Get":
				if recv, ok := s.X.(*ast.Ident); ok && (recv.Name == "http" || strings.HasSuffix(strings.ToLower(recv.Name), "client")) {
					failed = true
				}
			}
		}
		return true
	})
	if failed {
		return errors.New("unreviewed upstream I/O")
	}
	if a.warmups != before.warmups {
		for _, decl := range file.Decls {
			if imports, ok := decl.(*ast.GenDecl); ok && imports.Tok == token.IMPORT {
				imports.Specs = slices.DeleteFunc(imports.Specs, func(s ast.Spec) bool {
					return strval(s.(*ast.ImportSpec).Path) == "os"
				})
			}
		}
	}
	if a.requests != before.requests {
		imp := &ast.ImportSpec{Name: ast.NewIdent("rkguard"), Path: &ast.BasicLit{Kind: token.STRING, Value: `"pansou/rksearch/guard"`}}
		file.Decls = append([]ast.Decl{&ast.GenDecl{Tok: token.IMPORT, Specs: []ast.Spec{imp}}}, file.Decls...)
	}
	var out bytes.Buffer
	if err := format.Node(&out, set, file); err != nil {
		return errors.New("cannot format adapted plugin")
	}
	return os.WriteFile(path, out.Bytes(), 0600)
}

func usesArgs(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "Args" {
			found = true
		}
		return true
	})
	return found
}
