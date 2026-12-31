//go:build genvalidate

package genvalidate

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/appsome/ix/internal/registry"
)

// The admin builds in both modes of frontend.auth, with jobs-admin, and the helpers
// of $lib/ix do what they say. It runs npm, so it needs IX_TEST_WEB=1 and the network.
func TestAdminInBothModes(t *testing.T) {
	if os.Getenv("IX_TEST_WEB") == "" {
		t.Skip("IX_TEST_WEB is not set")
	}
	requireTool(t, "npm")
	ix, _ := buildIX(t)
	for _, mode := range []string{"bearer", "session"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := filepath.Join(t.TempDir(), "proj")
			runIX(t, ix, "", "init", "--module", "example.com/acme/widgets", root)
			m, err := registry.LoadManifest(root)
			if err != nil {
				t.Fatal(err)
			}
			m.Frontend.Auth = mode
			if err := registry.SaveManifest(root, m); err != nil {
				t.Fatal(err)
			}
			runIX(t, ix, root, "add", "entity", "--name", "product", "--frontend")
			for _, block := range []string{"oidc-bff", "jobs", "admin-svelte", "jobs-admin"} {
				runIX(t, ix, root, "add", block)
			}
			web := filepath.Join(root, "web")
			buildWeb(t, root, web, mode)
		})
	}
}

// Known: svelte-check does not find the route types that Houdini makes for the
// pages of the entity block.
var entityPages = regexp.MustCompile(`"src/routes/\(admin\)/products/`)

func buildWeb(t *testing.T, root, web, mode string) {
	t.Helper()
	// Houdini reads the schema from this file rather than from a running API.
	schemas, _ := filepath.Glob(filepath.Join(root, "internal/api/schema/*.graphqls"))
	var schema []byte
	for _, f := range schemas {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		schema = append(append(schema, b...), '\n')
	}
	if err := os.WriteFile(filepath.Join(web, "schema.graphql"), schema, 0o644); err != nil {
		t.Fatal(err)
	}
	test, err := os.ReadFile(filepath.Join("testdata", mode+".test.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(web, "src/lib/ix", mode+".test.ts"), test, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, step := range [][]string{
		{"npm", "install", "--no-audit", "--no-fund"},
		{"npm", "install", "--no-audit", "--no-fund", "--save-dev", "vitest@2"}, // vitest 3 and later need vite 6,
		{"npx", "svelte-kit", "sync"},
		{"npx", "houdini", "generate"},
	} {
		if out, err := runWeb(web, step...); err != nil {
			if isNetworkErr(out) {
				t.Skipf("network unavailable (%s):\n%s", strings.Join(step, " "), out)
			}
			t.Fatalf("%s:\n%s", strings.Join(step, " "), out)
		}
	}

	out, _ := runWeb(web, "npx", "svelte-check", "--tsconfig", "./tsconfig.json", "--output", "machine")
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, " ERROR ") && !entityPages.MatchString(line) {
			t.Errorf("svelte-check: %s", line)
		}
	}
	if out, err := runWeb(web, "npx", "vite", "build"); err != nil {
		t.Fatalf("vite build:\n%s", out)
	}
	if out, err := runWeb(web, "npx", "vitest", "run", "src/lib/ix"); err != nil {
		t.Errorf("vitest:\n%s", out)
	}

	if mode != "session" {
		return
	}
	err = filepath.WalkDir(filepath.Join(web, "build"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), "localStorage") {
			t.Errorf("the session build keeps something in localStorage: %s", rel(web, p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// runWeb is runTool for npm, with nothing for Houdini to pull a schema from.
func runWeb(dir string, args ...string) (string, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOUDINI_API_URL=http://127.0.0.1:9/query")
	out, err := cmd.CombinedOutput()
	return string(out), err
}
