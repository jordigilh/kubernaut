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

package rbacdocs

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
	// surfaceConsoleRead is the console read adapters (workflowread,
	// executionread, policyread, remediationcase, clusterread,
	// sessiontranscript, auditlifecycle — DD-TEST-023): console routes
	// whose authorization is a kubernaut.ai/tools capability SAR,
	// granted to personas like any other capability.
	surfaceConsoleRead = "console-read"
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
//   - pkg/apifrontend/{workflowread,executionread,policyread,
//     remediationcase,clusterread,sessiontranscript,auditlifecycle}:
//     package-level const capability literals (the console read
//     adapters, DD-TEST-023)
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

	if err := scanMCPBridge(repoRoot, add); err != nil {
		return nil, err
	}

	// The console read adapters (workflowread, executionread,
	// policyread, remediationcase, clusterread, sessiontranscript,
	// auditlifecycle — DD-TEST-023) authorize console routes via
	// kubernaut.ai/tools capability SARs; their capability constants
	// are grantable production surface, not agent/MCP tools.
	if err := scanReadAdapters(repoRoot, add); err != nil {
		return nil, err
	}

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

// scanMCPBridge extracts the raw MCP bridge's registered tool names
// (registerTool calls, shouldRegister gates, and mcp.AddTool Name fields)
// from pkg/apifrontend/handler/mcp_bridge.go and the follow-up session
// class's registrations in mcp_followup.go (#2884: the follow-up server is
// a second production MCP surface behind the same /mcp endpoint).
func scanMCPBridge(repoRoot string, add func(name, surface string)) error {
	handlerDir := filepath.Join(repoRoot, "pkg", "apifrontend", "handler")
	for _, file := range []string{"mcp_bridge.go", "mcp_followup.go"} {
		if err := scanOneMCPFile(filepath.Join(handlerDir, file), add); err != nil {
			return err
		}
	}
	return nil
}

func scanOneMCPFile(path string, add func(name, surface string)) error {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		return fmt.Errorf("failed to parse %s: %w", path, err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fn := call.Fun.(type) {
		case *ast.Ident:
			switch fn.Name {
			case "shouldRegister":
				addLiteral(call.Args[0], add)
			case "registerTool":
				// registerTool(srv, cfg, sem, "name", ...)
				if len(call.Args) >= 4 {
					addLiteral(call.Args[3], add)
				}
			}
		case *ast.SelectorExpr:
			// mcp.AddTool(srv, &mcp.Tool{Name: "...", ...}, ...)
			if fn.Sel.Name == "AddTool" && len(call.Args) >= 2 {
				scanAddToolName(call.Args[1], add)
			}
		}
		return true
	})
	return nil
}


// scanAddToolName extracts the Name field from the &mcp.Tool{...}
// composite literal passed as mcp.AddTool's second argument.
func scanAddToolName(expr ast.Expr, add func(name, surface string)) {
	unary, ok := expr.(*ast.UnaryExpr)
	if !ok {
		return
	}
	comp, ok := unary.X.(*ast.CompositeLit)
	if !ok {
		return
	}
	for _, elt := range comp.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := kv.Key.(*ast.Ident)
		if !ok || key.Name != "Name" {
			continue
		}
		addLiteral(kv.Value, add)
	}
}

// addLiteral records a string literal's tool name on the MCP surface.
func addLiteral(expr ast.Expr, add func(name, surface string)) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok {
		return
	}
	if value, ok := goLiteralValue(lit); ok {
		add(value, surfaceMCP)
	}
}

// readAdapterDirs are the console read adapter packages whose
// package-level const capability literals authorize production console
// routes via kubernaut.ai/tools capability SARs (DD-TEST-023).
var readAdapterDirs = []string{
	"workflowread",      // workflow catalog read
	"executionread",     // live execution pair + audit-reconstructed history pair
	"policyread",        // policy context/scope + managed resources
	"remediationcase",   // remediation case read
	"clusterread",       // fleet cluster identity/classification read
	"sessiontranscript", // agent session transcript read
	"auditlifecycle",    // correlation-scoped console audit read
}

// scanReadAdapters extracts every console read adapter's capability
// constants: the const-assigned tool names a console route's
// authorization SARs against. It scans every Go file under each
// readAdapterDirs package; the capability-const extraction contract
// (identifier suffix "Capability", package-level const literals only)
// lives in addConstCapabilities (UT-INFRA-RBAC-004).
func scanReadAdapters(repoRoot string, add func(name, surface string)) error {
	for _, adapter := range readAdapterDirs {
		dir := filepath.Join(repoRoot, "pkg", "apifrontend", adapter)
		err := scanGoFiles(dir, func(file *ast.File, _ *token.FileSet, _ string) error {
			addConstCapabilities(file, add)
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to scan %s capabilities: %w", adapter, err)
		}
	}
	return nil
}

// addConstCapabilities registers every package-level const-declared
// string literal in file whose const identifier ends in Capability on
// the console-read surface. The identifier suffix is the capability
// declaration convention shared by every read adapter; a literal
// carried only to recognize a stored tool name (e.g. a transcript
// renderer's agent-tool reference) must never gain grantable surface.
// Beyond that: const-references and concatenations, var declarations,
// and function-local literals are silently ignored; literals outside
// toolNameShape are dropped by the ProductionAuthorizableTools add
// filter (UT-INFRA-RBAC-004).
func addConstCapabilities(file *ast.File, add func(name, surface string)) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, val := range vs.Values {
				if i >= len(vs.Names) || !strings.HasSuffix(vs.Names[i].Name, "Capability") {
					continue
				}
				lit, ok := val.(*ast.BasicLit)
				if !ok {
					continue
				}
				if value, ok := goLiteralValue(lit); ok {
					add(value, surfaceConsoleRead)
				}
			}
		}
	}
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
