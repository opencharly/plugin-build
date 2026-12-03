package build

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/opencharly/spec/proc"
	"github.com/opencharly/spec/spec"
)

// resolve_project_override_test.go — the resolved-project cache key carries the EFFECTIVE
// CHARLY_REPO_OVERRIDE and the content of every tree it redirects to (opencharly/plugin-build#83).
// The resolve reads that env value inside EnsureRepoDownloaded; keyed without it, an override run
// was served the envelope cached for the pinned tags, and a pinned run the uncommitted override
// tree. Each test FAILS on a key that omits the override.

// writeOverrideTree writes a minimal override working tree (one manifest) and returns its dir.
func writeOverrideTree(t *testing.T, body string) string {
	t.Helper()
	tree := t.TempDir()
	if err := os.WriteFile(filepath.Join(tree, spec.UnifiedFileName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return tree
}

// TestProjectCacheKeyIncludesRepoOverride: setting an override is a different resolve, two
// different override trees are different resolves, and the ORDER of the pairs is part of the key
// (the first entry for a repo wins, so a reordered value can resolve a different tree).
func TestProjectCacheKeyIncludesRepoOverride(t *testing.T) {
	dir := writeProbeProject(t)
	t.Setenv(proc.RepoOverrideEnv, "")
	_, pinned := projectCacheKey(dir, probeReq(dir))
	if pinned == "" {
		t.Fatal("the un-overridden probe project must be cacheable")
	}

	a := writeOverrideTree(t, "version: 2026.337.1200\nk3s-server:\n  candy:\n    version: 2026.337.1200\n")
	b := writeOverrideTree(t, "version: 2026.337.1200\nk3s-server:\n  candy:\n    version: 2026.337.1201\n")

	t.Setenv(proc.RepoOverrideEnv, "github.com/opencharly/vm-k3s-server="+a)
	_, withA := projectCacheKey(dir, probeReq(dir))
	if withA == "" || withA == pinned {
		t.Fatalf("an override run shares the pinned key (%q) — it would be served the pinned envelope", withA)
	}

	t.Setenv(proc.RepoOverrideEnv, "github.com/opencharly/vm-k3s-server="+b)
	_, withB := projectCacheKey(dir, probeReq(dir))
	if withB == withA {
		t.Fatal("two different override trees share a cache key")
	}

	t.Setenv(proc.RepoOverrideEnv, "github.com/opencharly/vm-k3s-server="+a+",github.com/opencharly/vm-k3s-server="+b)
	_, ab := projectCacheKey(dir, probeReq(dir))
	t.Setenv(proc.RepoOverrideEnv, "github.com/opencharly/vm-k3s-server="+b+",github.com/opencharly/vm-k3s-server="+a)
	_, ba := projectCacheKey(dir, probeReq(dir))
	if ab == ba {
		t.Fatal("reordered override pairs share a key, but the first entry for a repo wins — they resolve different trees")
	}

	// The SAME tree content must still key apart when the pair differs: redirecting a different
	// repo is a different resolve, and so is an identical copy at another path (the envelope
	// records each candy's directory).
	t.Setenv(proc.RepoOverrideEnv, "github.com/opencharly/vm-k3s-agent="+a)
	if _, otherRepo := projectCacheKey(dir, probeReq(dir)); otherRepo == withA {
		t.Fatal("redirecting a different repo to the same tree shares a key")
	}
	aCopy := writeOverrideTree(t, "version: 2026.337.1200\nk3s-server:\n  candy:\n    version: 2026.337.1200\n")
	t.Setenv(proc.RepoOverrideEnv, "github.com/opencharly/vm-k3s-server="+aCopy)
	if _, otherPath := projectCacheKey(dir, probeReq(dir)); otherPath == withA {
		t.Fatal("an identical tree at a different path shares a key")
	}

	t.Setenv(proc.RepoOverrideEnv, "")
	if _, again := projectCacheKey(dir, probeReq(dir)); again != pinned {
		t.Fatalf("clearing the override must return to the pinned key:\n  %q\n  %q", again, pinned)
	}
}

// TestProjectCacheKeyRekeysOnOverrideTreeEdit: an override tree is a mutable working copy, so an
// edit to its manifests must re-key exactly as an edit to the project's own manifests does.
func TestProjectCacheKeyRekeysOnOverrideTreeEdit(t *testing.T) {
	dir := writeProbeProject(t)
	tree := writeOverrideTree(t, "version: 2026.337.1200\nk3s-server:\n  candy:\n    version: 2026.337.1200\n")
	t.Setenv(proc.RepoOverrideEnv, "github.com/opencharly/vm-k3s-server="+tree)
	_, before := projectCacheKey(dir, probeReq(dir))

	if err := os.WriteFile(filepath.Join(tree, spec.UnifiedFileName),
		[]byte("version: 2026.337.1200\nk3s-server:\n  candy:\n    version: 2026.337.1300\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, after := projectCacheKey(dir, probeReq(dir))
	if before == after {
		t.Fatal("an edit to the override tree did not change the key — the edited candy would never be resolved")
	}
}

// TestProjectCacheKeyFailsClosedOnUnusableOverride: an override that cannot be resolved (a
// missing directory, a malformed pair) makes the resolve un-cacheable rather than keying it as
// if the override were absent.
func TestProjectCacheKeyFailsClosedOnUnusableOverride(t *testing.T) {
	dir := writeProbeProject(t)
	for _, v := range []string{
		"github.com/opencharly/vm-k3s-server=" + filepath.Join(t.TempDir(), "absent"),
		"github.com/opencharly/vm-k3s-server",
	} {
		t.Setenv(proc.RepoOverrideEnv, v)
		if _, key := projectCacheKey(dir, probeReq(dir)); key != "" {
			t.Errorf("override %q: want an un-cacheable (empty) key, got %q", v, key)
		}
	}
}

// TestProjectCacheKeyRekeysOnSuperprojectEdit is the LocalSuperproject sibling: that resolve runs
// under the self-superproject override pair, so an edit to the superproject's manifests must
// re-key it. The fixture is a real superproject with the probe project as its git submodule.
func TestProjectCacheKeyRekeysOnSuperprojectEdit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	t.Setenv(proc.RepoOverrideEnv, "")
	sub := writeProbeProject(t)
	gitRun(t, sub, "init", "-q", "-b", "main")
	gitRun(t, sub, "add", ".")
	gitRun(t, sub, "commit", "-q", "-m", "sub")

	super := t.TempDir()
	if err := os.WriteFile(filepath.Join(super, spec.UnifiedFileName),
		[]byte("version: 2026.337.1200\nrepo: github.com/example/super\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, super, "init", "-q", "-b", "main")
	gitRun(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", sub, "box/probe")
	gitRun(t, super, "add", ".")
	gitRun(t, super, "commit", "-q", "-m", "super")

	project := filepath.Join(super, "box", "probe")
	if pair := proc.SelfSuperprojectOverridePair(project); pair == "" {
		t.Fatal("fixture: the probe submodule does not resolve a self-superproject pair")
	}
	req := spec.ResolvedProjectRequest{Dir: project, LocalSuperproject: true}
	_, before := projectCacheKey(project, req)
	if before == "" {
		t.Fatal("the LocalSuperproject probe must be cacheable")
	}

	if err := os.MkdirAll(filepath.Join(super, "candy", "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(super, "candy", "shared", spec.UnifiedFileName),
		[]byte("version: 2026.337.1200\nshared:\n  candy:\n    version: 2026.337.1200\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, after := projectCacheKey(project, req)
	if before == after {
		t.Fatal("an edit to the superproject did not re-key a LocalSuperproject resolve — it would be served the pre-edit envelope")
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
