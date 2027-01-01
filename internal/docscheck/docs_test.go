// Package docscheck tests the documents of the repository: that their links lead
// somewhere, that the README of a block names the environment variables its code
// reads, and that the Go of the migration guide is Go that compiles.
package docscheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const root = "../.."

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func glob(t *testing.T, patterns ...string) []string {
	t.Helper()
	var files []string
	for _, p := range patterns {
		found, err := filepath.Glob(filepath.Join(root, p))
		if err != nil || len(found) == 0 {
			t.Fatalf("no file matches %s (%v)", p, err)
		}
		files = append(files, found...)
	}
	return files
}

var (
	fence   = regexp.MustCompile("(?ms)^[ \t]*```.*?^[ \t]*```[ \t]*$")
	link    = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	heading = regexp.MustCompile(`(?m)^#{1,6}[ \t]+(.+?)[ \t]*$`)
	noSlug  = regexp.MustCompile(`[^\p{L}\p{N} _-]`)
)

// anchors returns the anchors that GitHub gives the headings of a document.
func anchors(doc string) map[string]bool {
	out := map[string]bool{}
	for _, h := range heading.FindAllStringSubmatch(fence.ReplaceAllString(doc, ""), -1) {
		out[strings.ReplaceAll(noSlug.ReplaceAllString(strings.ToLower(h[1]), ""), " ", "-")] = true
	}
	return out
}

// Every relative link of a document leads to a file that is there, and to a heading
// of it when the link names one.
func TestLinks(t *testing.T) {
	for _, file := range glob(t, "README.md", "docs/*.md", "runtime/CHANGELOG.md", "registry/blocks/*/README.md", "examples/*/README.md") {
		doc := read(t, file)
		for _, m := range link.FindAllStringSubmatch(fence.ReplaceAllString(doc, ""), -1) {
			target, anchor, _ := strings.Cut(m[1], "#")
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			path := file
			if target != "" {
				path = filepath.Join(filepath.Dir(file), target)
			}
			info, err := os.Stat(path)
			switch {
			case err != nil:
				t.Errorf("%s: the link %s leads nowhere", file, m[1])
			case anchor != "" && !info.IsDir() && !anchors(read(t, path))[anchor]:
				t.Errorf("%s: the link %s names a heading that %s does not have", file, m[1], path)
			}
		}
	}
}

// env finds the names in os.Getenv("X"), util.GetEnv("X", ...) and helpers named alike.
var env = regexp.MustCompile(`(?i)\b[a-z.]*env[a-z0-9]*\("([A-Z][A-Z0-9_]+)"`)

// A block that has a README names in it every environment variable that its
// templates read.
func TestAREADMENamesTheVariablesOfItsBlock(t *testing.T) {
	for _, readme := range glob(t, "registry/blocks/*/README.md") {
		doc := read(t, readme)
		err := filepath.WalkDir(filepath.Join(filepath.Dir(readme), "templates"), func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			for _, m := range env.FindAllStringSubmatch(read(t, path), -1) {
				if !strings.Contains(doc, m[1]) {
					t.Errorf("%s does not name %s, which %s reads", readme, m[1], path)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

var goFence = regexp.MustCompile("(?ms)^([ \t]*)```go\n(.*?)^[ \t]*```[ \t]*$")

// The Go of the migration guide is copied from the Example functions of the
// runtime, which its tests compile and run: a snippet that is not there word for
// word may not compile any more.
func TestTheGoOfTheGuideIsCompiled(t *testing.T) {
	var examples strings.Builder
	for _, file := range glob(t, "runtime/*/example_test.go") {
		examples.WriteString(read(t, file))
	}
	snippets := goFence.FindAllStringSubmatch(read(t, filepath.Join(root, "docs/migrating.md")), -1)
	if len(snippets) == 0 {
		t.Fatal("the guide has no Go")
	}
	for _, m := range snippets {
		var body strings.Builder
		for _, line := range strings.SplitAfter(m[2], "\n") {
			// In the guide the snippet stands at the left edge of its fence, in an
			// Example one tab in.
			if line = strings.TrimPrefix(line, m[1]); strings.TrimSpace(line) != "" {
				body.WriteString("\t")
			}
			body.WriteString(line)
		}
		if !strings.Contains(examples.String(), body.String()) {
			t.Errorf("no example_test.go of the runtime has this snippet of docs/migrating.md:\n%s", m[2])
		}
	}
}
