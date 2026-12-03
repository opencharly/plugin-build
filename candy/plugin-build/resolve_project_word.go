package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/opencharly/sdk/deploykit"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/buildkit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/spec/cache"
	"github.com/opencharly/spec/proc"
	"github.com/opencharly/spec/spec"
)

// resolve_project_word.go — the `build:project` word (#55 step3 unit 3b): the PLUGIN-SIDE
// replacement for charly core's now-deleted resolved-project host seam
// (charly/resolved_project_host.go's hostBuildResolvedProject/buildResolvedProjectFromDir). The
// ~8 external consumers (candy/plugin-box, plugin-fleet ×2, plugin-check, plugin-preempt,
// plugin-installstep, plugin-status, plugin-substrate) that used to reach that now-deleted host
// seam directly now call
// `exec.InvokeProvider(ctx, "build", "project", sdk.OpResolve, reqJSON, nil, ...)` instead — a
// class-generic word on the EXISTING `build` provider (candy/plugin-build already owns this exact
// resolve, box/generate, ensure, pkg), reached over the EXISTING plugin↔plugin InvokeProvider
// peer-dispatch. No new seam invented (F11).
//
// BYTE-FOR-BYTE RELOCATION (cutover-policy "relocation step-sequence PARITY"): this deliberately
// mirrors the DELETED host projector's exact steps — load, vocab, scan, resolve boxes, project the
// envelope — and DELIBERATELY OMITS render-prep (dg.RenderPrepAll), unlike resolveBuildEngine's
// (this package's build:box/build:generate resolve) full pipeline. The current host projector
// never render-prepped ROOT boxes either (only namespaced ones — formerly via the deleted
// host namespaced-box fill's own tempGen.toDeploykit().RenderPrepBox, now via the plugin-side
// namespace walk's deploykit.FillNamespaceBoxViews (resolve_legs.go) — an existing,
// UNTOUCHED asymmetry tracked separately as task #69). Changing that asymmetry here would smuggle
// a behavior change into a pure boundary move — forbidden by the parity requirement.
func resolveProjectEnvelope(ctx context.Context, ex *sdk.Executor, req spec.ResolvedProjectRequest) (spec.ResolvedProject, error) {
	dir := req.Dir
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return spec.ResolvedProject{}, err
		}
		dir = cwd
	}

	// Persistent cache: the project load (LoadUnified over the full import
	// closure) is the dominant cost of `charly status` (measured ~4.4s + GC
	// pressure per load, and the status fan-out loads it once per collector).
	// The key is a CONTENT address over every resolve input (charly.yml + the
	// discovered manifests + the scan scope), so there is NO time validity: an
	// unchanged project is served however old the entry is, and a changed input
	// is a new key -> an immediate miss that re-fetches with user feedback. The
	// LIVE container state (podman ps) is never cached.
	cacheStore, key := projectCacheKey(dir, req)
	if key != "" {
		if rp, ok := readProjectCache(cacheStore, key); ok {
			return *rp, nil
		}
	}
	fmt.Fprintf(os.Stderr, "charly: resolving project (first run — may take a moment)...\n")

	// LocalSuperproject runs the resolve under the self-superproject override pair (a compiled-in
	// plugin shares the host's OS process/environment, so os.Setenv here is visible to the SAME
	// per-call ensureRepoLeg EnsureRepoDownloaded call that reads CHARLY_REPO_OVERRIDE). The value
	// is effectiveRepoOverride's — the SAME value projectCacheKey keyed this resolve under. Used
	// today by candy/plugin-check/checkproject.go.
	if req.LocalSuperproject {
		restore := setRepoOverride(effectiveRepoOverride(dir, req))
		defer restore()
	}

	uf, ok, err := loaderkit.LoadUnifiedViaExecutor(ctx, ex, dir)
	if err != nil {
		return spec.ResolvedProject{}, err
	}
	if !ok || uf == nil {
		// Project-less directory → empty envelope (the SAME empty-project contract the deleted
		// buildResolvedProjectFromDir/loadProjectForResolve honoured).
		return spec.ResolvedProject{}, nil
	}
	cfg := uf.ProjectConfig()

	distroCfg := loaderkit.ProjectDistroConfig(uf, resolveDistroLeg(ctx, ex))
	builderCfg := loaderkit.ProjectBuilderConfig(uf)
	initCfg := loaderkit.ProjectInitConfig(uf, resolveInitLeg(ctx, ex))

	// SCAN: threads req VERBATIM (Dir/IncludeDisabled/ExtraCandyRefs) — unlike resolveBuildEngine's
	// own scan (which hardcodes ExtraCandyRefs: nil, since build/generate never widens the scan),
	// the deleted host projector DID thread ExtraCandyRefs through ScanAllCandyWithConfigOpts, so
	// this must too (candy/plugin-installstep + plugin-fleet both rely on it for add_candy: refs).
	localScanned, err := scanLocalLeg(ctx, ex, uf, dir, distroCfg)
	if err != nil {
		return spec.ResolvedProject{}, err
	}
	layers, err := loaderkit.ScanCandyFromLocal(localScanned, initCfg, scanSeamsLeg(ctx, ex, req, cfg, distroCfg, stderrWarn))
	if err != nil {
		return spec.ResolvedProject{}, err
	}

	// No build-time plugin CONNECT, no pre-build VALIDATE gate — the deleted host projector never
	// ran either (those are resolveBuildEngine-only, for the actual build/generate drive).

	calver := buildkit.ComputeCalVer()

	// preResolvedBoxes=nil: a FRESH per-box ResolveBox loop, no render-prep — byte-identical to the
	// deleted host projector's own fresh resolve (never fed pre-rendered boxes).
	rp, err := projectResolvedProjectLeg(ctx, ex, cfg, layers, uf, distroCfg, builderCfg, initCfg, dir, uf.Version, calver, req.IncludeDisabled, nil, deploykit.OwnedContentSource{}, nil)
	if err != nil {
		return spec.ResolvedProject{}, err
	}

	// Primaries: the SAME registry-derived D-fact snapshot the deleted host projector filled via
	// loaderThreaded().Primaries — reached here through the ALREADY-EXISTING "loader-threaded"
	// HostBuild leg via loaderkit.LoaderThreadedViaExecutor (no new seam).
	rp.Primaries = loaderkit.LoaderThreadedViaExecutor(ctx, ex).Primaries

	if key != "" {
		_ = writeProjectCache(cacheStore, key, rp)
	}
	return *rp, nil
}

// projectCacheEntries bounds the on-disk cache. The key carries the request's scan SCOPE, so one
// project legitimately has several live entries at once — an unwidened `charly status` resolve
// plus one per add_candy: ref a deploy compiles. A handful covers that; the oldest is evicted.
const projectCacheEntries = 16

// projectCacheKey returns the resolved-project cache STORE + a content key over EVERY input the
// resolve consumes: (1) the top-level charly.yml bytes, (2) the CONTENT of every discovered
// manifest (the discover: roots), (3) the request's scan-widening scope, and (4) the project dir.
//
// (2) is the RCA 2026.257 fix. The discover: roots hold the entities the resolve folds in — for
// eval-omarchy that is pr-beds/**, where the eval lane RENDERS a per-PR bed DURING its run. The
// former key hashed only charly.yml, so once the first lane cached a skeleton envelope (before the
// beds existed), every later lane was served that stale envelope for the 5-minute TTL and its bed
// entity was absent from Deploy[entity] -> `charly check run: no entity "check-omarchy-pr-<N>-vm"`.
// (Reproduced: with pr-beds/ moved away, resolve+status cached 0 pr-beds; restoring 32 bed files
// left the cache still reporting 0 — the charly.yml-only key never saw the tree.) Hashing the
// discovered manifests' bytes means a rendered bed changes the key -> an immediate miss -> the
// fresh resolve sees it. There is no TTL dependency left in the key's correctness.
//
// The scan-widening fields are part of the key because they change the envelope's CONTENTS.
// ExtraCandyRefs (a deploy's add_candy: refs) is the ONLY way a host-side plugin candy that no
// image closure reaches enters rp.Candies at all — refs_collect.go's own comment records that as a
// fixed regression. Keying without it re-opened the same hole one layer up: a resolve widened for
// one ref was served an envelope cached for a DIFFERENT widening, and the compile then failed with
// `candy "..." not in resolved-project envelope`. Measured on distro-omarchy's
// check-omarchy-desktop-vm, where the plugin-wl pin MASKED it — plugin-wl is also reachable
// through pod-hyprland's image closure, so it sat in the unwidened envelope anyway — while the
// plugin-quickshell pin, reachable ONLY through add_candy, was absent from all 167 cached candies.
//
// LocalSuperproject belongs here for the same reason: it applies a CHARLY_REPO_OVERRIDE around the
// resolve, so it decides whether refs resolve from the local superproject or from the fetch cache.
//
// (5) The EFFECTIVE CHARLY_REPO_OVERRIDE (the operator's env value plus, under LocalSuperproject,
// the self-superproject pair) and the manifest content of every tree it redirects a repo to. The
// resolve reads that env value INSIDE EnsureRepoDownloaded, so it is a resolve input like any
// other: keyed without it, an override run was served an envelope cached for the pinned tags and
// a pinned run was served the uncommitted override tree (opencharly/plugin-build#83, measured on
// charly's check-k8s-deploy: the deploy walked the pinned vm-k3s-server while its checks read the
// override). The override trees are mutable working copies, so their manifests are hashed exactly
// like the project's own; an override tree that cannot be enumerated makes the resolve
// un-cacheable.
//
// The cache is the shared `spec/cache` ArtifactStore (an OCI Image Layout, spec#148), so every
// resolved-project entry is a content-addressed manifest and the store's own prune bounds it. An
// inert store (no config dir) makes every read a miss and every write a no-op, so the caller never
// caches.
func projectCacheKey(dir string, req spec.ResolvedProjectRequest) (*cache.Layout, string) {
	store := openProjectCacheStore()

	// Sorted before joining: the same scope requested in a different ORDER is the same scan, and
	// must hit the same entry rather than resolving the whole project a second time.
	// A ref's SCOPE is part of its identity (ExtraCandyRef carries it), so it is part of the key:
	// the same candy ref requested from two different scopes is two different scans.
	extra := make([]string, 0, len(req.ExtraCandyRefs))
	for _, ec := range req.ExtraCandyRefs {
		extra = append(extra, ec.Ref+"\x00"+ec.Scope)
	}
	sort.Strings(extra)
	boxes := append([]string(nil), req.RequestedBoxes...)
	sort.Strings(boxes)
	scope := fmt.Sprintf("extra=%s|boxes=%s|disabled=%t|super=%t",
		strings.Join(extra, ","), strings.Join(boxes, ","),
		req.IncludeDisabled, req.LocalSuperproject)

	resolver := resolverIdentity()
	if resolver == "" {
		// The resolving binary cannot be identified, so an entry it wrote could be read by a
		// different resolver: do NOT cache (fail-closed, like an un-enumerable tree).
		return store, ""
	}
	h := sha256.New()
	if !projectManifestsDigest(h, dir) {
		// The manifest set could not be fully enumerated — the tree cannot be
		// content-addressed, so do NOT cache (an unconditional miss: never read a
		// possibly-stale entry, never write a digest that omits a manifest).
		return store, ""
	}
	if !repoOverrideDigest(h, effectiveRepoOverride(dir, req)) {
		// An override tree could not be resolved or enumerated: fail closed, as above.
		return store, ""
	}
	return store, dir + "|" + hex.EncodeToString(h.Sum(nil)) + "|" + scope + "|resolver=" + resolver
}

// resolverIdentityFn is the resolving binary's identity: the content digest of the running
// executable (the charly binary when this plugin is compiled in, the plugin's own binary when it
// serves out-of-process). The key carries it because an envelope is a function of the RESOLVER as
// much as of the project: its sdk loaderkit projection, its spec schema and the migration engine
// that rewrote the remote caches it read (opencharly/plugin-build#77 — a D-PUB build was served
// the endpoint-less envelope a pre-D-PUB build had cached). The executable's content, not its build
// info, because a dev build's replaced modules report only their required version, so two builds
// with different plugin source carry identical build info. Hashing the binary costs ~30 ms once
// per process. A var so a test can stand in two resolvers.
var resolverIdentityFn = func() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	f, err := os.Open(exe)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

var (
	resolverIdentityOnce  sync.Once
	resolverIdentityValue string
)

// resolverIdentity is resolverIdentityFn, computed once per process.
func resolverIdentity() string {
	resolverIdentityOnce.Do(func() { resolverIdentityValue = resolverIdentityFn() })
	return resolverIdentityValue
}

// openProjectCacheStore opens the shared named `project` ArtifactStore, bounded to
// projectCacheEntries. An unresolvable cache dir yields an inert store (every lookup a miss, every
// write a no-op).
func openProjectCacheStore() *cache.Layout {
	dir, err := cache.StoreDir("project")
	if err != nil {
		return cache.OpenLayout("")
	}
	return cache.OpenLayoutLimited(dir, projectCacheEntries)
}

// projectManifestsDigest folds the CONTENT of every charly.yml manifest under the project root
// into the hash (RCA 2026.257). The former key hashed ONLY the top-level file, so a manifest that
// appears or changes DURING a run was invisible to it — the eval lane renders a per-PR bed into
// pr-beds/ mid-run, the first resolve cached a skeleton envelope, and every later resolve was
// served it ("charly check run: no entity").
//
// INTERPRETATION-FREE: it does NOT parse the `discover:` directive or model the resolve's input
// set. It hashes the raw bytes of every manifest file in the tree, using the ONE canonical skip
// rule the discover walk itself uses (kit.DiscoverSkipDir — the same predicate FindEntityDirs
// applies), so it never applies a rule the resolve does not. It is a superset of the resolve's
// LOCAL input (the declared discover roots) plus the top-level file; imported remote repos are
// covered by the top-level file's import pins. Cost is low (measured ~11ms over eval-omarchy's 41
// manifests / 319 KB, against the ~11s resolve it guards).
//
// FAIL-CLOSED: returns false if the tree could not be fully enumerated (a walk/ReadFile error on
// any entry). The caller then treats the project as un-cacheable and resolves fresh, so a manifest
// can never be silently dropped from the digest to produce a stale HIT. The walk uses only
// kit.DiscoverSkipDir — no candy-local path rule.
func projectManifestsDigest(h hash.Hash, dir string) bool {
	ok := true
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// Cannot enumerate this entry/subtree: mark un-cacheable and skip it so
			// the walk completes, but the digest will not be used.
			ok = false
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if path != dir && kit.DiscoverSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != spec.UnifiedFileName {
			return nil
		}
		rel, rerr := filepath.Rel(dir, path)
		if rerr != nil {
			ok = false
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			// a manifest the walk located but could not read: un-cacheable, never a
			// digest that looks like the file was absent.
			ok = false
			return nil
		}
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(b)
		_, _ = h.Write([]byte{0})
		return nil
	})
	return ok
}

// readProjectCache returns the cached resolved project for key, else (nil, false). A corrupt or
// absent entry is a cache miss. There is NO time validity: the key is a CONTENT address over every
// resolve input (charly.yml + the discovered manifests + the scan scope), so a changed input is a
// new key -> an immediate miss, and an unchanged input is served however old the entry is (the
// Docker content-address model). The ArtifactStore's entry Resolved stamp is kept for reclamation
// ordering only.
//
// FAIL-CLOSED: an empty key (the un-enumerable-tree signal from projectCacheKey) is a guaranteed
// miss, so a non-content-addressable tree can never serve a possibly-stale entry.
func readProjectCache(store *cache.Layout, key string) (*spec.ResolvedProject, bool) {
	if store == nil || key == "" {
		return nil, false
	}
	e, ok := store.Get(key)
	if !ok {
		return nil, false
	}
	var rp spec.ResolvedProject
	if !e.Decode(&rp) {
		return nil, false
	}
	return &rp, true
}

// writeProjectCache persists the resolved project under key (best-effort). The ArtifactStore's own
// bounded prune (OpenLayoutLimited) evicts the oldest entries — the key carries the scan scope, so
// one project legitimately holds several live entries at once.
//
// FAIL-CLOSED: an empty key writes NOTHING (the un-enumerable-tree signal — never create a cache
// entry a later read could serve without a content address).
func writeProjectCache(store *cache.Layout, key string, rp *spec.ResolvedProject) error {
	if store == nil || key == "" {
		return nil
	}
	raw, err := json.Marshal(*rp)
	if err != nil {
		return err
	}
	return store.Put(key, cache.Entry{Payload: raw})
}

// effectiveRepoOverride returns the CHARLY_REPO_OVERRIDE value a resolve for req runs under: the
// operator's env value, plus the self-superproject pair when req.LocalSuperproject applies it. The
// operator's entries stay FIRST, so an explicit override wins over the auto pair
// (proc.MergeRepoOverrides). It is the ONE computation both the cache key and the resolve use.
func effectiveRepoOverride(dir string, req spec.ResolvedProjectRequest) string {
	v := os.Getenv(proc.RepoOverrideEnv)
	if req.LocalSuperproject {
		v = proc.MergeRepoOverrides(v, proc.SelfSuperprojectOverridePair(dir))
	}
	return strings.TrimSpace(v)
}

// repoOverrideDigest folds an effective CHARLY_REPO_OVERRIDE value into the cache key: every pair
// IN ORDER (the first entry for a repo wins, so order is meaning, not noise), and the manifest
// digest of the tree each pair's repo resolves to through proc.RepoOverrideDir — the ONE parse the
// resolver itself uses. It returns false when an override cannot be resolved or its tree cannot be
// enumerated, so the caller fails closed. An empty value adds nothing, so a resolve without an
// override keys exactly as before.
func repoOverrideDigest(h hash.Hash, override string) bool {
	if override == "" {
		return true
	}
	for pair := range strings.SplitSeq(override, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		eq := strings.LastIndex(pair, "=")
		if eq < 0 {
			return false
		}
		treeDir, ok, err := proc.RepoOverrideDir(pair[:eq], override)
		if err != nil || !ok {
			return false
		}
		_, _ = fmt.Fprintf(h, "override\x00%s\x00%s\x00", pair, treeDir)
		if !projectManifestsDigest(h, treeDir) {
			return false
		}
	}
	return true
}

// setRepoOverride sets CHARLY_REPO_OVERRIDE for the duration of a resolve and returns the restore.
// An empty value changes nothing.
func setRepoOverride(value string) func() {
	if value == "" {
		return func() {}
	}
	old, had := os.LookupEnv(proc.RepoOverrideEnv)
	_ = os.Setenv(proc.RepoOverrideEnv, value)
	return func() {
		if had {
			_ = os.Setenv(proc.RepoOverrideEnv, old)
			return
		}
		_ = os.Unsetenv(proc.RepoOverrideEnv)
	}
}
