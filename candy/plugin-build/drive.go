package build

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"golang.org/x/sync/errgroup"

	"github.com/opencharly/sdk"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// concurrencyFallback is how many boxes build at once (images per DAG level) when neither
// `--concurrency` nor the local document's `section.build.concurrency` (D-STORE-15) sets it.
const concurrencyFallback = 4

// driveConfig is the candy-side drive model — the small set of resolved knobs the drive reads.
// Platform/ActionConcurrency come from the build-resolve reply; Concurrency/Cache are the
// tunables resolved from the CLI and the local document's build section (D-STORE-15); Push/NoCache are raw CLI flags the candy reads
// directly from the BuildRequest (the reply does NOT carry NoCache). Dir is the project dir the
// build runs in; BuildDir is its generated `.build/` tree.
//
// ⚑ RunEngine, not a build engine. The builder is BuildKit — not an engine and never a member of
// the closed engine vocabulary — so the engine this drive resolves is the RUN engine, which is
// what the survivors all want: the privileged builder bootstrap, the inline merge, and the store
// bridge (option (A)) that hands the built image to that engine's store for every later read.
type driveConfig struct {
	RunEngine string // runtime RUN-engine name ("podman"/"docker"/"nerdctl")
	Platform  string // target platform (host-resolved; empty on a push build)
	Cache     string // resolved --cache mode
	Push      bool   // --push
	// PushTargets is the set of image NAMES a --push build publishes: every box this build
	// produced FOR THIS PROJECT -- the explicitly requested box, this project's unqualified
	// authored dependencies, and its auto-intermediates.
	// A box an `import:` namespace supplies is built locally when the build needs it (its current
	// tag may not exist yet), but its package belongs to the repo that sources it, so this repo's
	// token cannot write it and must not try (opencharly/.github#279). Empty when Push is false.
	PushTargets       map[string]bool
	NoCache           bool   // --no-cache
	Concurrency       int    // how many boxes build at once (images per DAG level)
	ActionConcurrency int    // how many IR actions of ONE build run at once
	Dir               string // project dir the build runs in
	BuildDir          string // the generated `.build/` tree inside Dir
	RegistryMirror    string // local charly OCI registry mirrored for ghcr.io/opencharly
	// Daemon is the machine's build-daemon settings (section.build.daemon, D-STORE-15): the GC
	// budget, worker knobs and registry mirror the drive renders into buildkitd.toml.
	Daemon *spec.Buildkit
	// Ex is the executor the ensure contract needs. The drive resolves and builds entirely
	// plugin-side, but a BASE image that is absent locally must be ensured through
	// ensureViaResolveAndBuild (ensure.go), which takes one — and until now no drive path held
	// one, which is why the build could fetch a base it was able to build and die fetching it.
	Ex *sdk.Executor
}

// resolveBuild runs the build-engine RESOLVE PLUGIN-SIDE (K3 U6 inversion): resolveBuildEngine loads
// the project over the K1 loader legs + a small `buildengine-*` host-leg family, resolves boxes/
// intermediates/render-prep/order/envelope + the drive-model itself (pure sdk), and returns the same
// spec.BuildResolveReply (envelope + drive-model, NO Containerfile content) the former host build-prep
// fat seam produced. A resolve FAILURE rides reply.Error (reply-error convention) and is surfaced as a
// Go error. Shared by runBoxBuild + runBoxGenerate (R3). plugin-build renders Containerfiles itself via
// deploykit.Generator (#67 render-DRIVE move).
func resolveBuild(ctx context.Context, ex *sdk.Executor, req spec.BuildRequest, generateOnly bool) (spec.BuildResolveReply, error) {
	reply, err := resolveBuildEngine(ctx, ex, req, generateOnly)
	if err != nil {
		return spec.BuildResolveReply{}, err
	}
	if reply.Error != "" {
		return spec.BuildResolveReply{}, fmt.Errorf("%s", reply.Error)
	}
	return reply, nil
}

// runBoxBuild is the candy-side image-build DRIVE behind the build:box word: it resolves the
// drive-model host-side (build-resolve), builds every selected image with the configured engine
// (per-image lock + inline merge), pushes (podman --push after merge), and returns the built image
// refs (the BuildReply.Written provenance). The engine RESOLVE runs plugin-side (resolveBuildEngine,
// K3 U6); the layer MERGE crosses to verb:oci; the podman exec + the build-order orchestration live HERE.
func runBoxBuild(ctx context.Context, ex *sdk.Executor, req spec.BuildRequest) ([]string, error) {
	return runBoxBuildWithEngine(ctx, ex, req, "")
}

// buildEngineFor picks the engine the BUILD bridges its OCI export into. `build:resolve`
// reports the host-wide runtime engine; a `build:ensure` caller that asked for a DIFFERENT
// run engine must win, or a locally-built image lands in the host engine's store and the
// deploy that asked for containerd never finds it (the alias step fails
// `image "...": not found`, and a pod bed cannot run on containerd).
func buildEngineFor(resolved, requested string) string {
	if requested != "" {
		return requested
	}
	return resolved
}

// runBoxBuildWithEngine is runBoxBuild with an explicit run-engine override. `requested`
// empty preserves the pre-existing host-runtime resolution.
func runBoxBuildWithEngine(ctx context.Context, ex *sdk.Executor, req spec.BuildRequest, requested string) ([]string, error) {
	reply, err := resolveBuild(ctx, ex, req, false)
	if err != nil {
		return nil, err
	}
	cfg := driveConfig{
		RunEngine:         buildEngineFor(reply.EngineName, requested),
		Platform:          reply.Platform,
		Cache:             reply.Cache,
		Push:              req.Push,
		PushTargets:       pushTargets(req, reply),
		NoCache:           req.NoCache,
		Concurrency:       int(reply.Concurrency),
		ActionConcurrency: int(reply.ActionConcurrency),
		Dir:               req.Dir,
		BuildDir:          filepath.Join(buildDir(req.Dir), ".build"),
		// The local charly OCI registry the daemon mirrors ghcr.io to, so a base image
		// built earlier in the same run resolves locally. Set by the deployment's build
		// configuration; empty leaves the daemon's own resolution (upstream registry).
		RegistryMirror: os.Getenv("CHARLY_BUILD_REGISTRY_MIRROR"),
		Daemon:         reply.Daemon,
		Ex:             ex,
	}

	// Render Containerfiles via deploykit.Generator (the render DRIVE, #67).
	containerfiles, err := renderContainerfiles(ctx, ex, reply, req.Dir, req.DevLocalPkg)
	if err != nil {
		return nil, err
	}

	if err := cfg.ensureLocalRegistry(ctx); err != nil {
		return nil, err
	}

	boxByName := make(map[string]spec.BuildResolveBox, len(reply.Boxes))
	for _, b := range reply.Boxes {
		boxByName[b.Name] = b
	}

	// Privileged builder-bootstrap for every `from: builder:` image in the set, staged up
	// front (matches the former host-side pre-pass ordering) before the build loop.
	if err := bootstrapImages(ctx, ex, buildDir(req.Dir), cfg.RunEngine, reply.Boxes); err != nil {
		return nil, err
	}

	builtBoxes, err := cfg.buildImages(ctx, ex, reply, boxByName, containerfiles)
	if err != nil {
		return nil, err
	}
	// No push step here any more: a --push build pushes DURING each image's build (BuildKit's
	// image exporter, one path for every platform), and the driver split it replaces — docker
	// buildx pushing inline vs podman manifest-pushing afterwards — is deleted with the drivers.
	return builtRefs(builtBoxes)
}

// builtRefs ends a build that created images: it invalidates the persistent image-list cache, so
// the next status run re-fetches the list instead of serving a stale one, and returns the built
// refs. A cache that cannot be invalidated is an error of the build.
func builtRefs(builtBoxes []spec.BuildResolveBox) ([]string, error) {
	if err := kit.InvalidateImageCache(); err != nil {
		return nil, err
	}
	built := make([]string, 0, len(builtBoxes))
	for _, box := range builtBoxes {
		built = append(built, box.FullTag)
	}
	return built, nil
}

// runBoxGenerate is the candy-side DRIVE behind the build:generate word: it runs the RESOLVE
// plugin-side (resolveBuildEngine, K3 U6), then renders the .build/ Containerfile tree
// itself via deploykit.Generator + returns the written Containerfile paths. No podman, no
// merge — the generate path builds nothing (#67 render-DRIVE move).
func runBoxGenerate(ctx context.Context, ex *sdk.Executor, req spec.BuildRequest) ([]string, error) {
	reply, err := resolveBuild(ctx, ex, req, true)
	if err != nil {
		return nil, err
	}
	// Render Containerfiles via deploykit.Generator (the render DRIVE).
	containerfiles, err := renderContainerfiles(ctx, ex, reply, req.Dir, req.DevLocalPkg)
	if err != nil {
		return nil, err
	}
	// Return the written Containerfile paths (sorted for determinism).
	written := make([]string, 0, len(containerfiles))
	for name := range containerfiles {
		written = append(written, filepath.Join(req.Dir, ".build", name, "Containerfile"))
	}
	sort.Strings(written)
	return written, nil
}

// buildImages runs the build-order loop over the host-resolved drive-model. A filtered (named)
// selection (reply.Order non-empty) builds sequentially in dependency order; a full build
// (reply.Levels) uses level-based parallelism bounded by c.Concurrency, merging each level before the
// next so children start from a merged (fewer-layer) base image. Returns the built box descriptors
// in build order (the caller derives FullTags + the push list). Mirrors the former host-side
// BuildCmd.buildImages branch-for-branch.
func (c driveConfig) buildImages(ctx context.Context, ex *sdk.Executor, reply spec.BuildResolveReply, boxByName map[string]spec.BuildResolveBox, containerfiles map[string]string) ([]spec.BuildResolveBox, error) {
	var built []spec.BuildResolveBox
	// decided maps a box's RESOLVE-TIME FullTag to the ref the drive actually published (a
	// reused older artifact or a freshly minted CalVer). A child's Containerfile is rewritten
	// with these before it builds, so its ARG BASE_IMAGE / builder FROM name a real artifact
	// (opencharly/charly#1292, option B).
	decided := map[string]string{}

	if len(reply.Order) > 0 {
		// Filtered build: sequential dependency order.
		for _, name := range reply.Order {
			box := boxByName[name]
			ref, err := c.buildImage(ctx, box, containerfiles[name], decided, isAutoTag(box.FullTag))
			if err != nil {
				return nil, fmt.Errorf("building %s: %w", name, err)
			}
			decided[box.FullTag] = ref
			box.FullTag = ref
			boxByName[name] = box
			built = append(built, box)
			if box.MergeAuto {
				c.mergeBox(ctx, ex, box)
			}
		}
		return built, nil
	}

	// Full build: level-based parallelism.
	concurrency := c.Concurrency
	if concurrency < 1 {
		concurrency = concurrencyFallback
	}

	for i, level := range reply.Levels {
		fmt.Fprintf(os.Stderr, "\n=== Build level %d/%d (%d images) ===\n", i+1, len(reply.Levels), len(level))
		// Boxes in one level are independent, so they may read the decided map concurrently;
		// it is written only after the level completes.
		refs := make([]string, len(level))

		if len(level) == 1 {
			// Single image, no need for goroutine overhead.
			name := level[0]
			box := boxByName[name]
			ref, err := c.buildImage(ctx, box, containerfiles[name], decided, isAutoTag(box.FullTag))
			if err != nil {
				return nil, fmt.Errorf("building %s: %w", name, err)
			}
			refs[0] = ref
		} else {
			g, _ := errgroup.WithContext(ctx)
			g.SetLimit(concurrency)

			for idx, name := range level {
				idx, name := idx, name
				box := boxByName[name]
				g.Go(func() error {
					ref, err := c.buildImage(ctx, box, containerfiles[name], decided, isAutoTag(box.FullTag))
					if err != nil {
						return fmt.Errorf("building %s: %w", name, err)
					}
					refs[idx] = ref
					return nil
				})
			}

			if err := g.Wait(); err != nil {
				return nil, err
			}
		}

		// Merge this level before building the next so children start from a merged
		// (fewer-layer) base image.
		for idx, name := range level {
			box := boxByName[name]
			decided[box.FullTag] = refs[idx]
			box.FullTag = refs[idx]
			boxByName[name] = box
			if box.MergeAuto {
				c.mergeBox(ctx, ex, box)
			}
			built = append(built, box)
		}
	}
	return built, nil
}

// mergeBox gates the post-build inline layer merge on the box's MergeAuto and, when set, asks
// verb:oci to run it via InvokeProvider (the F10 peer-dispatch leg — the go-containerregistry
// merge engine lives in candy/plugin-oci now). Engine is the resolved build engine; the per-box
// MaxMB/MaxTotalMB ride from the build-resolve model (box config, 0 → plugin defaults). Like the
// former mergeAfterBuild, a merge failure only WARNS to stderr — it never fails the build; the
// plugin's progress Notes are printed by the ordinary MergeCmd path, not this inline gate.
func (c driveConfig) mergeBox(ctx context.Context, ex *sdk.Executor, box spec.BuildResolveBox) {
	reqJSON, err := json.Marshal(spec.MergeRequest{
		ImageRef:   box.FullTag,
		Engine:     c.RunEngine,
		MaxMB:      int(box.MergeMaxMB),
		MaxTotalMB: int(box.MergeMaxTotalMB),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: merge %s: %v\n", box.Name, err)
		return
	}
	// verb:oci is keyed by an oci_op ENV discriminator; the MergeRequest rides Params.
	envJSON, err := json.Marshal(map[string]string{"oci_op": "merge"})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: merge %s: %v\n", box.Name, err)
		return
	}
	replyJSON, err := ex.InvokeProvider(ctx, "verb", "oci", sdk.OpRun, reqJSON, envJSON, sdk.InvokeProviderOpts{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: merge %s: %v\n", box.Name, err)
		return
	}
	var reply spec.MergeReply
	if err := json.Unmarshal(replyJSON, &reply); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: merge %s: %v\n", box.Name, err)
		return
	}
	for _, note := range reply.Notes {
		fmt.Fprintln(os.Stderr, note)
	}
	if reply.Error != "" {
		fmt.Fprintf(os.Stderr, "Warning: merge %s: %s\n", box.Name, reply.Error)
	}
}

// errString flattens an error to its message (empty for nil) for the reply-error convention: a
// build failure rides spec.BuildReply.Error while the RPC itself succeeds.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
