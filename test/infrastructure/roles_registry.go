/*
Copyright 2026 Jordi Gil.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package infrastructure

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Production surfaces a tool can be registered on.
const (
	surfaceAgent = "agent" // AF's LLM agent (ADK / chat A2A path)
	surfaceMCP   = "mcp"   // raw MCP bridge (also proxied by Console)
)

// toolNameShape matches the authorizable tool names registered by the
// production registries: kubernaut_*, kubectl_*, and the unprefixed
// list_clusters fleet-discovery tool.
var toolNameShape = regexp.MustCompile(`^(kubernaut_[a-z0-9_]+|kubectl_[a-z0-9_]+|list_clusters)$`)

// goLiteralValue decodes a Go string literal to its value: interpreted
// literals (with escapes) via strconv.Unquote, raw literals by stripping
// backticks. Returns ok=false for literals that fail to decode.
func goLiteralValue(lit *ast.BasicLit) (string, bool) {
	if lit.Kind != token.STRING {
		return "", false
	}
	if strings.HasPrefix(lit.Value, "`") {
		return strings.Trim(lit.Value, "`"), true
	}
	value, err := strconv.Unquote(lit.Value)
	if err != nil {
		return "", false
	}
	return value, true
}

// ProductionAuthorizableTools scans the production tool registries and
// returns, per tool name (the kubernaut.ai/tools resourceName a
// SubjectAccessReview checks), the surfaces it is registered on. This is
// the ground truth for the user-facing roles documentation: the doc is
// generated from the production source, not from test fixtures.
//
// Sources scanned (AST, comment- and test-immune, mirroring the
// test/shared/tlscontract source-guard pattern):
//   - pkg/apifrontend/tools/*.go non-test sources: functiontool Config
//     Name literals (the ADK agent surface)
//   - pkg/apifrontend/handler/mcp_bridge.go: registration literals
//     (registerTool / shouldRegister / mcp.AddTool Name fields -- the raw
//     MCP bridge surface)
func ProductionAuthorizableTools(repoRoot string) (map[string][]string, error) {
	surfaces := make(map[string]map[string]bool)

	add := func(name, surface string) {
		if !toolNameShape.MatchString(name) {
			return
		}
		if surfaces[name] == nil {
			surfaces[name] = make(map[string]bool, 2)
		}
		surfaces[name][surface] = true
	}

	toolsDir := filepath.Join(repoRoot, "pkg", "apifrontend", "tools")
	if err := scanGoFiles(toolsDir, func(file *ast.File, _ *token.FileSet, path string) error {
		ast.Inspect(file, func(n ast.Node) bool {
			kv, ok := n.(*ast.KeyValueExpr)
			if !ok {
				return true
			}
			key, ok := kv.Key.(*ast.Ident)
			if !ok || key.Name != "Name" {
				return true
			}
			lit, ok := kv.Value.(*ast.BasicLit)
			if !ok {
				return true
			}
			value, ok := goLiteralValue(lit)
			if !ok {
				return true
			}
			add(value, surfaceAgent)
			return true
		})
		return nil
	}); err != nil {
		return nil, fmt.Errorf("failed to scan production tool constructors: %w", err)
	}

	bridge := filepath.Join(repoRoot, "pkg", "apifrontend", "handler", "mcp_bridge.go")
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, bridge, nil, 0)
	if err != nil {
		return nil, fmt.Errorf("failed to parse mcp_bridge.go: %w", err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "shouldRegister" && len(call.Args) > 0 {
			if lit, ok := call.Args[0].(*ast.BasicLit); ok {
				if value, ok := goLiteralValue(lit); ok {
					add(value, surfaceMCP)
				}
			}
		}
		if fn, ok := call.Fun.(*ast.Ident); ok && fn.Name == "registerTool" && len(call.Args) >= 4 {
			if lit, ok := call.Args[3].(*ast.BasicLit); ok {
				if value, ok := goLiteralValue(lit); ok {
					add(value, surfaceMCP)
				}
			}
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "AddTool" && len(call.Args) > 0 {
			// mcp.AddTool(srv, &mcp.Tool{Name: "...", ...}, ...)
			if unary, ok := call.Args[1].(*ast.UnaryExpr); ok {
				if comp, ok := unary.X.(*ast.CompositeLit); ok {
					for _, elt := range comp.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							continue
						}
						key, ok := kv.Key.(*ast.Ident)
						if !ok || key.Name != "Name" {
							continue
						}
						if lit, ok := kv.Value.(*ast.BasicLit); ok {
							if value, ok := goLiteralValue(lit); ok {
								add(value, surfaceMCP)
							}
						}
					}
				}
			}
		}
		return true
	})

	result := make(map[string][]string, len(surfaces))
	for name, set := range surfaces {
		list := make([]string, 0, len(set))
		for surface := range set {
			list = append(list, surface)
		}
		sort.Strings(list)
		result[name] = list
	}
	return result, nil
}

// scanGoFiles walks dir (non-test .go files only) and invokes visit on
// each parsed file; a non-nil error from visit aborts the walk.
func scanGoFiles(dir string, visit func(*ast.File, *token.FileSet, string) error) error {
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return fmt.Errorf("failed to parse %s: %w", path, err)
		}
		return visit(file, fset, path)
	})
	if err != nil {
		return fmt.Errorf("failed to walk %s: %w", dir, err)
	}
	return nil
}
