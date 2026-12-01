// SPDX-License-Identifier: Apache-2.0

package access_test

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/spectrum-labs-tech/hospitium-agent/internal/"

// imports lists every import of the Go files under dir (relative to internal/), by file.
func imports(t *testing.T, dir string) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	root := filepath.Join("..", dir)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			out[path] = append(out[path], p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The TV agent and the access service share only plumbing (state, client, claim). Neither
// imports the other, so a fault in TV handling can't reach a door and the agent never sees a stay.
func TestTVAgentAndAccessServiceStayApart(t *testing.T) {
	t.Parallel()
	tvSide := []string{"agent", "tv", "discover", "local", "check"}
	for _, dir := range tvSide {
		for file, imps := range imports(t, dir) {
			for _, p := range imps {
				if strings.HasPrefix(p, module+"access") {
					t.Errorf("%s (TV agent) imports %s", file, p)
				}
			}
		}
	}
	for file, imps := range imports(t, "access") {
		for _, p := range imps {
			for _, dir := range tvSide {
				if p == module+dir || strings.HasPrefix(p, module+dir+"/") {
					t.Errorf("%s (access service) imports %s", file, p)
				}
			}
		}
	}
}
