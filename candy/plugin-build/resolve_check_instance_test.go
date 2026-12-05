package build

import (
	"slices"
	"testing"

	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// A check instance's build scans the charly-packaging node of the running charly's release
// beside its own refs (D-CHK-4), so the envelope holds the node the render installs the build
// under test from; any other build scans exactly its own refs.
func TestCheckInstanceScanAddsTheRunningReleasesPackagingNode(t *testing.T) {
	origExe, origVer := kit.CurrentCharlyExecutable, kit.CharlyVersionOf
	t.Cleanup(func() { kit.CurrentCharlyExecutable, kit.CharlyVersionOf = origExe, origVer })
	kit.CurrentCharlyExecutable = func() (string, error) { return "/scan-test/bin/charly", nil }
	kit.CharlyVersionOf = func(string) (string, error) { return "2026.339.1200", nil }

	own := []spec.ExtraCandyRef{{Ref: "@github.com/opencharly/layer-x:v1", Scope: spec.BoxScope("b")}}
	rr := spec.ResolvedProjectRequest{Dir: "/p", IncludeDisabled: true, ExtraCandyRefs: own, RequestedBoxes: []string{"b"}}

	got, err := checkInstanceScan(rr, true)
	if err != nil {
		t.Fatalf("checkInstanceScan: %v", err)
	}
	want := append(slices.Clone(own), spec.ExtraCandyRef{Ref: "@github.com/opencharly/charly/packaging:v2026.339.1200"})
	if !slices.Equal(got.ExtraCandyRefs, want) {
		t.Errorf("check-instance scan refs = %v, want %v", got.ExtraCandyRefs, want)
	}
	if got.Dir != rr.Dir || got.IncludeDisabled != rr.IncludeDisabled || !slices.Equal(got.RequestedBoxes, rr.RequestedBoxes) {
		t.Errorf("check-instance scan = %+v, want the build's own scope %+v with the node added", got, rr)
	}

	plain, err := checkInstanceScan(rr, false)
	if err != nil || !slices.Equal(plain.ExtraCandyRefs, own) {
		t.Errorf("operator build scan refs = %v (err %v), want its own %v", plain.ExtraCandyRefs, err, own)
	}
}

// A check instance whose running release cannot be read has no packaging node to install the
// build under test from, so its build stops instead of installing the repository's copy.
func TestCheckInstanceScanFailsWithoutTheRunningRelease(t *testing.T) {
	origExe := kit.CurrentCharlyExecutable
	t.Cleanup(func() { kit.CurrentCharlyExecutable = origExe })
	kit.CurrentCharlyExecutable = func() (string, error) { return "", nil }

	if _, err := checkInstanceScan(spec.ResolvedProjectRequest{Dir: "/p"}, true); err == nil {
		t.Error("checkInstanceScan with no running release = nil error, want one")
	}
}
