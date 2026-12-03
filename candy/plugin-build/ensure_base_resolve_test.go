package build

import (
	"strings"
	"testing"

	"github.com/opencharly/spec/spec"
)

// ensure_base_resolve_test.go — plugin-build#61: `box build debian` (base `debian:13`) waited forever on
// its own image lock, because the external base was never pulled and was mapped onto the box being
// built. These pin the three rules that close it.

func debianProject(registry string) *spec.Config {
	cfg := &spec.Config{Box: spec.BoxMap{
		"debian":         spec.EncodeBox(spec.BoxConfig{Base: "debian:13"}),
		"debian-builder": spec.EncodeBox(spec.BoxConfig{Base: "debian"}),
	}}
	if registry != "" {
		cfg.Default = &spec.DocumentDefault{ImageRegistry: spec.ImageRegistry(registry)}
	}
	return cfg
}

// An external image that is not a box of this project is pulled AS WRITTEN — before, "" skipped the
// pull entirely. A box key still resolves to the box's registry ref.
func TestResolveImageRef_AnExternalImageIsPulledAsWritten(t *testing.T) {
	cfg := debianProject("ghcr.io/opencharly")
	if got := resolveImageRefPlugin("debian:13", cfg); got != "debian:13" {
		t.Fatalf("resolveImageRefPlugin(debian:13) = %q, want it pulled as written", got)
	}
	if got := resolveImageRefPlugin("debian", cfg); !strings.HasPrefix(got, "ghcr.io/opencharly/debian") {
		t.Fatalf("resolveImageRefPlugin(debian) = %q, want the box's own registry ref", got)
	}
}

// The build fallback maps a ref onto a box only when the ref NAMES the box: its bare key or its own
// published repository. An external image that merely shares the leaf is not that box.
func TestBuildableShortName_OnlyARefThatNamesTheBox(t *testing.T) {
	cfg := debianProject("ghcr.io/opencharly")
	cases := map[string]string{
		"debian":                             "debian", // the bare box key
		"ghcr.io/opencharly/debian:2026.1.1": "debian", // the box's own published ref
		"ghcr.io/opencharly/debian":          "debian",
		"debian:13":                          "", // Docker Hub's library/debian, NOT the box
		"docker.io/library/debian:13":        "",
		"quay.io/someone/debian:13":          "",
		"localhost:5000/debian":              "",
	}
	for ref, want := range cases {
		if got := buildableShortNamePlugin(ref, cfg); got != want {
			t.Errorf("buildableShortNamePlugin(%q) = %q, want %q", ref, got, want)
		}
	}
}

// A registry-less project publishes no box (DESIGN D-CANDY-10), so no ref names one: `debian:13`
// is never mapped onto the box `debian` even though the leaf matches.
func TestBuildableShortName_ARegistryLessProjectPublishesNoBox(t *testing.T) {
	cfg := debianProject("")
	if got := publishedRepository(cfg, "debian"); got != "" {
		t.Errorf("publishedRepository(registry-less) = %q, want \"\" (no box is published)", got)
	}
	if got := buildableShortNamePlugin("debian:13", cfg); got != "" {
		t.Errorf("buildableShortNamePlugin(debian:13, registry-less) = %q, want \"\"", got)
	}
	if got := buildableShortNamePlugin("debian", cfg); got != "debian" {
		t.Errorf("buildableShortNamePlugin(debian, registry-less) = %q, want the bare box key", got)
	}
}

// A box can never be its own base — the explicit invariant, stated where the build would start, so
// no mapping rule can reach it.
func TestSelfBase_ABoxCannotBeItsOwnBase(t *testing.T) {
	err := selfBaseError("debian:13", "debian", "debian")
	if err == nil || !strings.Contains(err.Error(), "cannot be its own base") {
		t.Fatalf("selfBaseError = %v, want the self-base refusal", err)
	}
	if err := selfBaseError("debian", "debian", "debian-builder"); err != nil {
		t.Fatalf("a box based on a DIFFERENT box was refused: %v", err)
	}
	if err := selfBaseError("debian:13", "debian", ""); err != nil {
		t.Fatalf("the build:ensure word (no self) was refused: %v", err)
	}
}

// A digest-pinned ref names its repository, not a leaf with the digest glued on: the last colon of
// `cachyos-v3@sha256:<hex>` is inside the digest, so the tag strip alone left the leaf as
// `cachyos-v3@sha256` (opencharly/spec#470). The box's own ref pinned by digest still names the box.
func TestBuildableShortName_ADigestRefNamesItsRepository(t *testing.T) {
	cfg := &spec.Config{Box: spec.BoxMap{"cachyos-v3": spec.EncodeBox(spec.BoxConfig{})}}
	cfg.Default = &spec.DocumentDefault{ImageRegistry: "ghcr.io/opencharly"}
	const digest = "@sha256:f50fa29540b3de01845f908202c91e4cddc7d1cdaac1b25ad33332afba94184b"
	cases := map[string]string{
		"docker.io/cachyos/cachyos-v3" + digest:           "",           // upstream, not the box
		"ghcr.io/opencharly/cachyos-v3" + digest:          "cachyos-v3", // the box's own repository
		"ghcr.io/opencharly/cachyos-v3:2026.1.1" + digest: "cachyos-v3", // tag AND digest
	}
	for ref, want := range cases {
		if got := buildableShortNamePlugin(ref, cfg); got != want {
			t.Errorf("buildableShortNamePlugin(%q) = %q, want %q", ref, got, want)
		}
	}
}

// An external base on a project whose namespace graph is CYCLIC (an import back-edge) must resolve
// to "no box" and return — before spec v0.2026335.2321 the leaf walk recursed until the process died
// with `fatal error: stack overflow` (opencharly/spec#470).
func TestBuildableShortName_TerminatesOnACyclicNamespaceGraph(t *testing.T) {
	a := &spec.Config{Box: spec.BoxMap{"cachyos": spec.EncodeBox(spec.BoxConfig{})}}
	b := &spec.Config{Box: spec.BoxMap{"whisper": spec.EncodeBox(spec.BoxConfig{})}}
	a.Namespaces = map[string]*spec.Config{"pw": b}
	b.Namespaces = map[string]*spec.Config{"cachy": a}
	root := &spec.Config{Box: spec.BoxMap{"app": spec.EncodeBox(spec.BoxConfig{})}, Namespaces: map[string]*spec.Config{"cachy": a}}
	for _, ref := range []string{
		"quay.io/archlinux/archlinux:base-20260719.0.558306",
		"docker.io/cachyos/cachyos-v3@sha256:f50fa29540b3de01845f908202c91e4cddc7d1cdaac1b25ad33332afba94184b",
	} {
		if got := buildableShortNamePlugin(ref, root); got != "" {
			t.Errorf("buildableShortNamePlugin(%q) = %q, want \"\" (an upstream base is no box)", ref, got)
		}
	}
}

// A box is published under its OWNING document's effective `default.image_registry` and its name
// in that document (DESIGN D-CANDY-10): nothing else names where it is published, so a namespaced
// box takes its namespace's registry, not the importer's. (A box has no registry of its own:
// opencharly/spec#508 retires #Box.registry, so the type system guards that arm.)
func TestPublishedRepository_IsTheOwningDocumentsImageRegistry(t *testing.T) {
	sub := &spec.Config{
		Default: &spec.DocumentDefault{ImageRegistry: "ghcr.io/sub"},
		Box:     spec.BoxMap{"widget": spec.EncodeBox(spec.BoxConfig{Base: "debian:13"})},
	}
	root := &spec.Config{
		Default: &spec.DocumentDefault{ImageRegistry: "ghcr.io/root"},
		Box: spec.BoxMap{
			"debian": spec.EncodeBox(spec.BoxConfig{Base: "debian:13"}),
		},
		Namespaces: map[string]*spec.Config{"sub": sub},
	}
	cases := map[string]string{
		"debian":     "ghcr.io/root/debian",
		"sub.widget": "ghcr.io/sub/widget",
		"absent":     "",
	}
	for box, want := range cases {
		if got := publishedRepository(root, box); got != want {
			t.Errorf("publishedRepository(%q) = %q, want %q", box, got, want)
		}
	}
}

// A box's pull ref is its published repository: the owning document's `default.image_registry`
// (D-CANDY-10). The box names are unique to this test so no image in the host's local store can
// answer for them (kit.ResolveShellImageRef first probes the local store for the newest CalVer).
func TestResolveImageRef_IsTheOwningDocumentsImageRegistry(t *testing.T) {
	sub := &spec.Config{
		Default: &spec.DocumentDefault{ImageRegistry: "ghcr.invalid/ddef-sub"},
		Box:     spec.BoxMap{"ddef-probe-widget": spec.EncodeBox(spec.BoxConfig{Base: "debian:13"})},
	}
	root := &spec.Config{
		Default:    &spec.DocumentDefault{ImageRegistry: "ghcr.invalid/ddef-root"},
		Box:        spec.BoxMap{"ddef-probe-app": spec.EncodeBox(spec.BoxConfig{Base: "debian:13"})},
		Namespaces: map[string]*spec.Config{"sub": sub},
	}
	cases := map[string]string{
		"ddef-probe-app":        "ghcr.invalid/ddef-root/ddef-probe-app",
		"sub.ddef-probe-widget": "ghcr.invalid/ddef-sub/ddef-probe-widget",
	}
	for ref, want := range cases {
		if got := resolveImageRefPlugin(ref, root); got != want {
			t.Errorf("resolveImageRefPlugin(%q) = %q, want %q", ref, got, want)
		}
	}
}
