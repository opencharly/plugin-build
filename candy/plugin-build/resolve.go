package build

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/buildkit"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/spec/spec"
)

// resolve.go — the PLUGIN-SIDE build-engine RESOLVE (K3 build-engine, U6 — the bootstrap-critical
// inversion). candy/plugin-build runs the whole build-prep RESOLVE ITSELF (the full recipe the
// deleted host-side NewGenerator used to run, #55 step3 3-II), over the K1 loader reverse legs + a
// small `buildengine-*` host-leg family, reaching the host ONLY for what a sdk-only candy
// structurally cannot do:
//
//   - the config LOAD               → loaderkit.LoadUnifiedViaExecutor(ctx, ex, dir)  [K1, landed;
//                                     K3-W2 hoisted the per-candy LoaderExecutor copy into loaderkit]
//   - the local candy SCAN          → loaderkit.ProjectCandiesScanned, PLUGIN-SIDE (K-wave 2 cone
//                                     R1 A2 unit 3 — the caller already holds the loaded uf, and
//                                     the manifest parse relocated in unit 2)
//   - the remote candy FETCH fixpt  → loaderkit.ScanCandyFromLocal(seams): the collect-refs + repo
//                                     fetch legs run PLUGIN-SIDE (K-wave 2 cone R1 A2); only the
//                                     per-candy remote manifest scan still round-trips
//   - the build-time plugin CONNECT → HostBuild("buildengine-connect-plugins")  (registry M)
//   - the pre-build VALIDATE gate    → InvokeProvider(command:validate)  (plugin↔plugin)
//   - the `resource:` kind resolve   → InvokeProvider(kind:resource)  (plugin↔plugin, via loaderkit)
//   - the distro/init vocab resolve  → InvokeProvider(kind:distro|init)  (plugin↔plugin, via loaderkit)
//   - the host-fs PREP + user probe  → runHostFSPrep, PLUGIN-SIDE (cleanStaleBuildDirs /
//                                     writeContextIgnore / createRemoteCandyCopies /
//                                     resolveUserContext / ensureCharlyBinaryFresh). The companion
//                                     HostBuild("buildengine-prep") leg is DELETED (K-wave 2 cone
//                                     R1) — it only seeded a render-seam Generator cache that no
//                                     longer has any reader.
//
// Everything else — buildkit.ResolveAllBox / deploykit.ComputeIntermediates / GlobalCandyOrder /
// RenderPrepAll / ResolveBoxOrder / ResolveBoxLevels / the drive-model
// (engine/platform/descriptors/tunables) / loaderkit.ProjectResolvedProject — is PURE sdk the plugin
// runs directly, so the resolve ORCHESTRATION + the drive-model computation leave charly core. The
// render DRIVE (render.go) already reads the envelope this produces (#67). This REPLACES the host
// build-prep fat seam (charly/build_resolve_host.go's hostBuildBuildResolve), which is DELETED.

// resolveBuildEngine runs the build-engine RESOLVE plugin-side and returns the same
// spec.BuildResolveReply (envelope + drive-model) the former host build-prep seam produced. Shared by
// runBoxBuild (generateOnly=false) + runBoxGenerate (generateOnly=true) — the ONLY difference is the
// generate path returns after the envelope (no engine/order drive-model).
//
// validate, resolve, intermediates, render-prep, order, user-context, envelope, drive-model) run
// plugin-side; one branch per step, mirroring the former host hostBuildBuildResolve.
//
//nolint:gocyclo // resolve orchestrator — the linear sequence (load, vocab, scan, connect,
// projectDirFor resolves the project directory a build request names, in the order a venue can honour
// it: the request's own Dir when it exists HERE, else the project this venue was delivered as
// CHARLY_PROJECT_DIR, else the working directory. A Dir that exists only on the controller (a check
// bed's deploy names the tree it ran from) is not an absent project, and treating it as one makes the
// envelope resolve the caller's repository remotely at its own version — a fetch a worktree build
// cannot satisfy because that version is not a tag.
func projectDirFor(reqDir string) (string, error) {
	if reqDir != "" {
		if _, err := os.Stat(reqDir); err == nil {
			return reqDir, nil
		}
	}
	if env := os.Getenv("CHARLY_PROJECT_DIR"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env, nil
		}
	}
	return os.Getwd()
}

func resolveBuildEngine(ctx context.Context, ex *sdk.Executor, req spec.BuildRequest, generateOnly bool) (spec.BuildResolveReply, error) {
	// The request's Dir names the project as the CALLER sees it, which on a venue is often a path that
	// exists only on the controller (a check bed's deploy names the tree it ran from). A Dir that does
	// not exist here is therefore not "no project": the venue publishes the project it was delivered as
	// CHARLY_PROJECT_DIR, and resolving that is what keeps a local project local instead of falling
	// back to a remote fetch of the caller's repository at its own version.
	dir, err := projectDirFor(req.Dir)
	if err != nil {
		return spec.BuildResolveReply{}, err
	}
	boxes := buildkit.NormalizeBoxArgs(req.Boxes)

	// RequestedBoxes threads the explicit generate/build targets to the host's
	// plugin-side CollectRemoteRefs leg too (task #17 fix) — so an on-demand
	// namespace-qualified target unreachable from any root-owned image's base/builder chain
	// still gets its own remote candy refs collected, matching what buildkit.ResolveAllBox
	// already does with the identical field for the RESOLVE half (step 6 below).
	rr := spec.ResolvedProjectRequest{Dir: dir, IncludeDisabled: req.IncludeDisabled, ExtraCandyRefs: req.ExtraCandyRefs, RequestedBoxes: boxes}
	scan, err := checkInstanceScan(rr, req.DevLocalPkg)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}

	// --- 1. LOAD the project plugin-side (K1 reverse legs) ---
	uf, ok, err := loaderkit.LoadUnifiedViaExecutor(ctx, ex, dir)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}
	if !ok || uf == nil {
		// No project (project-less dir) — empty resolve (mirrors the empty-project contract).
		return spec.BuildResolveReply{ResolvedProject: &spec.ResolvedProject{}}, nil
	}
	cfg := uf.ProjectConfig()

	// How this machine builds is the LOCAL document's build section (D-STORE-15), never the
	// project's (D-DOC-2): read it once, here, and thread it to the FS prep and the drive model.
	section, err := kit.LocalSectionFor(ctx)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}
	build := buildSectionOf(section)

	// --- 2. build VOCABULARY (distro/builder/init) — plugin-side projection over uf ---
	distroCfg := loaderkit.ProjectDistroConfig(uf, resolveDistroLeg(ctx, ex))
	builderCfg := loaderkit.ProjectBuilderConfig(uf)
	initCfg := loaderkit.ProjectInitConfig(uf, resolveInitLeg(ctx, ex))

	// --- 3. SCAN candies: local (host leg) + remote fetch fixpoint (loaderkit + seam legs) ---
	localScanned, err := scanLocalLeg(ctx, ex, uf, dir, distroCfg)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}
	layers, err := loaderkit.ScanCandyFromLocal(localScanned, initCfg, scanSeamsLeg(ctx, ex, scan, cfg, distroCfg, stderrWarn))
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}

	// --- 4. build-time plugin CONNECT (registry M — host leg) ---
	// A build-time plugin that fails to CONNECT (a compile failure, a missing module,
	// a download error) cannot serve its verbs — continuing would surface a later
	// 'no provider registered' error naming the WRONG cause (charly#326). The connect
	// failure is therefore FATAL: the build stops here with the actionable error
	// (the plugin name + the underlying go build/load error are in err).
	//
	// This is deliberately ALL connect failures, not just compile failures: the host
	// leg loads only the plugins the build REFERENCES (collectReferencedPluginWords), so
	// a failure means a plugin the build needs could not be loaded. The prior
	// best-effort warning left the build to die later with a misleading message.
	if reply, done := connectPluginsOrFatal(ctx, ex, rr); done {
		return reply, nil
	}

	// --- 5. pre-build VALIDATE gate (plugin↔plugin) ---
	if err := validateProjectLeg(ctx, ex, rr); err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}

	// --- 6. RESOLVE boxes (pure sdk) ---
	// TWO tag roles, not one (build_tag_scope.go owns the rule):
	//
	//   borrowedTag — the tag a box's OWNING repository would give it, computed ONCE here
	//                 (ComputeCalVer is clock-derived; computing it twice would diverge across a
	//                 clock tick). Every box this build does not PRODUCE keeps it: a builder is a
	//                 vocabulary node owned by the distro repo that declares it (DESIGN.md
	//                 D-KIND-2), so a caller's `--tag` must never rename one — doing so made the
	//                 drive resolve a builder ref no registry serves instead of the CalVer already
	//                 in the local store.
	//   targetTag   — the caller's `--tag`, stamped on the boxes this build does produce. It is
	//                 load-bearing: `charly check run` builds the bed's image with the run's tag and
	//                 verifies the artifact BY that tag (opencharly/plugin-check#115).
	//
	// With no `--tag` the two collapse onto the ONE CalVer a bare build has always used.
	borrowedTag := buildkit.ComputeCalVer()
	targetTag := req.Tag
	if targetTag == "" {
		targetTag = borrowedTag
	}
	// The init `depends_candy:` injection: a box composing service candies gets the ACTIVE init
	// system's own candy (container → supervisord; machine venue → systemd, which declares none)
	// added to its composition. MUST run here — after the candy scan (it resolves the init over the
	// scanned set) and BEFORE ResolveAllBox — because it writes the AUTHORED composition on cfg, the
	// one source the resolved boxes and every cfg-walking chain collector both derive from. Writing
	// it here is what carries the injected candy into the intermediate trie, the render candy order,
	// the emitted Containerfile, the baked labels AND the collected ai.opencharly.description plan.
	deploykit.InjectInitDependsCandy(cfg, layers, initCfg)
	// Resolve → auto-intermediates → tag roles, in the ONE order that keeps "produced" knowable
	// (the filtered build order is what defines a target's own chain). The returned order is the
	// FULL order for a full build and the filtered target order for a named selection — the same
	// order step 9 used to recompute.
	resolved, order, err := resolveBoxViewsWithTagScope(cfg, layers, boxes, req.IncludeDisabled, dir, borrowedTag, targetTag, distroCfg, builderCfg)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}
	globalOrder, err := deploykit.GlobalCandyOrder(resolved, layers)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(fmt.Errorf("computing global candy order: %w", err))}, nil
	}
	// The effective-version computation (deploykit.ComputeEffectiveVersions) was DELETED by the
	// schema-versioning removal (sdk#313): it was the SOLE writer of ResolvedBox.EffectiveVersion on
	// the resolve path, and the ai.opencharly.version OCI label is no longer emitted anywhere
	// (generate.go / write_labels.go / vm_box_emit.go / render_prep.go all drop it). The field is
	// therefore intentionally left unset here — images are identified by ai.opencharly.box — and no
	// code in this plugin reads it. There is no replacement call.

	// --- 7. host-fs PREP (plugin-side, pure — K3 host-prep move) ---
	// The FS prep (cleanStaleBuildDirs / writeContextIgnore / createRemoteCandyCopies /
	// ensureCharlyBinaryFresh) runs HERE, directly over the already-computed cfg/layers/resolved — no
	// host round-trip (proven pure by RCA: none of it needs host-only privilege).
	// resolveUserContext is reproduced plugin-side below (step 9).
	//
	// The companion renderSeamPrepLeg / HostBuild("buildengine-prep") call is GONE (K-wave 2 cone
	// R1): it existed only to push the resolved boxes into the host's render-seam Generator cache,
	// and with every render seam now peer-dispatched (no host callback at all) that cache has no
	// readers. Dropping it also drops a whole redundant host-side local candy scan per build.
	if err := runHostFSPrep(ctx, ex, dir, filepath.Join(dir, ".build"), cfg, build, layers, resolved, boxes, generateOnly); err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}

	// --- 8. RENDER-PREP (pure deploykit.Generator method) fills the per-box build-render caches ---
	// Tag carries the BORROWED tag, because there is no single build tag any more: every box carries
	// its OWN resolved tag, and FullTag is what the emitted FROM/COPY names. The field stays
	// POPULATED rather than zeroed: it is an EXPORTED field of an SDK type, and the sdk module this
	// build compiles against reads it nowhere (its one `.Tag` site on a *Generator is
	// NewRenderGeneratorFromProject's own write), which proves nothing about an out-of-tree reader.
	// borrowedTag is the only value that describes the resolve as a whole — the tag every borrowed
	// node keeps, and the one a bare build (no `--tag`) has always written here.
	dg := deploykit.NewRenderGenerator()
	dg.Dir = dir
	dg.Tag = borrowedTag
	dg.Config = cfg
	dg.Candies = layers
	dg.Boxes = resolved
	dg.InitConfig = initCfg
	dg.GlobalOrder = globalOrder
	// The content kinds (ops.OpContent): render-prep asks them what each box's composed candies'
	// owned nodes contribute — skill bodies installed into the image, and their label.
	content, err := ownedContentSource(ctx, ex)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}
	dg.Content = content
	if err := dg.RenderPrepAll(); err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}

	// --- 9. user-context applied post-render-prep, in the build order the drive will use ---
	// resolveUserContext, reproduced plugin-side (post-render-prep, per-box in order — the SAME order
	// the former host hostBuildBuildResolve used). External-base user probe rides InvokeProvider(verb:oci).
	for _, name := range order {
		resolveUserContextPlugin(ctx, ex, cfg, resolved, resolved[name])
	}

	// --- 10. project the resolved-project ENVELOPE (pure loaderkit assembler + plugin seams) ---
	// The envelope's OWN fresh resolves — the namespaced box views this build did not pre-resolve —
	// are borrowed nodes too, so they are stamped with the borrowed tag; the pre-resolved boxes keep
	// the role step 6 gave them.
	rp, err := projectResolvedProjectLeg(ctx, ex, cfg, layers, uf, distroCfg, builderCfg, initCfg, dir, uf.Version, borrowedTag, req.IncludeDisabled, resolved, content, nil)
	if err != nil {
		return spec.BuildResolveReply{Error: errString(fmt.Errorf("projecting resolved-project envelope: %w", err))}, nil
	}
	rp.GlobalOrder = globalOrder

	// generate-only: return the envelope + order so render.go can render (no podman).
	if generateOnly {
		return spec.BuildResolveReply{ResolvedProject: rp, Order: order}, nil
	}

	// --- 11. DRIVE-MODEL (pure): engine/platform/levels/descriptors/tunables ---
	rt, err := kit.ResolveRuntime()
	if err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, nil
	}
	// The engine the drive resolves is the RUN engine: the builder is BuildKit (not an engine),
	// and every surviving consumer of this value — the privileged builder bootstrap, the inline
	// merge, and the kit's store bridge — acts on the RUN engine's store.
	engine := kit.EngineBinary(rt.RunEngine)
	platform := req.Platform
	if platform == "" && !req.Push {
		platform = buildkit.HostPlatform()
	}
	var levels [][]string
	if len(boxes) == 0 {
		levels, err = deploykit.ResolveBoxLevels(resolved, layers)
		if err != nil {
			return spec.BuildResolveReply{Error: errString(err)}, nil
		}
	}
	buildSet := order
	if buildSet == nil {
		for _, level := range levels {
			buildSet = append(buildSet, level...)
		}
	}
	descriptors := buildDriveDescriptors(buildSet, resolved)

	reply := spec.BuildResolveReply{
		Engine:          engine,
		EngineName:      rt.RunEngine,
		Platform:        platform,
		Order:           order,
		Levels:          levels,
		Boxes:           descriptors,
		ResolvedProject: rp,
	}
	applyDriveTunables(&reply, req, section)
	return reply, nil
}

// checkInstanceScan returns the request a build scans its candies with: rr, and for a check
// instance (devLocalPkg) also the charly-packaging node of the running charly's release
// (deploykit.CheckInstanceRefs, D-CHK-4). The scan puts the node into the envelope, where the
// render finds it (deploykit.NewRenderGeneratorFromProject) and installs the build under test
// from it. Only the scan widens: the node composes into no box, so the plugin connect and the
// validate gate keep the build's own scope.
func checkInstanceScan(rr spec.ResolvedProjectRequest, devLocalPkg bool) (spec.ResolvedProjectRequest, error) {
	refs, err := deploykit.CheckInstanceRefs(rr.ExtraCandyRefs, devLocalPkg)
	if err != nil {
		return spec.ResolvedProjectRequest{}, err
	}
	rr.ExtraCandyRefs = refs
	return rr, nil
}

// connectPluginsOrFatal runs the build-time plugin CONNECT leg (registry M — host
// leg). On failure it returns the FATAL reply the build must stop on: a build-time
// plugin that fails to CONNECT (a compile failure, a missing module, a download
// error) cannot serve its verbs — continuing would surface a later
// 'no provider registered' error naming the WRONG cause (charly#326). done=true
// means the caller returns the reply immediately; done=false means the connect
// leg succeeded and the build proceeds.
//
// Extracted as its own unit so the fatal-vs-warning semantics are pinned by a
// regression test (B12) without faking the entire loader/scan leg family.
func connectPluginsOrFatal(ctx context.Context, ex *sdk.Executor, rr spec.ResolvedProjectRequest) (reply spec.BuildResolveReply, done bool) {
	if err := hostVoidLeg(ctx, ex, "buildengine-connect-plugins", rr); err != nil {
		return spec.BuildResolveReply{Error: errString(err)}, true
	}
	return spec.BuildResolveReply{}, false
}

// buildDriveDescriptors builds the per-box drive descriptors (NO Containerfile content — the drive
// renders them) for every box in the build set, mirroring the former host hostBuildBuildResolve loop.
func buildDriveDescriptors(buildSet []string, resolved map[string]*buildkit.ResolvedBox) []spec.BuildResolveBox {
	descriptors := make([]spec.BuildResolveBox, 0, len(buildSet))
	for _, name := range buildSet {
		img := resolved[name]
		if img == nil {
			continue
		}
		d := spec.BuildResolveBox{
			Name:      name,
			FullTag:   img.FullTag,
			Registry:  img.Registry,
			Platforms: img.Platforms,
			MergeAuto: img.Merge != nil && img.Merge.Auto,
		}
		if img.Merge != nil {
			d.MergeMaxMB = int64(img.Merge.MaxMB)
			d.MergeMaxTotalMB = int64(img.Merge.MaxTotalMB)
		}
		if strings.HasPrefix(img.From, "builder:") {
			d.From = img.From
			d.BootstrapBuilderImage = img.BootstrapBuilderImage
			d.DistroDef = img.DistroDef
			builderName := strings.TrimPrefix(img.From, "builder:")
			if img.BuilderConfig != nil {
				d.BootstrapBuilder = img.BuilderConfig.Builder[builderName]
			}
		}
		descriptors = append(descriptors, d)
	}
	return descriptors
}

// --- pure drive-model tunable resolvers: a CLI value wins, else the local build section ---

// applyDriveTunables sets the drive model's tunables on reply: a CLI value wins, else the local
// document's build section (D-STORE-15), else the build plugin's own default. The daemon settings
// are the machine's: one daemon serves every box. What pruning keeps (D-STORE-16) is not a drive
// tunable: `charly box build` (plugin-box) reads it through kit.LocalRetention.
func applyDriveTunables(reply *spec.BuildResolveReply, req spec.BuildRequest, section spec.DocumentSection) {
	build := buildSectionOf(section)
	reply.Concurrency = int64(resolveDriveConcurrency(req.Concurrency, build.Concurrency))
	reply.ActionConcurrency = int64(buildkit.ResolveActionConcurrency(resolveDriveActionCount(req.ActionConcurrency, build.ActionConcurrency), intOrZero(build.ActionConcurrencyLimit)))
	reply.Cache = resolveDriveCache(req.Cache, build.Cache)
	reply.Daemon = build.Daemon
}

// buildSectionOf returns the local document's build section (D-STORE-15), the zero section when
// the document sets none: every field is optional and the build plugin's own default applies.
func buildSectionOf(section spec.DocumentSection) spec.BuildSection {
	if section.Build == nil {
		return spec.BuildSection{}
	}
	return *section.Build
}

// resolveDriveConcurrency resolves how many boxes build at once: `--concurrency`, else
// `section.build.concurrency`, else concurrencyFallback.
func resolveDriveConcurrency(flag int, section *int) int {
	if flag == 0 {
		flag = intOrZero(section)
	}
	if flag < 1 {
		return concurrencyFallback
	}
	return flag
}

// resolveDriveActionCount resolves the pinned count of IR actions of one build: `--action-concurrency`,
// else `section.build.action_concurrency`'s count. 0 is `auto` (or absent), which
// buildkit.ResolveActionConcurrency turns into the CPU-proportional value.
func resolveDriveActionCount(flag int, section *spec.ActionConcurrency) int {
	if flag != 0 || section == nil {
		return flag
	}
	return section.Count
}

// resolveDriveCache resolves where the build cache is kept: `--cache`, else `section.build.cache`.
func resolveDriveCache(flag, section string) string {
	if flag == "" {
		return section
	}
	return flag
}

func intOrZero(v *int) int {
	if v != nil {
		return *v
	}
	return 0
}

// boxBuildkitOpts mirrors spec.BoxResolveOpts projected onto buildkit.ResolveOpts (the pure
// resolver's opts), threading the already-projected DistroCfg/BuilderCfg so ResolveAllBox never
// reloads the vocabulary.
func boxBuildkitOpts(boxes []string, includeDisabled bool, distroCfg *spec.DistroConfig, builderCfg *spec.BuilderConfig) buildkit.ResolveOpts {
	o := buildkit.ResolveOpts{IncludeDisabled: includeDisabled, DistroCfg: distroCfg, BuilderCfg: builderCfg}
	if len(boxes) > 0 {
		o.RequestedBoxes = boxes
		if includeDisabled {
			o.IncludeDisabledNames = make(map[string]bool, len(boxes))
			for _, name := range boxes {
				o.IncludeDisabledNames[name] = true
			}
		}
	}
	return o
}

// imageRegistry is where this document's boxes are published (DESIGN D-CANDY-10): the effective
// `default.image_registry`. The effective value — the local document's over the project's — is
// core's linker's to resolve (D-DEF-3); this reads the value the config it is handed carries, and
// keeps no precedence chain of its own. "" is no registry: no box is published.
func imageRegistry(cfg *spec.Config) string {
	if cfg == nil || cfg.Default == nil {
		return ""
	}
	return string(cfg.Default.ImageRegistry)
}

// resolveUserContextPlugin is the plugin-side reproduction of charly's Generator.resolveUserContext
// (verbatim logic): an internal-base box inherits its parent's user (respecting explicit overrides);
// an external-base box probes the base image for a uid-1000 account via InvokeProvider(verb:oci).
// It mutates img in place; a nil img (a name filtered out of the resolved set) is a no-op.
func resolveUserContextPlugin(ctx context.Context, ex *sdk.Executor, cfg *spec.Config, boxes map[string]*buildkit.ResolvedBox, img *buildkit.ResolvedBox) {
	if img == nil {
		return
	}
	if !img.IsExternalBase {
		parentImg := boxes[img.Base]
		origCfg, _ := cfg.BoxConfig(img.Name)
		if parentImg != nil {
			if origCfg.User == "" {
				img.User = parentImg.User
			}
			if origCfg.UID == nil {
				img.UID = parentImg.UID
			}
			if origCfg.GID == nil {
				img.GID = parentImg.GID
			}
		}
		switch {
		case img.User == "root":
			img.Home = "/root"
		case origCfg.User == "" && origCfg.UID == nil && parentImg != nil:
			img.Home = parentImg.Home
		default:
			img.Home = fmt.Sprintf("/home/%s", img.User)
		}
		return
	}
	// External base — probe the base image for the configured uid via verb:oci (inspect-user).
	info, err := inspectUserLeg(ctx, ex, img.Base, img.UID)
	if err != nil {
		return // can't inspect — keep configured defaults
	}
	if info.Found {
		img.User = info.Name
		img.Home = info.Home
		img.GID = info.GID
	}
}

// see resolve_connect_fatal_test.go for the B12 gate
