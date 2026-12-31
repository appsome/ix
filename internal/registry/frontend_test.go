package registry

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadManifest_FrontendAuth(t *testing.T) {
	for _, tc := range []struct {
		auth, err string
	}{
		{"", ""},
		{"bearer", ""},
		{"session", ""},
		{"cookie", `frontend.auth is "cookie", and can be bearer or session`},
	} {
		root := t.TempDir()
		m := DefaultManifest("example.com/acme/widgets", false)
		m.Frontend.Auth = tc.auth
		if err := SaveManifest(root, m); err != nil {
			t.Fatal(err)
		}
		got, err := LoadManifest(root)
		if tc.err != "" {
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("auth %q: error %v, want %q", tc.auth, err, tc.err)
			}
			continue
		}
		if err != nil || got.Frontend.Auth != tc.auth {
			t.Errorf("auth %q: got %+v, %v", tc.auth, got, err)
		}
	}

	// ix init writes no key: the default stays bearer.
	root := t.TempDir()
	if err := SaveManifest(root, DefaultManifest("example.com/acme/widgets", false)); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, ManifestFile)); strings.Contains(string(b), "auth") {
		t.Errorf("a new manifest names the mode:\n%s", b)
	}
}

func TestResolveVars_FrontendAuth(t *testing.T) {
	for auth, session := range map[string]bool{"": false, "bearer": false, "session": true} {
		m := DefaultManifest("example.com/acme/widgets", false)
		m.Frontend.Auth = auth
		vars, err := resolveVars(&Block{Name: "b"}, m, nil)
		if err != nil {
			t.Fatal(err)
		}
		if vars["AuthSession"] != session || vars["AuthBearer"] != !session {
			t.Errorf("auth %q: AuthSession %v, AuthBearer %v", auth, vars["AuthSession"], vars["AuthBearer"])
		}
	}
}

func TestCheckDestinations(t *testing.T) {
	file := func(src, when string) FileSpec { return FileSpec{Src: src, Dest: "web/a.ts", When: when} }
	for _, tc := range []struct {
		name  string
		files []FileSpec
		ok    bool
	}{
		{"one of each mode", []FileSpec{file("a.ts", "AuthBearer"), file("a.session.ts", "AuthSession")}, true},
		{"different places", []FileSpec{file("a.ts", ""), {Src: "b.ts", Dest: "web/b.ts"}}, true},
		{"both always", []FileSpec{file("a.ts", ""), file("b.ts", "")}, false},
		{"one always", []FileSpec{file("a.ts", ""), file("a.session.ts", "AuthSession")}, false},
		{"the same mode", []FileSpec{file("a.ts", "AuthSession"), file("b.ts", "AuthSession")}, false},
		{"no pair", []FileSpec{file("a.ts", "PostGIS"), file("b.ts", "AuthSession")}, false},
		{"three", []FileSpec{file("a.ts", "AuthBearer"), file("b.ts", "AuthSession"), file("c.ts", "AuthBearer")}, false},
	} {
		err := checkDestinations(&Block{Files: tc.files})
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

const authFile = "web/src/lib/ix/auth.ts"

func TestFrontendWarnings(t *testing.T) {
	bearer := "const TOKEN_KEY = 'ix.token'; localStorage.getItem(TOKEN_KEY);"
	for _, tc := range []struct {
		name, auth, file string
		oidc             bool
		want             []string
	}{
		{"bearer", "", bearer, false, nil},
		{"session", "session", "loadSession()", true, nil},
		{"no login", "session", "loadSession()", false, []string{"ix add oidc-bff"}},
		{"old files", "session", bearer, true, []string{"ix upgrade admin-svelte"}},
		{"no admin", "session", "", true, nil},
	} {
		root := t.TempDir()
		m := DefaultManifest("example.com/acme/widgets", false)
		m.Frontend.Auth = tc.auth
		if tc.oidc {
			m.Blocks = append(m.Blocks, InstalledBlock{Name: "oidc-bff"})
		}
		if tc.file != "" {
			if err := writeFile(filepath.Join(root, authFile), []byte(tc.file)); err != nil {
				t.Fatal(err)
			}
		}
		got := FrontendWarnings(root, m)
		if len(got) != len(tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
			continue
		}
		for i, w := range tc.want {
			if !strings.Contains(got[i], w) {
				t.Errorf("%s: %q, want %q", tc.name, got[i], w)
			}
		}
	}
}
