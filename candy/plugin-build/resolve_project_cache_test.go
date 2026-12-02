package build

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/opencharly/spec/cache"
	"github.com/opencharly/spec/spec"
)

// resolve_project_cache_test.go — the persistent resolved-project cache. Each
// test FAILS without its behavior.

// probeReq is the plain unwidened request for a dir: the shape `charly status` resolves with.
func probeReq(dir string) spec.ResolvedProjectRequest {
	return spec.ResolvedProjectRequest{Dir: dir}
}

func TestProjectCacheRoundTrip(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHARLY_CACHE_DIR", t.TempDir())
	store, key := projectCacheKey(dir, probeReq(dir))
	rp := &spec.ResolvedProject{Candies: map[string]spec.CandyView{"probe": {}}}
	if err := writeProjectCache(store, key, rp); err != nil {
		t.Fatalf("writeProjectCache: %v", err)
	}
	got, ok := readProjectCache(store, key)
	if !ok {
		t.Fatal("readProjectCache: cache miss after write")
	}
	if _, has := got.Candies["probe"]; !has {
		t.Fatalf("readProjectCache: got %+v", got)
	}
	// A different key is a cache miss.
	if _, ok := readProjectCache(store, "other"); ok {
		t.Fatal("readProjectCache: different key should miss")
	}
}

// TestProjectCacheServedRegardlessOfAge proves the content-addressing contract: NO time validity.
// A very old entry is served while its key is present; only a CHANGED input (a new key) misses.
func TestProjectCacheServedRegardlessOfAge(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHARLY_CACHE_DIR", t.TempDir())
	store, key := projectCacheKey(dir, probeReq(dir))
	if err := writeProjectCache(store, key, &spec.ResolvedProject{Candies: map[string]spec.CandyView{"v1": {}}}); err != nil {
		t.Fatal(err)
	}
	// Backdate the RECLAMATION stamp by a year; the entry must still be served.
	e, ok := store.Get(key)
	if !ok {
		t.Fatal("entry missing after write")
	}
	e.Resolved = time.Now().AddDate(-1, 0, 0)
	if err := store.PutEntry(key, e); err != nil {
		t.Fatal(err)
	}
	if _, ok := readProjectCache(store, key); !ok {
		t.Fatal("a present key must be served regardless of age (no TTL)")
	}
}

// TestProjectCacheKeyIncludesDiscoveredManifests is the RCA 2026.257 regression guard. The eval
// lane RENDERS a per-PR bed into a discover root (pr-beds/) DURING its run; the former key hashed
// only the top-level charly.yml, so once the first lane cached a skeleton envelope (before the
// beds existed) every later lane was served that stale envelope and its bed entity was absent
// from Deploy[entity] -> `charly check run: no entity "check-omarchy-pr-<N>-vm"`. The key MUST
// change when a discovered manifest's content is added or changed.
func TestProjectCacheKeyIncludesDiscoveredManifests(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHARLY_DEPLOY_CONFIG", filepath.Join(dir, "deploy.yml"))
	// a project whose discover root is pr-beds/
	if err := os.WriteFile(filepath.Join(dir, spec.UnifiedFileName),
		[]byte("version: 2026.240.1943\ndiscover:\n  - path: pr-beds\n    recursive: true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, before := projectCacheKey(dir, probeReq(dir))

	// render a bed AFTER the first resolve (the lane's mid-run render)
	if err := os.MkdirAll(filepath.Join(dir, "pr-beds", "pr-10129"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pr-beds", "pr-10129", spec.UnifiedFileName),
		[]byte("version: 2026.240.1943\ncheck-omarchy-pr-10129-vm:\n  vm:\n    from: golden\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, after := projectCacheKey(dir, probeReq(dir))
	if before == after {
		t.Fatal("a NEW discovered manifest did not change the key — the cache would serve a stale envelope (the `no entity` bug)")
	}

	// and a CONTENT change to that bed must re-key too
	if err := os.WriteFile(filepath.Join(dir, "pr-beds", "pr-10129", spec.UnifiedFileName),
		[]byte("version: 2026.240.1943\ncheck-omarchy-pr-10129-vm:\n  vm:\n    from: golden-2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, changed := projectCacheKey(dir, probeReq(dir))
	if after == changed {
		t.Fatal("a CHANGED discovered manifest did not change the key")
	}
}

// TestProjectCacheKeyFailsClosedOnUnreadableManifest proves the fail-closed contract: if the
// manifest set cannot be fully enumerated, the key is empty, so the caller never reads (or writes)
// a digest that could omit a manifest and serve a stale HIT.
func TestProjectCacheKeyFailsClosedOnUnreadableManifest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHARLY_DEPLOY_CONFIG", filepath.Join(dir, "deploy.yml"))
	t.Setenv("CHARLY_CACHE_DIR", t.TempDir())
	sub := filepath.Join(dir, "pr-beds", "pr-1")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, spec.UnifiedFileName), []byte("version: 2026.240.1943\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bed := filepath.Join(sub, spec.UnifiedFileName)
	if err := os.WriteFile(bed, []byte("version: 2026.240.1943\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, key := projectCacheKey(dir, probeReq(dir)); key == "" {
		t.Fatal("a fully-enumerable tree must produce a key")
	}
	// Make the manifest unreadable (mode 000); on a non-root test runner the read fails.
	if err := os.Chmod(bed, 0o000); err != nil {
		t.Skip("chmod unsupported")
	}
	t.Cleanup(func() { _ = os.Chmod(bed, 0o644) })
	if os.Geteuid() == 0 {
		t.Skip("running as root — mode 000 is still readable")
	}
	store, key := projectCacheKey(dir, probeReq(dir))
	if key != "" {
		t.Fatalf("an unreadable manifest must yield an EMPTY key (fail closed), got %q", key)
	}
	// The caller contract: read MISSES and write is a no-op, so the un-enumerable
	// tree resolves fresh and never hits a possibly-stale entry or errors.
	if _, ok := readProjectCache(store, key); ok {
		t.Fatal("an empty key must always MISS (never serve a stale entry)")
	}
	if err := writeProjectCache(store, key, &spec.ResolvedProject{Candies: map[string]spec.CandyView{"v1": {}}}); err != nil {
		t.Fatalf("writeProjectCache with an empty key must be a no-op, got %v", err)
	}
	if store.Len() != 0 {
		t.Fatalf("an empty-key write must not create a cache entry (len=%d)", store.Len())
	}
}

// writeProbeProject drops a minimal manifest so projectCacheKey hashes real content rather than
// taking its read-error branch.
func writeProbeProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, spec.UnifiedFileName), []byte("version: 2026.240.1943\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestProjectCacheKeySeparatesScanScope is the regression guard for the add_candy envelope defect:
// the key must separate resolves whose scan SCOPE differs, because those produce different
// envelopes. Keyed on charly.yml + dir alone (the shape this replaces), every case below collides
// and a widened resolve is served an envelope that never scanned its ref — which is exactly how
// `candy "@github.com/opencharly/plugin-quickshell/candy/plugin-quickshell" not in
// resolved-project envelope` reached a correct bed.
func TestProjectCacheKeySeparatesScanScope(t *testing.T) {
	dir := writeProbeProject(t)
	qs := "@github.com/opencharly/plugin-quickshell/candy/plugin-quickshell:v2026.243.1516"
	wl := "@github.com/opencharly/plugin-wl/candy/plugin-wl:v2026.243.1212"

	base := spec.ResolvedProjectRequest{Dir: dir}
	_, baseKey := projectCacheKey(dir, base)

	for _, tc := range []struct {
		name string
		req  spec.ResolvedProjectRequest
	}{
		{"one add_candy ref", spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: qs}}}},
		{"a different add_candy ref", spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: wl}}}},
		{"include disabled", spec.ResolvedProjectRequest{Dir: dir, IncludeDisabled: true}},
		{"requested boxes", spec.ResolvedProjectRequest{Dir: dir, RequestedBoxes: []string{"some-box"}}},
		{"local superproject", spec.ResolvedProjectRequest{Dir: dir, LocalSuperproject: true}},
	} {
		if _, got := projectCacheKey(dir, tc.req); got == baseKey {
			t.Errorf("%s: key collides with the unwidened resolve (%q) — the cache would serve an envelope resolved for a different scan", tc.name, got)
		}
	}

	// Two DIFFERENT widenings must not collide with each other either.
	_, kq := projectCacheKey(dir, spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: qs}}})
	_, kw := projectCacheKey(dir, spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: wl}}})
	if kq == kw {
		t.Error("two different add_candy refs share a cache key")
	}
}

// TestProjectCacheKeyOrderIndependent: the same scan requested in a different order is the same
// scan, and must reuse the entry instead of re-resolving the whole project.
func TestProjectCacheKeyOrderIndependent(t *testing.T) {
	dir := writeProbeProject(t)
	a := spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: "@a/candy/a:v1"}, {Ref: "@b/candy/b:v2"}}, RequestedBoxes: []string{"x", "y"}}
	b := spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: "@b/candy/b:v2"}, {Ref: "@a/candy/a:v1"}}, RequestedBoxes: []string{"y", "x"}}
	_, ka := projectCacheKey(dir, a)
	_, kb := projectCacheKey(dir, b)
	if ka != kb {
		t.Errorf("reordering the same scope changed the key:\n  %q\n  %q", ka, kb)
	}

	// A ref's SCOPE is part of its identity (spec.ExtraCandyRef carries it), so the SAME candy ref
	// requested from two different boxes is two different scans and must not share an entry — the
	// #739 constant-scope collision.
	_, kboxA := projectCacheKey(dir, spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: "@a/candy/a:v1", Scope: spec.BoxScope("box-a")}}})
	_, kboxB := projectCacheKey(dir, spec.ResolvedProjectRequest{Dir: dir, ExtraCandyRefs: []spec.ExtraCandyRef{{Ref: "@a/candy/a:v1", Scope: spec.BoxScope("box-b")}}})
	if kboxA == kboxB {
		t.Error("the same candy ref from two different box scopes shares a cache key")
	}
}

// TestProjectCacheHoldsConcurrentScopes proves the on-disk cache keeps one entry PER scope: a
// deploy compiling several add_candy refs must not have each write evict the last, or every ref
// after the first re-resolves the entire project.
func TestProjectCacheHoldsConcurrentScopes(t *testing.T) {
	t.Setenv("CHARLY_CACHE_DIR", t.TempDir())
	store := openProjectCacheStore()
	unwidened := &spec.ResolvedProject{Candies: map[string]spec.CandyView{"plugin-wl": {}}}
	widened := &spec.ResolvedProject{Candies: map[string]spec.CandyView{"plugin-wl": {}, "plugin-quickshell": {}}}

	if err := writeProjectCache(store, "scope-unwidened", unwidened); err != nil {
		t.Fatal(err)
	}
	if err := writeProjectCache(store, "scope-widened", widened); err != nil {
		t.Fatal(err)
	}

	got, ok := readProjectCache(store, "scope-widened")
	if !ok {
		t.Fatal("the widened entry was evicted by the unwidened write")
	}
	if _, has := got.Candies["plugin-quickshell"]; !has {
		t.Error("the widened entry lost its add_candy-only candy")
	}
	if got, ok := readProjectCache(store, "scope-unwidened"); !ok || len(got.Candies) != 1 {
		t.Error("the unwidened entry did not survive the widened write")
	}
	if _, ok := readProjectCache(store, "scope-never-written"); ok {
		t.Error("an unknown scope was served a cached envelope")
	}
}

// TestProjectCacheEvictsOldest proves the store stays bounded: the ArtifactStore's own
// OpenLayoutLimited prune reclaims the oldest entry beyond projectCacheEntries.
func TestProjectCacheEvictsOldest(t *testing.T) {
	t.Setenv("CHARLY_CACHE_DIR", t.TempDir())
	store := cache.OpenLayoutLimited(t.TempDir(), projectCacheEntries)
	base := time.Now().Add(-time.Hour)
	// Write projectCacheEntries+2 entries with ascending resolution times.
	keys := make([]string, 0, projectCacheEntries+2)
	for i := 0; i < projectCacheEntries+2; i++ {
		k := fmt.Sprintf("scope-%02d", i)
		keys = append(keys, k)
		if err := store.PutEntry(k, cache.Entry{Payload: []byte(`{}`), Resolved: base.Add(time.Duration(i) * time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	if store.Len() > projectCacheEntries {
		t.Fatalf("store holds %d entries, want <= %d", store.Len(), projectCacheEntries)
	}
	if _, ok := store.Get(keys[0]); ok {
		t.Error("the oldest entry must be reclaimed")
	}
	if _, ok := store.Get(keys[len(keys)-1]); !ok {
		t.Error("the newest entry must survive")
	}
}

// standInResolver makes id the resolving binary's identity for the rest of the test.
func standInResolver(t *testing.T, id string) {
	t.Helper()
	prev := resolverIdentityFn
	resolverIdentityFn = func() string { return id }
	resolverIdentityOnce = sync.Once{}
	t.Cleanup(func() {
		resolverIdentityFn = prev
		resolverIdentityOnce = sync.Once{}
	})
}

// TestProjectCacheIsPerResolver proves the key carries the RESOLVER (opencharly/plugin-build#77):
// one unchanged project resolved by two different binaries is two entries, so a newer build never
// reads the envelope an older one cached (the D-PUB build was served a pre-D-PUB envelope with no
// endpoints). An unidentifiable resolver gets no key at all: never cached, never read.
func TestProjectCacheIsPerResolver(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CHARLY_CACHE_DIR", t.TempDir())

	standInResolver(t, "resolver-old")
	store, oldKey := projectCacheKey(dir, probeReq(dir))
	if oldKey == "" {
		t.Fatal("an identified resolver must get a key")
	}
	if err := writeProjectCache(store, oldKey, &spec.ResolvedProject{Candies: map[string]spec.CandyView{"old": {}}}); err != nil {
		t.Fatalf("writeProjectCache: %v", err)
	}

	standInResolver(t, "resolver-new")
	_, newKey := projectCacheKey(dir, probeReq(dir))
	if newKey == oldKey {
		t.Fatalf("two resolvers share one key %q: the newer build reads the older envelope", newKey)
	}
	if _, ok := readProjectCache(store, newKey); ok {
		t.Fatal("the newer resolver was served the older resolver's envelope")
	}

	standInResolver(t, "")
	if _, key := projectCacheKey(dir, probeReq(dir)); key != "" {
		t.Fatalf("an unidentifiable resolver must not cache, got key %q", key)
	}
}

// TestResolverIdentityIsTheExecutableDigest: the real identity is a non-empty content digest of
// the running test binary, stable across calls.
func TestResolverIdentityIsTheExecutableDigest(t *testing.T) {
	a, b := resolverIdentityFn(), resolverIdentityFn()
	if len(a) != 64 || a != b {
		t.Fatalf("resolver identity = %q / %q, want one stable sha256 hex digest", a, b)
	}
}
