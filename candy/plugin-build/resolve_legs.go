package build

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/buildkit"
	"github.com/opencharly/sdk/deploykit"
	"github.com/opencharly/sdk/loaderkit"
	"github.com/opencharly/spec/spec"
)

// resolve_legs.go — the plugin-side leg helpers the build-engine RESOLVE (resolve.go, U6) reaches the
// host for. Each is a thin HostBuild / InvokeProvider wrapper over a charly `buildengine-*` host leg
// (charly/host_build_buildengine.go) or a compiled-in peer plugin. The pattern mirrors the K1 loader
// witness legs (candy/plugin-fleet) — only the genuinely host-coupled steps cross the wire.

// hostBuildJSON marshals req, dispatches HostBuild(kind), and decodes the reply into *Reply. A void
// leg passes a nil *Reply (out ignored).
func hostBuildJSON[Req any](ctx context.Context, ex *sdk.Executor, kind string, req Req, out any) error {
	reqJSON, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%s: marshal request: %w", kind, err)
	}
	replyJSON, err := ex.HostBuild(ctx, kind, reqJSON)
	if err != nil {
		return fmt.Errorf("%s: %w", kind, err)
	}
	if out != nil && len(replyJSON) > 0 {
		if err := json.Unmarshal(replyJSON, out); err != nil {
			return fmt.Errorf("%s: decode reply: %w", kind, err)
		}
	}
	return nil
}

// hostVoidLeg dispatches a HostBuild leg that returns no data (the reply is empty/error-only).
func hostVoidLeg[Req any](ctx context.Context, ex *sdk.Executor, kind string, req Req) error {
	return hostBuildJSON(ctx, ex, kind, req, nil)
}

// --- vocab resolve callbacks (plugin↔plugin InvokeProvider over the kind:distro/init OpResolve legs) ---

func resolveDistroLeg(ctx context.Context, ex *sdk.Executor) func(json.RawMessage) (*spec.ResolvedDistro, error) {
	return func(body json.RawMessage) (*spec.ResolvedDistro, error) {
		params, err := json.Marshal(spec.DistroResolveInput{Distro: body})
		if err != nil {
			return nil, err
		}
		res, err := ex.InvokeProvider(ctx, "kind", "distro", sdk.OpResolve, params, nil, sdk.InvokeProviderOpts{})
		if err != nil {
			return nil, err
		}
		var reply spec.DistroResolveReply
		if len(res) > 0 {
			if err := json.Unmarshal(res, &reply); err != nil {
				return nil, fmt.Errorf("distro resolve: decode reply: %w", err)
			}
		}
		return reply.Resolved, nil
	}
}

func resolveInitLeg(ctx context.Context, ex *sdk.Executor) func(json.RawMessage) (*spec.ResolvedInit, error) {
	return func(body json.RawMessage) (*spec.ResolvedInit, error) {
		params, err := json.Marshal(spec.InitResolveRequest{Config: &spec.InitResolveInput{Init: body}})
		if err != nil {
			return nil, err
		}
		res, err := ex.InvokeProvider(ctx, "kind", "init", sdk.OpResolve, params, nil, sdk.InvokeProviderOpts{})
		if err != nil {
			return nil, err
		}
		var reply spec.InitResolveReply
		if len(res) > 0 {
			if err := json.Unmarshal(res, &reply); err != nil {
				return nil, fmt.Errorf("init resolve config: decode reply: %w", err)
			}
		}
		return reply.Resolved, nil
	}
}

func resolveResourceLeg(ctx context.Context, ex *sdk.Executor) func(json.RawMessage) (*spec.ResolvedResource, error) {
	return func(body json.RawMessage) (*spec.ResolvedResource, error) {
		params, err := json.Marshal(spec.ResourceResolveInput{Resource: body})
		if err != nil {
			return nil, err
		}
		res, err := ex.InvokeProvider(ctx, "kind", "resource", sdk.OpResolve, params, nil, sdk.InvokeProviderOpts{})
		if err != nil {
			return nil, err
		}
		var reply spec.ResourceResolveReply
		if len(res) > 0 {
			if err := json.Unmarshal(res, &reply); err != nil {
				return nil, fmt.Errorf("resource resolve: decode reply: %w", err)
			}
		}
		return reply.Resolved, nil
	}
}

// --- scan legs ---

// scanLocalLeg scans the project's OWN candies into their unfinalized ScannedCandy form (the plugin
// runs the finalize + remote fetch fixpoint over the result). It runs PLUGIN-SIDE over
// loaderkit.ProjectCandiesScanned since K-wave 2 cone R1 (A2 unit 3); the `buildengine-scan-local`
// host leg is DELETED.
//
// The leg existed because the scan's manifest parse appeared to need charly's clause-B buildCandy
// factory — disproven by the unit-2 corpus spike — and because only the host held a loaded project.
// Neither holds now: the caller already has `uf` from loaderkit.LoadUnifiedViaExecutor, whose walk
// runs `discover:` at each project boundary exactly as the host's own LoadUnified + ApplyDiscover
// pair did, so uf.Candy carries the discovered candies before this is called.
//
// The host leg's project-less fallback (legacyScanCandiesDirScanned, for a dir with no charly.yml)
// has no plugin-side analogue and needs none: every caller returns the empty-project envelope before
// reaching here when LoadUnifiedViaExecutor reports no project.
func scanLocalLeg(ctx context.Context, ex *sdk.Executor, uf *spec.UnifiedFile, dir string, distroCfg *spec.DistroConfig) (map[string]spec.ScannedCandy, error) {
	return loaderkit.ProjectCandiesScanned(uf, dir, parseCandyManifestLeg(ctx, ex, distroCfg))
}

// scanSeamsLeg wires the ScanSeams legs the plugin's loaderkit.ScanCandyFromLocal fetch fixpoint
// reaches for. Since K-wave 2 cone R1 (A2) only ONE of the three still crosses to the host:
//
//   - CollectRemoteRefs runs PLUGIN-SIDE over loaderkit.CollectRemoteRefsOpts with the resolve's own
//     cfg + the fixpoint's own localScanned + the shared executor-backed refs legs. The former
//     `buildengine-collect-remote-refs` host leg re-derived BOTH inputs host-side (LoadConfig +
//     scanLocalCandies) purely so core could hand them back to the same mechanism — core was calling
//     a mechanism, not defining one, so by the defines-vs-calls test it was an R-item. The plugin
//     already holds cfg (uf.ProjectConfig, resolve.go step 1) and receives localScanned as the
//     seam's own parameter, so nothing needs re-deriving: this is byte-identical to the host leg's
//     body (same FinalizeScannedCandies(…, nil) throwaway wrap, same WithLocalRawRefs augmentation,
//     same BoxResolveOpts-scoped opts carrying RequestedBoxes/ExtraCandyRefs — task #17's fix).
//   - EnsureRepo likewise runs plugin-side over loaderkit.EnsureRepoDownloaded (hostEnsureRepoLeg
//     and its `buildengine-ensure-repo` host leg are both deleted).
//   - ScanRemote runs plugin-side too (scanRemoteLeg over parseCandyManifestLeg). It was the LAST
//     leg still crossing: its per-candy manifest parse appeared to need charly's clause-B buildCandy
//     factory, which an RDD spike over the whole 324-manifest corpus disproved (the round trip
//     through it was an identity). `buildengine-scan-remote` died with it.
//
// So NONE of the three ScanSeams legs is a host round-trip any more.
// diagSeverity maps a scan-seam spec.DiagLevel onto the spec.Diagnostic severity vocabulary. The
// seam's two levels ARE the two non-error severities (spec#186 keeps ONE string domain: DiagInfo
// carries exactly SeverityInfo, DiagWarning exactly SeverityWarning), so an INFO observation is
// never counted as a gate-failing warning while a genuinely unresolvable WARNING stays countable.
// Only DiagWarning is warning-tier; every other level is a non-gating observation (spec's
// IsError fails closed, so an unknown tier never silently passes a gate).
func diagSeverity(level spec.DiagLevel) string {
	if level == spec.DiagWarning {
		return spec.SeverityWarning
	}
	return spec.SeverityInfo
}

// diagWarnSink collects scan diagnostics into a Diagnostics envelope, which is what makes them
// COUNTABLE — `charly box validate` reports the number, and before this they were stderr writes
// it could never see. The seam's LEVEL travels through: an INFO observation is recorded at
// SeverityInfo (and, via Diagnostic.IsError, never fails a gate), a WARNING at SeverityWarning.
// These are advisories, not failures, so emitVerdict filters the non-error tiers out of the error
// verdict while the summary counts them.
func diagWarnSink(diags *spec.Diagnostics) func(spec.DiagLevel, string, ...any) {
	return func(level spec.DiagLevel, format string, args ...any) {
		diags.Items = append(diags.Items, spec.Diagnostic{
			Severity: diagSeverity(level),
			Message:  fmt.Sprintf(format, args...),
		})
	}
}

// stderrWarn is the diagnostic sink for the BUILD paths, which have no diagnostics envelope to
// collect into. Named and passed explicitly rather than defaulted from a nil: every caller states
// where its diagnostics go, so there is no implicit behaviour to discover later. The level picks
// the prefix — "Warning:" for a gate-failing warning, "Notice:" for a non-gating info — mirroring
// the seam's own nil-sink fallback (loaderkit emitDiag), since the sink owns its formatting now.
func stderrWarn(level spec.DiagLevel, format string, args ...any) {
	prefix := "Notice:"
	if level == spec.DiagWarning {
		prefix = "Warning:"
	}
	fmt.Fprintf(os.Stderr, prefix+" "+format+"\n", args...)
}

func scanSeamsLeg(ctx context.Context, ex *sdk.Executor, rr spec.ResolvedProjectRequest, cfg *spec.Config, distroCfg *spec.DistroConfig, diag func(spec.DiagLevel, string, ...any)) loaderkit.ScanSeams {
	return loaderkit.ScanSeams{
		CollectRemoteRefs: func(localScanned map[string]spec.ScannedCandy) ([]loaderkit.RemoteDownload, error) {
			opts := spec.BoxResolveOpts(rr.RequestedBoxes, rr.IncludeDisabled)
			opts.ExtraCandyRefs = rr.ExtraCandyRefs
			return loaderkit.CollectRemoteRefsOpts(
				cfg,
				loaderkit.FinalizeScannedCandies(localScanned, nil),
				spec.WithLocalRawRefs(opts, localScanned),
				loaderkit.RefsSeamsFromExecutor(ctx, ex),
			)
		},
		EnsureRepo: ensureRepoLeg(ctx, ex),
		ScanRemote: scanRemoteLeg(parseCandyManifestLeg(ctx, ex, distroCfg)),
		// Scan diagnostics (candy-version skew, local-shadow notes) arrive as DATA here rather
		// than going straight to stderr, so a caller can count and report them. The tolerant
		// resolver passes diagWarnSink to collect them as diagnostics; the build paths pass
		// stderrWarn, which prints as before. The LEVEL is the seam's first argument (INFO vs
		// WARNING), so a resolvable skew is never counted as a gate-failing warning.
		Diag: diag,
	}
}

// ensureRepoLeg resolves a (repo, version) to a local cache dir, fetching + auto-migrating on a
// cache miss — PLUGIN-SIDE over the shared loaderkit mechanism + the executor-backed refs legs. It
// is cfg-agnostic, so both the ROOT scan (scanSeamsLeg) and the NAMESPACED scan (namespaceScanSeams)
// share this one copy (R3).
//
// The seams are built INSIDE the closure, once PER CALL — never hoisted to construction time. The
// deleted `buildengine-ensure-repo` host leg read CHARLY_REPO_OVERRIDE (RefsCollectSeams.
// OverrideEnvValue, an os.Getenv) at the moment of each fetch, and resolveProjectEnvelope's
// LocalSuperproject branch sets that env var around the resolve with a deferred restore. Caching
// the seams would freeze the override at whatever the env held when the scan seams were assembled,
// silently changing which tree a fetch resolves against; per-call construction is byte-identical to
// the leg it replaces.
func ensureRepoLeg(ctx context.Context, ex *sdk.Executor) func(repoPath, version string) (string, error) {
	return func(repoPath, version string) (string, error) {
		return loaderkit.EnsureRepoDownloaded(repoPath, version, loaderkit.RefsSeamsFromExecutor(ctx, ex))
	}
}

// parseCandyManifestLeg builds the per-document candy-manifest parse the scan mechanisms take as
// their `parseDoc` seam — PLUGIN-SIDE over loaderkit.ParseCandyManifest (K-wave 2 cone R1, A2 unit
// 2). It used to be unreachable from a plugin, which is the only reason `buildengine-scan-remote`
// existed: the parse appeared to need charly's clause-B buildCandy factory. An RDD spike over the
// whole 324-manifest corpus proved that dependency was a pn->genericNode->pn identity round trip
// (321 node-form manifests plus all 3 error paths, byte-identical), so the mechanism relocated and
// the leg died with it.
//
// The two host-side values it needs are fetched ONCE per scan and captured: the registry-derived
// kind-recognition snapshot over the EXISTING `loader-threaded` host leg, and the build vocabulary
// derived from the resolve's own distroCfg — the same DistroConfig the deleted host leg re-derived
// via LoadDefaultBuildConfig before calling RegisterBuildVocabulary.
func parseCandyManifestLeg(ctx context.Context, ex *sdk.Executor, distroCfg *spec.DistroConfig) func(string) (*spec.Candy, []spec.WordUse, error) {
	threaded := loaderkit.LoaderThreadedViaExecutor(ctx, ex)
	vocab := spec.NewCandyVocab(distroCfg)
	return func(path string) (*spec.Candy, []spec.WordUse, error) {
		return loaderkit.ParseCandyManifest(path, threaded, vocab)
	}
}

// scanRemoteLeg scans the wanted bare refs out of a downloaded repo cache — PLUGIN-SIDE over
// loaderkit.ScanRemoteCandy with the parse leg above. cfg-agnostic, so the root and namespaced scans
// share this one copy (R3).
func scanRemoteLeg(parseDoc func(string) (*spec.Candy, []spec.WordUse, error)) func(cacheDir, repoPath string, wantRefs map[string]bool) (map[string]spec.ScannedCandy, error) {
	return func(cacheDir, repoPath string, wantRefs map[string]bool) (map[string]spec.ScannedCandy, error) {
		return loaderkit.ScanRemoteCandy(cacheDir, repoPath, wantRefs, parseDoc)
	}
}

// namespaceScanSeams builds the loaderkit.ScanSeams for a namespaced candy-scan fix-point over the
// per-namespace downloads the caller already walked: CollectRemoteRefs returns that namespace-scoped
// set verbatim (the reachability walk runs ONCE per namespace in fillNamespacedBoxes, over the
// namespace's own cfg); EnsureRepo/ScanRemote reuse the cfg-agnostic shared legs for the transitive
// fetch. Nothing here crosses to the host.
func namespaceScanSeams(ctx context.Context, ex *sdk.Executor, downloads []spec.RemoteDownload, distroCfg *spec.DistroConfig, diag func(spec.DiagLevel, string, ...any)) loaderkit.ScanSeams {
	return loaderkit.ScanSeams{
		CollectRemoteRefs: func(_ map[string]spec.ScannedCandy) ([]loaderkit.RemoteDownload, error) {
			return downloads, nil
		},
		EnsureRepo: ensureRepoLeg(ctx, ex),
		ScanRemote: scanRemoteLeg(parseCandyManifestLeg(ctx, ex, distroCfg)),
		// Scan diagnostics (candy-version skew, local-shadow notes) arrive as DATA here rather
		// than going straight to stderr, so a caller can count and report them. The tolerant
		// resolver passes diagWarnSink to collect them as diagnostics; the build paths pass
		// stderrWarn, which prints as before. The LEVEL is the seam's first argument (INFO vs
		// WARNING), so a resolvable skew is never counted as a gate-failing warning.
		Diag: diag,
	}
}

// --- validate + prep legs ---

// validateProjectLeg runs the pre-build validation GATE via InvokeProvider(command:validate:box) — the
// plugin↔plugin form of the former host-side gate (whose comment named exit "K3"). Core carries no
// production copy of this dispatch any more; the only remaining one is the fixture-test harness in
// charly/validate_dispatch_test.go, which mirrors this function deliberately.
//
// The target names its PARENT (`box`): validate is a NESTED command capability
// (command:validate:box), and a nested command is never reachable by its bare word — the peer
// dispatch carries the full identity exactly as the CLI grammar and the provider registry key do.
func validateProjectLeg(ctx context.Context, ex *sdk.Executor, rr spec.ResolvedProjectRequest) error {
	params, err := json.Marshal(spec.ValidateProjectRequest{Dir: rr.Dir, IncludeDisabled: rr.IncludeDisabled})
	if err != nil {
		return err
	}
	res, err := ex.InvokeProvider(ctx, "command", "validate", sdk.OpValidate, params, nil, sdk.InvokeProviderOpts{CommandParent: "box"})
	if err != nil {
		return err
	}
	var diags spec.Diagnostics
	if len(res) > 0 {
		if err := json.Unmarshal(res, &diags); err != nil {
			return fmt.Errorf("pre-build validation: decode diagnostics: %w", err)
		}
	}
	var msgs []string
	for _, it := range diags.Items {
		if !it.IsError() {
			continue
		}
		msgs = append(msgs, it.Message)
	}
	switch len(msgs) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("validation error: %s", msgs[0])
	default:
		out := "validation errors:"
		for _, m := range msgs {
			out += "\n  " + m
		}
		return fmt.Errorf("%s", out)
	}
}

// renderSeamPrepLeg (HostBuild("buildengine-prep")) is DELETED in K-wave 2 cone R1. It pushed the
// plugin-resolved boxes into the host's render-seam Generator cache; that cache existed only for the
// inline-builder / ensure-builders render seams, both of which now peer-dispatch via InvokeProvider,
// so nothing read it. The host leg went with it (charly/host_build_buildengine.go).

// inspectUserLeg probes an external base image for a uid account via InvokeProvider(verb:oci)
// (oci_op=inspect-user) — the plugin-side resolveUserContext external-base branch.
func inspectUserLeg(ctx context.Context, ex *sdk.Executor, ref string, uid int) (spec.UserInfo, error) {
	params, err := json.Marshal(spec.ImageUserInput{Ref: ref, UID: uid})
	if err != nil {
		return spec.UserInfo{}, err
	}
	env, err := json.Marshal(map[string]string{"oci_op": "inspect-user"})
	if err != nil {
		return spec.UserInfo{}, err
	}
	res, err := ex.InvokeProvider(ctx, "verb", "oci", sdk.OpRun, params, env, sdk.InvokeProviderOpts{})
	if err != nil {
		return spec.UserInfo{}, err
	}
	var info spec.UserInfo
	if len(res) > 0 {
		if err := json.Unmarshal(res, &info); err != nil {
			return spec.UserInfo{}, fmt.Errorf("oci inspect-user: decode reply: %w", err)
		}
	}
	return info, nil
}

// --- envelope assembler (plugin seams) ---

// projectResolvedProjectLeg calls the SHARED loaderkit.ProjectResolvedProject assembler (U2) with
// PLUGIN-supplied ResolveProjectSeams: ResolveBox is pure buildkit; ResolveResources rides
// InvokeProvider(kind:resource); FillNamespacedBoxes recurses the import-namespace tree ENTIRELY
// plugin-side (fillNamespacedBoxes — scan, reachability walk, fetch fix-point and fold in ONE pass;
// the former `buildengine-namespaced` host leg and its NamespaceScanReply wire hop are DELETED);
// ComputeIntermediates/
// ShouldIncludeDisabled/ExternalizedBuilders are pure. preResolvedBoxes carries the render-prep
// caches so the envelope preserves them.
// diags, when non-nil, makes the resolve TOLERANT (loaderkit.ProjectResolvedProject skips a box
// whose ResolveBox fails instead of aborting — mirroring the deleted host projector's tolerant
// branch, buildResolvedProjectTolerant); pass nil for the FAIL-FAST behavior 3b's resolveProjectEnvelope
// relies on (byte-for-byte parity with the original host projector).
// content is how a namespace view's render-prep asks the content kinds (owned_content.go): the build
// passes the real source; a resolve that renders nothing passes the zero value, which asks no kind.
func projectResolvedProjectLeg(ctx context.Context, ex *sdk.Executor, cfg *spec.Config, layers map[string]spec.CandyReader, uf *spec.UnifiedFile, distroCfg *spec.DistroConfig, builderCfg *spec.BuilderConfig, initCfg *buildkit.InitConfig, dir, version, calver string, includeDisabled bool, preResolvedBoxes map[string]*buildkit.ResolvedBox, content deploykit.OwnedContentSource, diags *spec.Diagnostics) (*spec.ResolvedProject, error) {
	includeNames := map[string]bool{}
	seams := loaderkit.ResolveProjectSeams{
		ResolveBox: func(c *spec.Config, name, cv, d string) (*buildkit.ResolvedBox, error) {
			return buildkit.ResolveBox(c, name, cv, d, buildkit.ResolveOpts{IncludeDisabled: includeDisabled, DistroCfg: distroCfg, BuilderCfg: builderCfg})
		},
		FillNamespacedBoxes: func(rootUF *spec.UnifiedFile, ic *buildkit.InitConfig, prefix, cv, d string, rp *spec.ResolvedProject, ancestors loaderkit.NamespaceAncestors) {
			fillNamespacedBoxes(ctx, ex, rootUF, ic, prefix, cv, d, includeDisabled, distroCfg, builderCfg, content, rp, ancestors)
		},
		ResolveResources: func(u *spec.UnifiedFile) map[string]*spec.ResolvedResource {
			return spec.ResolvePluginKindViaPlugin(u, "resource", resolveResourceLeg(ctx, ex))
		},
		ShouldIncludeDisabled: func(name string) bool {
			if !includeDisabled {
				return false
			}
			if len(includeNames) == 0 {
				return true
			}
			return includeNames[name]
		},
		ComputeIntermediates: func(boxes map[string]*buildkit.ResolvedBox, l map[string]spec.CandyReader, c *spec.Config, tag string) (map[string]*buildkit.ResolvedBox, error) {
			return deploykit.ComputeIntermediates(boxes, l, imageRegistry(c), tag)
		},
		ExternalizedBuilders: buildkit.ExternalizedBuilders,
	}
	return loaderkit.ProjectResolvedProject(cfg, layers, uf, distroCfg, builderCfg, initCfg, dir, version, calver, seams, diags, preResolvedBoxes)
}

// fillNamespacedBoxes recurses uf.Namespaces and folds each import namespace's boxes (qualified) +
// its OWN candy set into rp — ENTIRELY plugin-side (K-wave 2 cone R1, A2 unit 3b). It replaces the
// former two-part shape (charly's `buildengine-namespaced` leg recursing the tree host-side to emit
// a flat spec.NamespaceScanReply, plus a plugin-side fold over that reply), which was the SAME
// recursion walked twice across a process boundary. The host leg survived only because its two
// per-namespace steps were once core-only; both are plugin-side now — the local candy scan is
// loaderkit.ProjectCandiesScanned (unit 3a) and the reachability walk is
// loaderkit.CollectRemoteRefsOpts over the shared executor-backed refs legs (unit 1) — so core was
// CALLING relocated mechanisms on the plugin's behalf over inputs the plugin already held. By the
// defines-vs-calls test that is an R-item, and the wire hop plus its #NamespaceScanReply envelope
// died with it.
//
// Behaviour is preserved verbatim from the deleted pair:
//   - the nsDir FALLBACK — a namespace's candy `from:` paths are relative to the NAMESPACE's own
//     root (subUF.RootDir), falling back to the OUTER project dir when a namespace carries none;
//   - the cycle-guard is the SHARED path-scoped ancestor stack the seam already carries
//     (loaderkit.NamespaceAncestors), entered on the way in and left on the way out: the loader
//     mounts a back-imported ancestor as the SAME in-progress node, so a mutual import terminates
//     here — while the SAME node reached by a SECOND path (a diamond import, a multi-alias mount)
//     still walks. A global visited set silently drops those later paths;
//   - DFS PRE-ORDER (fold a namespace, then descend into it), matching the flat reply's append order;
//   - the reachability walk runs UNCONDITIONALLY, never `if len(scanned) > 0`: CollectRemoteRefsOpts
//     walks sub.Box to collect the BOXES' candy @-refs, so a namespace that vendors no candies of its
//     own but whose boxes pin remote ones (every distro submodule) still has refs to fetch. Guarding
//     it dropped those refs and produced "candy not found" on every namespaced box (R1 RCA, first-bad
//     b367e5d5);
//   - opts is spec.BoxResolveOpts(nil, includeDisabled) — nil RequestedBoxes, so a namespace walk is
//     never narrowed by the ROOT request's box selection — and vopts carries the resolve context's
//     own distroCfg/builderCfg/ic;
//   - every step is best-effort/additive: a namespace whose scan, walk, or fix-point fails
//     contributes nothing and never aborts the resolve, and recursion into its children continues.
func fillNamespacedBoxes(ctx context.Context, ex *sdk.Executor, uf *spec.UnifiedFile, ic *buildkit.InitConfig, prefix, cv, d string, includeDisabled bool, distroCfg *buildkit.DistroConfig, builderCfg *buildkit.BuilderConfig, content deploykit.OwnedContentSource, rp *spec.ResolvedProject, ancestors loaderkit.NamespaceAncestors) {
	if uf == nil {
		return
	}
	// ancestors is the seam's SHARED, PATH-SCOPED guard: Enter records uf on the current descent
	// path and returns the leave that pops it again, so a cycle terminates while the same node
	// reached by a second path still walks. A bare `visited[uf] = true` (this function's former
	// shape) is a GLOBAL set and silently drops the second path. A nil map would panic on Enter, so
	// a caller that did not come through the seam still gets the old no-guard-of-its-own behaviour
	// rather than a crash.
	if ancestors == nil {
		ancestors = loaderkit.NamespaceAncestors{}
	}
	leave, ok := ancestors.Enter(uf)
	if !ok {
		return
	}
	defer leave()
	opts := spec.BoxResolveOpts(nil, includeDisabled)
	vopts := spec.ResolveOpts{IncludeDisabled: includeDisabled, DistroCfg: distroCfg, BuilderCfg: builderCfg, InitCfg: ic}
	for ns, subUF := range uf.Namespaces {
		if subUF == nil {
			continue
		}
		child := ns
		if prefix != "" {
			child = prefix + "." + ns
		}
		sub := subUF.ProjectConfig()
		nsDir := subUF.RootDir
		if nsDir == "" {
			nsDir = d
		}
		// The namespace's OWN local candies — both its `discover:`-found dirs and its inline candy:
		// nodes — read straight off the already-loaded subUF (no re-load, no directory mismatch).
		var scanned map[string]spec.ScannedCandy
		if localScanned, err := loaderkit.ProjectCandiesScanned(subUF, nsDir, parseCandyManifestLeg(ctx, ex, distroCfg)); err == nil {
			scanned = localScanned
		}
		// FinalizeScannedCandies / spec.WithLocalRawRefs are nil/empty-safe, so an empty `scanned`
		// degrades to a boxes-only walk — exactly what a candy-less namespace needs.
		downloads, _ := loaderkit.CollectRemoteRefsOpts(
			sub,
			loaderkit.FinalizeScannedCandies(scanned, nil),
			spec.WithLocalRawRefs(opts, scanned),
			loaderkit.RefsSeamsFromExecutor(ctx, ex),
		)
		if nsLayers, err := loaderkit.ScanCandyFromLocal(scanned, ic, namespaceScanSeams(ctx, ex, downloads, distroCfg, stderrWarn)); err == nil {
			for name, c := range nsLayers {
				if c == nil {
					continue
				}
				// ProjectCandy is the ONE candy projection every scope uses, so an imported candy
				// carries the skill nodes it owns exactly as a root-scope one does — a candy whose
				// only content is its owned skills is not empty (opencharly/sdk#598). This fold is
				// best-effort like the rest of the namespace walk, so a malformed skill node in an
				// imported repo projects the candy without ownership and is reported as a
				// gate-failing warning, never dropped silently: the error is reported BEFORE the
				// ok test, so the guarantee holds whatever ProjectCandy returns beside it.
				m, v, ok, err := deploykit.ProjectCandy(c, name, subUF.PluginKinds["skill"])
				if err != nil {
					stderrWarn(spec.DiagWarning, "namespace %s: %v", child, err)
				}
				if !ok {
					continue
				}
				foldNamespaceCandy(rp, name, m, v)
			}
			deploykit.FillNamespaceBoxViews(sub, nsLayers, ic, child, cv, d, vopts, content, rp)
		}
		fillNamespacedBoxes(ctx, ex, subUF, ic, child, cv, d, includeDisabled, distroCfg, builderCfg, content, rp, ancestors)
	}
}

// foldNamespaceCandy records one candy a namespace scope scanned. The first scope to record a
// candy keeps its view and model; a later scope merges in only the skill ownership it projects,
// because only the scope that authors a candy's skill nodes can see them, and it need not be the
// first to record the candy (deploykit.UnionOwnedSkills). Without the merge an imported carrier
// whose skills live in a scope walked second reads as empty and validate refuses it
// (opencharly/sdk#598, measured on pod-kde-cstream importing distro-arch).
func foldNamespaceCandy(rp *spec.ResolvedProject, name string, m spec.CandyModel, v spec.CandyView) {
	if rp.Candies == nil {
		rp.Candies = map[string]spec.CandyView{}
		rp.CandyModels = map[string]spec.CandyModel{}
	}
	recorded, exists := rp.CandyModels[name]
	if !exists {
		rp.Candies[name] = v
		rp.CandyModels[name] = m
		return
	}
	recorded.Skills = deploykit.UnionOwnedSkills(recorded.Skills, m.Skills)
	rp.CandyModels[name] = recorded
}
