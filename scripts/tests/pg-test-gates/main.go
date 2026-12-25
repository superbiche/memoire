// SPDX-License-Identifier: MIT
// Copyright (C) 2026 Michel Tomas

// Command pg-test-gates lists the Go tests under a tree that `make test-pg`
// would leave out while its job stays green: a test file that the lane's build
// context excludes, and code that reads a PostgreSQL variable the lane does not
// set. A helper in an ordinary file can gate a test as well as a test file can,
// so every file counts; -allow names the reads that belong to a command.
// test-lanes-test.sh runs it. It parses and type-checks one package at a time,
// without its imports: no build of the tree, no server.
//
//	go run ./scripts/tests/pg-test-gates/main.go -tags sqlite_fts5 \
//	  -var <lane variable> -allow <file>:<variable> services/api
//
// It exits 1 when it lists something, 2 when it cannot judge.
package main

import (
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var pgVar = regexp.MustCompile(`PG|POSTGRES|DATABASE_URL`)

func main() {
	tags := flag.String("tags", "", "build tags of the lane, comma-separated")
	laneVar := flag.String("var", "", "the one PostgreSQL variable the lane sets")
	allow := map[string]bool{} // "file:variable" -> seen
	flag.Func("allow", "a read that gates no test, as file:variable (repeatable)", func(v string) error {
		allow[v] = false
		return nil
	})
	flag.Parse()
	if flag.NArg() != 1 || *laneVar == "" {
		fmt.Fprintln(os.Stderr, "usage: pg-test-gates -tags <tags> -var <name> [-allow <file>:<name>]... <dir>")
		os.Exit(2)
	}
	found, err := scan(flag.Arg(0), strings.FieldsFunc(*tags, func(r rune) bool { return r == ',' || r == ' ' }), *laneVar, allow)
	if err != nil {
		fmt.Fprintln(os.Stderr, "pg-test-gates:", err)
		os.Exit(2)
	}
	for _, f := range found {
		fmt.Println(f)
	}
	if len(found) > 0 {
		os.Exit(1)
	}
}

// pkg is what the type checker takes as one package: a directory holds up to
// two, the package with its own tests and the external _test package.
type pkg struct{ dir, name string }

func scan(root string, tags []string, laneVar string, allow map[string]bool) ([]string, error) {
	// The lane's context is the CI runner's, whatever host runs this check.
	lane := build.Default
	lane.GOOS, lane.GOARCH, lane.CgoEnabled, lane.BuildTags = "linux", "amd64", true, tags

	var found []string
	fset := token.NewFileSet()
	pkgs := map[pkg][]*ast.File{}
	tests := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			// The go command does not look for packages in these either.
			if path != root && (name == "testdata" || name == "node_modules" || name[0] == '.' || name[0] == '_') {
				return filepath.SkipDir
			}
			return nil
		}
		dir := filepath.Dir(path)
		if name == "go.mod" && dir != filepath.Clean(root) {
			found = append(found, path+": a nested module, which the lane's ./... does not enter")
		}
		if !strings.HasSuffix(name, ".go") || name[0] == '.' || name[0] == '_' {
			return nil
		}
		isTest := strings.HasSuffix(name, "_test.go")
		if isTest {
			tests++
		}
		match, err := lane.MatchFile(dir, name)
		if err != nil {
			return err
		}
		if !match {
			if isTest {
				found = append(found, path+": the lane's build context excludes this file")
			}
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		key := pkg{dir, file.Name.Name}
		pkgs[key] = append(pkgs[key], file)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if tests == 0 {
		return nil, fmt.Errorf("no test file under %s", root)
	}

	for key, files := range pkgs {
		info := constants(fset, key, files)
		for _, file := range files {
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 1 || !readsEnv(call.Fun) {
					return true
				}
				val := info.Types[call.Args[0]].Value
				if val == nil || val.Kind() != constant.String {
					return true
				}
				v := constant.StringVal(val)
				if v == laneVar || !pgVar.MatchString(v) {
					return true
				}
				pos := fset.Position(call.Pos())
				read := filepath.ToSlash(pos.Filename) + ":" + v
				if _, ok := allow[read]; ok {
					allow[read] = true
					return true
				}
				found = append(found, fmt.Sprintf("%s:%d: reads %s, the lane sets only %s", pos.Filename, pos.Line, v, laneVar))
				return true
			})
		}
	}
	for read, seen := range allow {
		if !seen {
			found = append(found, "-allow "+read+": no such read, drop it")
		}
	}
	slices.Sort(found)
	return found, nil
}

func readsEnv(fun ast.Expr) bool {
	var name string
	switch f := ast.Unparen(fun).(type) {
	case *ast.SelectorExpr:
		name = f.Sel.Name
	case *ast.Ident: // dot import
		name = f.Name
	}
	return name == "Getenv" || name == "LookupEnv"
}

// constants evaluates the constant expressions of one package with the type
// checker, which applies Go's own scope rules: a local constant hides an outer
// one from its declaration to the end of its block, and nowhere else. Imports
// are not loaded, so errors are expected and what depends on them has no value.
func constants(fset *token.FileSet, key pkg, files []*ast.File) *types.Info {
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}}
	conf := types.Config{Importer: noImports{}, FakeImportC: true, Error: func(error) {}}
	_, _ = conf.Check(key.dir, fset, files, info)
	return info
}

type noImports struct{}

func (noImports) Import(string) (*types.Package, error) {
	return nil, errors.New("imports are not loaded")
}
