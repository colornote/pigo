package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// chdirTemp switches the process cwd to a fresh temp dir with a minimal repo
// layout, restoring the old cwd when the test ends.
func chdirTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	// Resolve symlinks (macOS /tmp → /private/tmp) so expectations match the
	// resolved paths the scope checker works with.
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		dir = r
	}
	old, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() { os.Chdir(old) })

	for _, d := range []string{"agent", "tools", "config", "session", "llm", "docs", ".git", "packages"} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		"main.go", "login.go", "docs/pi-design.md", "README.md", "go.mod", "go.sum",
		".env", "pigo", "pigo.bak-20261016", "agent/loop.go", "tools/tools.go",
		".git/config",
	} {
		if err := os.WriteFile(f, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func selfIterateAgent(scope ...string) *Agent {
	a := &Agent{mode: ModeSelfIterate}
	a.SetSelfScope(scope)
	return a
}

func TestSelfScopeDefaultAllowlist(t *testing.T) {
	chdirTemp(t)
	a := selfIterateAgent()

	allowed := []string{
		"agent/loop.go",
		"tools/tools.go",
		"config/config.go",
		"session/session.go",
		"llm/client.go",
		"main.go",
		"login.go",
		"docs/pi-design.md",
		"agent/new_file.go", // not created yet — write should be allowed
		"./agent/../agent/loop.go",
	}
	for _, p := range allowed {
		if err := a.checkSelfScope(p); err != nil {
			t.Errorf("expected %q allowed, got: %v", p, err)
		}
	}

	denied := []string{
		"README.md",
		"go.mod",
		"packages/browser/main.go",
		"agentX/foo.go", // prefix must be a path component, not a string prefix
		"../outside.go",
		"/etc/passwd",
		"docs/other.md", // only docs/pi-design.md is editable in docs/
	}
	for _, p := range denied {
		if err := a.checkSelfScope(p); err == nil {
			t.Errorf("expected %q denied, got nil", p)
		}
	}
}

func TestSelfScopeProtectedPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	chdirTemp(t)

	// Even a wide-open --self-scope "." must not unlock protected paths.
	a := selfIterateAgent(".")

	denied := []string{
		".env",
		"go.sum",
		"pigo",
		"pigo.bak-20261016",
		".git/config",
		filepath.Join(home, ".pigo", "AGENTS.md"),
		filepath.Join(home, ".pigo", "sessions", "abc.jsonl"),
	}
	for _, p := range denied {
		if err := a.checkSelfScope(p); err == nil {
			t.Errorf("expected protected %q denied, got nil", p)
		}
	}
	if err := a.checkSelfScope("agent/loop.go"); err != nil {
		t.Errorf("expected agent/loop.go allowed under --self-scope '.', got: %v", err)
	}
}

func TestSelfScopeCustomOverride(t *testing.T) {
	chdirTemp(t)
	a := selfIterateAgent("docs", "packages/browser")

	if err := a.checkSelfScope("docs/other.md"); err != nil {
		t.Errorf("expected docs/other.md allowed, got: %v", err)
	}
	if err := a.checkSelfScope("packages/browser/main.go"); err != nil {
		t.Errorf("expected packages/browser/main.go allowed, got: %v", err)
	}
	if err := a.checkSelfScope("agent/loop.go"); err == nil {
		t.Error("expected agent/loop.go denied under custom override")
	}
	// Protected paths stay protected under a custom scope.
	if err := a.checkSelfScope(".env"); err == nil {
		t.Error("expected .env denied under custom override")
	}
}

func TestSelfScopeInactiveOutsideSelfIterate(t *testing.T) {
	chdirTemp(t)
	for _, m := range []Mode{ModeNormal, ModeAutoRepair} {
		a := &Agent{mode: m}
		if err := a.checkSelfScope(".env"); err != nil {
			t.Errorf("mode %s: expected no scope enforcement, got: %v", m, err)
		}
		if err := a.checkSelfScope("README.md"); err != nil {
			t.Errorf("mode %s: expected no scope enforcement, got: %v", m, err)
		}
	}
}

func TestSelfScopeSymlinkEscape(t *testing.T) {
	root := chdirTemp(t)
	outside := filepath.Join(root, "outside")
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "evil.go"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	// agent/escape -> outside
	if err := os.Symlink(outside, filepath.Join(root, "agent", "escape")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	// docs/pi-design.md is allowed, but a symlink to a file outside isn't.
	if err := os.Symlink(filepath.Join(outside, "evil.go"), filepath.Join(root, "docs", "pi-link.md")); err != nil {
		t.Fatal(err)
	}

	a := selfIterateAgent()
	if err := a.checkSelfScope("agent/escape/evil.go"); err == nil {
		t.Error("expected symlinked directory escape to be denied")
	}
	if err := a.checkSelfScope("agent/escape/new.go"); err == nil {
		t.Error("expected new file through symlinked directory escape to be denied")
	}
	if err := a.checkSelfScope("docs/pi-link.md"); err == nil {
		t.Error("expected symlinked file escape to be denied")
	}
}

func TestSelfScopePrompt(t *testing.T) {
	chdirTemp(t)
	a := selfIterateAgent()
	p := a.selfScopePrompt()
	if !strings.Contains(p, "Editable Surface") || !strings.Contains(p, "agent") {
		t.Errorf("self-iterate prompt missing editable surface: %q", p)
	}
	a.SetMode(ModeNormal)
	if p := a.selfScopePrompt(); p != "" {
		t.Errorf("normal mode must not inject editable surface, got: %q", p)
	}
}

func TestSelfScopeReset(t *testing.T) {
	chdirTemp(t)
	a := selfIterateAgent("docs")
	a.SetSelfScope(nil)
	if got := a.SelfScope(); len(got) == 0 || got[0] != "agent" {
		t.Errorf("expected default allowlist after reset, got %v", got)
	}
}
