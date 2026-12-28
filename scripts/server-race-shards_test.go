//go:build ignore

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
)

func TestAllSharedPerfUsersStayInOneShard(t *testing.T) {
	names, users := serverFixtureUsers(t)
	configured := slices.Clone(sharedPerfUsers)
	sort.Strings(configured)
	if !slices.Equal(users, configured) {
		t.Fatalf("sharedPerf users %q; allocator groups %q", users, configured)
	}
	shards, err := partition(strings.NewReader(strings.Join(names, "\n")), nil)
	if err != nil {
		t.Fatal(err)
	}
	assigned := 0
	for _, shard := range shards {
		var found []string
		for _, name := range shard.names {
			if slices.Contains(users, name) {
				found = append(found, name)
			}
		}
		if len(found) != 0 && len(found) != len(users) {
			t.Fatalf("sharedPerf users span shards: %q", found)
		}
		assigned += len(found)
	}
	if assigned != len(users) {
		t.Fatalf("assigned %d sharedPerf users, want %d", assigned, len(users))
	}
}

func TestSharedPerfSetupIsChargedOnlyOnce(t *testing.T) {
	first := sharedPerfUsers[0]
	weights := map[string]int{
		first:              46_000, // historical cold result, replaced by the setup allowance
		sharedPerfUsers[1]: 10_000,
		sharedPerfUsers[2]: 1_000,
		sharedPerfUsers[3]: 5_000,
		sharedPerfUsers[4]: 3_000,
		sharedPerfUsers[5]: 4_000,
	}
	shards, err := partition(strings.NewReader(strings.Join(sharedPerfUsers, "\n")), weights)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := partition(strings.NewReader("TestUnknown"), nil)
	if err != nil {
		t.Fatal(err)
	}
	lightest := 0
	for i := range empty {
		if empty[i].weight < empty[lightest].weight {
			lightest = i
		}
	}
	if got := shards[lightest]; !slices.Equal(got.names, sharedPerfUsers) || got.weight != empty[lightest].weight+sharedPerfSetupMS+23_000 {
		t.Fatalf("expected the fixture group on the least-loaded process, got %+v", shards)
	}
}

// Check actual test sources, including references through helper functions, so
// a future fixture user cannot silently use the fallback hash.
func serverFixtureUsers(t *testing.T) ([]string, []string) {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate the server race fixture guard")
	}
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(source), "..", "internal", "server", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	refs := make(map[string][]string)
	fset := token.NewFileSet()
	for _, path := range paths {
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if file.Name.Name != "server" {
			continue
		}
		for _, decl := range file.Decls {
			f, ok := decl.(*ast.FuncDecl)
			if !ok || f.Body == nil {
				continue
			}
			if f.Recv == nil && isTestName(f.Name.Name) {
				names = append(names, f.Name.Name)
			}
			ast.Inspect(f.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					refs[f.Name.Name] = append(refs[f.Name.Name], id.Name)
				}
				return true
			})
		}
	}
	reachesFixture := map[string]bool{"sharedPerfServer": true}
	for changed := true; changed; {
		changed = false
		for name, targets := range refs {
			if reachesFixture[name] {
				continue
			}
			for _, target := range targets {
				if reachesFixture[target] {
					reachesFixture[name] = true
					changed = true
					break
				}
			}
		}
	}
	var users []string
	for _, name := range names {
		if reachesFixture[name] {
			users = append(users, name)
		}
	}
	sort.Strings(users)
	return names, users
}
