//go:build !noredis
// +build !noredis

/*
 * JuiceFS, Copyright 2026 Juicedata, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package meta

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// watchGuardForbiddenCalls lists calls that must never appear inside the
// closure of a Watch/txn call: they read event state via the shared client
// and can clinch the connection pool (the incident behind
// fix-redis-pool-clinch). These names are redisMeta methods invoked as
// selector calls (m.reconstructPath, m.doGetAttr, m.hscan, ...), so in the
// selector branch the match is on the method name regardless of receiver —
// tx/pipe have no such methods, so there are no false positives; the free
// (ident) branch keeps matching in case a package-level function of the same
// name ever appears. Case-sensitive lookups (resolveCase is deliberately
// absent: the remaining CaseInsensi read path is a documented follow-up in a
// separate change).
var watchGuardForbiddenCalls = map[string]bool{
	"reconstructPath":           true,
	"snapshotWhitelistedXattrs": true,
	"doGetAttr":                 true,
	"doReaddir":                 true,
	"hscan":                     true,
}

// watchGuardForbiddenSelector reports whether a selector name in a callee
// chain marks a call that does not run on the transaction connection: rdb is
// the shared redis client (m.rdb.Get, m.rdb.HScan, ...), en is the meta
// engine (m.en.doGetAttr, ...). Legitimate calls inside a txn closure use
// tx./pipe. selectors, whose chains never contain these names.
//
// Known blind spot (documented scope): aliasing the client before the
// closure — `r := m.rdb` with calls to r.Get inside it — escapes this check,
// and so does any other indirect reference. Guarding that would require
// tracking local assignments; an intentional alias is a written-out code
// decision, not the accidental regression this guard targets.
func watchGuardForbiddenSelector(name string) bool {
	return name == "rdb" || name == "en"
}

// selectorChainNames lists the selector names of a callee chain, outermost
// first, with the base identifier last: m.rdb.Get -> ["Get" "rdb" "m"].
func selectorChainNames(sel *ast.SelectorExpr) []string {
	var names []string
	for s := sel; s != nil; {
		names = append(names, s.Sel.Name)
		x, ok := s.X.(*ast.SelectorExpr)
		if !ok {
			if id, ok := s.X.(*ast.Ident); ok {
				names = append(names, id.Name)
			}
			break
		}
		s = x
	}
	return names
}

// TestWatchGuardAST parses every pkg/meta/redis*.go source file (tests
// excluded) and fails when a closure passed to Watch/txn — including nested
// function literals — calls the shared client (rdb.*, m.en.*) or any
// forbidden state-reading call (m.reconstructPath, m.doGetAttr, m.hscan, ...,
// matched by method name regardless of receiver, and free calls of the same
// names) — design D5 of fix-redis-pool-clinch: while the watch connection is
// borrowed from the pool, secondary reads of the shared client can clinch the
// pool and stall every mutation.
func TestWatchGuardAST(t *testing.T) {
	files, err := filepath.Glob("redis*.go")
	if err != nil {
		t.Fatalf("glob redis*.go: %v", err)
	}
	if len(files) == 0 {
		t.Fatalf("no redis*.go sources found; the guard expects to run in the pkg/meta directory")
	}
	violations := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		src, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(src, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "Watch" && sel.Sel.Name != "txn") {
				return true
			}
			for _, arg := range call.Args {
				lit, ok := arg.(*ast.FuncLit)
				if !ok {
					continue
				}
				violations += checkWatchClosure(t, fset, lit)
			}
			// closures are walked by checkWatchClosure; do not visit them again
			return false
		})
	}
	if violations > 0 {
		t.Errorf("found %d forbidden call(s) inside Watch/txn closures", violations)
	}
}

// checkWatchClosure reports every forbidden call in the closure body,
// descending into nested function literals; it returns the number of
// violations found.
func checkWatchClosure(t *testing.T, fset *token.FileSet, lit *ast.FuncLit) int {
	t.Helper()
	found := 0
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.SelectorExpr:
			// Shared client/engine reads: the receiver chain reaches the rdb
			// client or the en engine (m.rdb.Get, m.en.doGetAttr, ...).
			sharedClient := false
			for _, name := range selectorChainNames(fun) {
				if watchGuardForbiddenSelector(name) {
					sharedClient = true
					break
				}
			}
			// Forbidden state reads are redisMeta methods: match the method
			// name regardless of receiver (m.reconstructPath, m.hscan, ...).
			// One report per call even when both rules hit (m.en.doGetAttr).
			forbiddenRead := watchGuardForbiddenCalls[fun.Sel.Name]
			if sharedClient || forbiddenRead {
				chain := selectorChainNames(fun)
				for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
					chain[i], chain[j] = chain[j], chain[i]
				}
				t.Errorf("%s: forbidden shared-client/state-read call inside Watch/txn closure: %s(...)",
					fset.Position(call.Pos()), strings.Join(chain, "."))
				found++
			}
		case *ast.Ident:
			if watchGuardForbiddenCalls[fun.Name] {
				t.Errorf("%s: forbidden call %s(...) inside Watch/txn closure",
					fset.Position(call.Pos()), fun.Name)
				found++
			}
		}
		return true
	})
	return found
}
