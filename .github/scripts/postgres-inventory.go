// Read test declarations as data. Never load the candidate module in the planning job.
package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type selector struct {
	Packages        []string
	Run, Skip       string
	IntegrationOnly bool
}
type root struct {
	ID      string `json:"id"`
	Package string `json:"package"`
	Name    string `json:"name"`
}

func main() {
	if err := inventory(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
func inventory() error {
	var policy selector
	var raw []byte
	var err error
	if os.Args[1] == "-" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(os.Args[1])
	}
	if err != nil {
		return err
	}
	if err = json.Unmarshal(raw, &policy); err != nil {
		return err
	}
	include, err := regexp.Compile(policy.Run)
	if err != nil {
		return err
	}
	exclude, err := regexp.Compile(policy.Skip)
	if err != nil {
		return err
	}
	ctx := build.Default
	ctx.BuildTags = []string{"integration"}
	base, err := filepath.Abs(os.Args[2])
	if err != nil {
		return err
	}
	rows := []root{}
	seen := map[string]bool{}
	for _, pkg := range policy.Packages {
		dir := filepath.Join(base, pkg)
		if resolved, err := filepath.EvalSymlinks(dir); err != nil || resolved != dir || !filepath.IsLocal(pkg) {
			return fmt.Errorf("unsafe or missing coverage package %s", pkg)
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, file := range files {
			name := file.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || !strings.HasSuffix(name, "_test.go") {
				continue
			}
			if !file.Type().IsRegular() {
				return fmt.Errorf("unsafe coverage file in %s", pkg)
			}
			ok, err := ctx.MatchFile(dir, name)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if policy.IntegrationOnly {
				ordinary, err := build.Default.MatchFile(dir, name)
				if err != nil {
					return err
				}
				if ordinary {
					continue
				}
			}
			info, err := file.Info()
			if err != nil || info.Size() > 8<<20 {
				return fmt.Errorf("invalid coverage source size in %s", pkg)
			}
			tree, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.SkipObjectResolution)
			if err != nil {
				return fmt.Errorf("invalid Go test source in %s", pkg)
			}
			for _, decl := range tree.Decls {
				f, ok := decl.(*ast.FuncDecl)
				if !ok || f.Recv != nil {
					continue
				}
				test := f.Name.Name
				if include.MatchString(test) && !exclude.MatchString(test) {
					id := pkg + "/" + test
					if seen[id] || !validTest(tree, f) {
						return fmt.Errorf("ambiguous or invalid Go test %s", id)
					}
					seen[id] = true
					rows = append(rows, root{id, pkg, test})
				}
			}
		}
	}
	return json.NewEncoder(os.Stdout).Encode(rows)
}

func validTest(file *ast.File, f *ast.FuncDecl) bool {
	sig := f.Type
	if sig.TypeParams != nil || sig.Results != nil || sig.Params.NumFields() != 1 || f.Body == nil {
		return false
	}
	ptr, ok := sig.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := ptr.X.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "T" {
		return false
	}
	alias, ok := sel.X.(*ast.Ident)
	if !ok || alias.Name == "_" {
		return false
	}
	found := false
	for _, imp := range file.Imports {
		pkg, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return false
		}
		name := filepath.Base(pkg)
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if pkg == "testing" || name == alias.Name {
			if found || pkg != "testing" || name != alias.Name {
				return false
			}
			found = true
		}
	}
	return found
}
