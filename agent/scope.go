package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ─── Self-iteration editable surface ─────────────────────────────
//
// Self-improvement loops need a hard boundary: the permission control must
// live OUTSIDE the loop being improved. In self-iterate mode write/edit are
// therefore restricted to a conservative allowlist (source dirs + the design
// doc), and a small set of protected paths is denied even when a custom
// --self-scope would otherwise permit them (.env, ~/.pigo/, go.sum, the pigo
// binary, .git/).
//
// The allowlist is re-implemented as a path prefix rule relative to the
// process working directory (the same base the file tools resolve relative
// paths against), so `agent` allows `agent/loop.go` but not `agentX/foo.go`.
// Symlinks are resolved before the check so a link inside an allowed dir
// cannot point outside it.

// defaultSelfScope is the conservative editable surface used when the user
// has not passed --self-scope / PIGO_SELF_SCOPE.
var defaultSelfScope = []string{
	"agent",
	"tools",
	"config",
	"session",
	"llm",
	"main.go",
	"login.go",
	"docs/pi-design.md",
}

// SetSelfScope overrides the self-iteration editable surface (--self-scope
// / PIGO_SELF_SCOPE). Entries may be directories (prefix match) or files
// (exact match), relative to the working directory or absolute. Empty resets
// to the built-in allowlist.
func (a *Agent) SetSelfScope(entries []string) {
	if len(entries) == 0 {
		a.selfScope = nil
		return
	}
	clean := make([]string, 0, len(entries))
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		clean = append(clean, e)
	}
	a.selfScope = clean
}

// SelfScope returns the active editable surface (the built-in allowlist when
// no override is configured).
func (a *Agent) SelfScope() []string {
	if len(a.selfScope) > 0 {
		return a.selfScope
	}
	out := make([]string, len(defaultSelfScope))
	copy(out, defaultSelfScope)
	return out
}

// workDirAbs returns the effective base for path checks: the process cwd with
// symlinks resolved (the file tools resolve relative paths against cwd).
func workDirAbs() string {
	wd, err := os.Getwd()
	if err != nil || wd == "" {
		return ""
	}
	if r, err := filepath.EvalSymlinks(wd); err == nil {
		return r
	}
	return filepath.Clean(wd)
}

// resolveAbsPath makes p absolute (relative to the process cwd) and resolves
// symlinks on the longest existing ancestor, so a link can't be used to
// escape the allowlist. A not-yet-existing file resolves via its parent dir.
func resolveAbsPath(p string) string {
	if !filepath.IsAbs(p) {
		wd, err := os.Getwd()
		if err != nil {
			wd = "."
		}
		p = filepath.Join(wd, p)
	}
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	// File doesn't exist yet (write) — resolve the parent, keep the base name.
	dir, base := filepath.Split(p)
	dir = filepath.Clean(dir)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return filepath.Join(r, base)
	}
	// Neither exists: resolve the deepest existing ancestor.
	cur := dir
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		if r, err := filepath.EvalSymlinks(parent); err == nil {
			rel, rerr := filepath.Rel(parent, p)
			if rerr == nil {
				return filepath.Join(r, rel)
			}
			break
		}
		cur = parent
	}
	return p
}

// selfScopeDenied reports whether abs is a protected path that write/edit may
// never touch, even when the allowlist (custom or default) would permit it.
func selfScopeDenied(abs string) bool {
	if abs == "" {
		return true
	}
	// ~/.pigo/ (credentials, memory, sessions, packages) is off-limits.
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		h := filepath.Clean(home)
		if r, err := filepath.EvalSymlinks(h); err == nil {
			h = r
		}
		pigoDir := filepath.Join(h, ".pigo")
		if abs == pigoDir || strings.HasPrefix(abs, pigoDir+string(os.PathSeparator)) {
			return true
		}
	}
	// .git internals: rewriting history is never a source edit.
	for _, seg := range strings.Split(filepath.ToSlash(abs), "/") {
		if seg == ".git" {
			return true
		}
	}
	base := filepath.Base(abs)
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	if base == "go.sum" || base == "pigo" || strings.HasPrefix(base, "pigo.bak") {
		return true
	}
	return false
}

// checkSelfScope enforces the self-iteration editable surface for a write/edit
// path. Outside self-iterate mode it always returns nil (the boundary applies
// to the self-improvement loop only).
func (a *Agent) checkSelfScope(path string) error {
	if a.mode != ModeSelfIterate {
		return nil
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("path required")
	}
	abs := resolveAbsPath(path)
	if selfScopeDenied(abs) {
		return fmt.Errorf("self-iterate: %s is protected and can never be edited "+
			"(.env, ~/.pigo/, go.sum, pigo binaries, .git/ are denied)", path)
	}
	scope := a.SelfScope()
	wd := workDirAbs()
	rel := ""
	if wd != "" {
		if r, err := filepath.Rel(wd, abs); err == nil {
			rel = filepath.ToSlash(r)
		}
	}
	for _, entry := range scope {
		e := filepath.Clean(entry)
		if filepath.IsAbs(e) {
			ra := e
			if r, err := filepath.EvalSymlinks(e); err == nil {
				ra = r
			}
			if abs == ra || strings.HasPrefix(abs, ra+string(os.PathSeparator)) {
				return nil
			}
			continue
		}
		e = filepath.ToSlash(e)
		if e == "" || e == "." {
			return nil // "." == whole working directory (protected paths still denied above)
		}
		if rel == e || strings.HasPrefix(rel, e+"/") {
			return nil
		}
	}
	return fmt.Errorf("self-iterate: %s is outside the editable surface (%s) — "+
		"write/edit rejected; use bash for build/test/git", path, strings.Join(scope, ", "))
}

// selfScopePrompt renders the editable-surface section injected into the
// self-iterate system prompt, so the model knows the boundary up front instead
// of discovering it through rejections.
func (a *Agent) selfScopePrompt() string {
	if a.mode != ModeSelfIterate {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("\n## Editable Surface (enforced)\n")
	sb.WriteString("write/edit are restricted to: " + strings.Join(a.SelfScope(), ", ") + "\n")
	sb.WriteString("Protected — never editable: .env, ~/.pigo/, go.sum, pigo / pigo.bak-* binaries, .git/\n")
	sb.WriteString("Out-of-scope write/edit calls are rejected by the tool. Use bash for build/test/git, not for editing files outside this surface.\n")
	return sb.String()
}
