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

// installAdmin installs admin-svelte in the given mode into a new project.
func installAdmin(t *testing.T, auth string) (string, *Manifest, *Lockfile, *Block) {
	t.Helper()
	root := t.TempDir()
	m := DefaultManifest("example.com/acme/widgets", false)
	m.Frontend.Auth = auth
	lock := &Lockfile{Version: 1, Blocks: map[string]LockBlock{}}
	b, err := LoadBlock("admin-svelte")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(root, m, lock, b, InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	return root, m, lock, b
}

func read(t *testing.T, root, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const authFile = "web/src/lib/ix/auth.ts"

func TestInstall_AdminModes(t *testing.T) {
	root, _, lock, _ := installAdmin(t, "")
	if !strings.Contains(read(t, root, authFile), "localStorage") {
		t.Error("bearer mode did not get the token in localStorage")
	}
	if _, ok := lock.Blocks["admin-svelte"].Files[authFile]; !ok {
		t.Error("the lock lacks auth.ts")
	}

	root, _, lock, _ = installAdmin(t, "session")
	if !strings.Contains(read(t, root, authFile), "loadSession") {
		t.Error("session mode did not get the session version of auth.ts")
	}
	// No file of session mode keeps a token or sends the headers of bearer mode. The
	// files that both modes share stay as they were, comments included.
	b, _ := LoadBlock("admin-svelte")
	for _, f := range b.Files {
		if f.When != "AuthSession" && f.Src != "lib/api.ts" {
			continue
		}
		dest := f.Dest
		text := read(t, root, dest)
		for _, bad := range []string{"localStorage", "sessionStorage", "Authorization", "X-Tenant"} {
			if strings.Contains(text, bad) {
				t.Errorf("session mode: %s contains %s", dest, bad)
			}
		}
	}
	for _, dest := range []string{"web/src/lib/ix/api.ts", "web/src/lib/ix/send.ts"} {
		if _, ok := lock.Blocks["admin-svelte"].Files[dest]; !ok {
			t.Errorf("the lock lacks %s", dest)
		}
	}
}

func TestUpgrade_SwitchesMode(t *testing.T) {
	root, m, lock, b := installAdmin(t, "bearer")
	m.Frontend.Auth = "session"
	res, err := Upgrade(root, m, lock, b, UpgradeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if st := fileStatus(res, authFile); st != StatusMerged {
		t.Errorf("auth.ts: %q, want merged", st)
	}
	if !strings.Contains(read(t, root, authFile), "loadSession") {
		t.Error("the upgrade kept the bearer version")
	}
	if !strings.Contains(read(t, root, filepath.Join(baselineDir, authFile)), "loadSession") {
		t.Error("the baseline is still the bearer version")
	}

	// A change of the user to the old version is not lost without a word.
	root, m, lock, b = installAdmin(t, "bearer")
	replaceInFile(t, filepath.Join(root, authFile), "'ix.token'", "'acme.token'")
	m.Frontend.Auth = "session"
	if res, err = Upgrade(root, m, lock, b, UpgradeOptions{}); err != nil {
		t.Fatal(err)
	}
	if st := fileStatus(res, authFile); st != StatusConflict {
		t.Errorf("edited auth.ts: %q, want conflict", st)
	}
	if text := read(t, root, authFile); !strings.Contains(text, "acme.token") || !strings.Contains(text, "<<<<<<<") {
		t.Errorf("edited auth.ts has no conflict with the change in it:\n%s", text)
	}
}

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
