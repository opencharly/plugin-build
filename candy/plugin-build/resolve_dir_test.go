package build

// resolve_dir_test.go — the project-directory resolution a build request gets on a venue.

import (
	"os"
	"path/filepath"
	"testing"
)

// TestProjectDirFor proves the three directions of the resolution, and the one that fixes the venue
// case: a Dir that exists only on the controller yields the project the venue was DELIVERED, not an
// absent project (which the envelope answers by fetching the caller's repository at its own version —
// a fetch a worktree build cannot satisfy because that version is not a tag).
func TestProjectDirFor(t *testing.T) {
	delivered := t.TempDir()
	t.Setenv("CHARLY_PROJECT_DIR", delivered)

	here := t.TempDir()
	got, err := projectDirFor(here)
	if err != nil {
		t.Fatalf("projectDirFor(existing dir): %v", err)
	}
	if got != here {
		t.Errorf("a Dir that exists here must be used as given: got %q want %q", got, here)
	}

	// The foreign Dir is the controller's own path; on this venue it does not exist.
	foreign := filepath.Join(t.TempDir(), "controller-only", "charly")
	got, err = projectDirFor(foreign)
	if err != nil {
		t.Fatalf("projectDirFor(foreign dir): %v", err)
	}
	if got != delivered {
		t.Errorf("a foreign Dir must resolve to the DELIVERED project: got %q want %q", got, delivered)
	}

	// Without a delivered project, the fallback is the working directory.
	t.Setenv("CHARLY_PROJECT_DIR", "")
	got, err = projectDirFor(foreign)
	if err != nil {
		t.Fatalf("projectDirFor(foreign dir, no env): %v", err)
	}
	if cwd, _ := os.Getwd(); got != cwd {
		t.Errorf("without a delivered project the Dir must be the cwd: got %q want %q", got, cwd)
	}
}
