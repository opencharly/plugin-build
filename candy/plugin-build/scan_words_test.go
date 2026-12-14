package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	sdk "github.com/opencharly/sdk"
	pb "github.com/opencharly/spec/proto"
	"github.com/opencharly/spec/spec"
	"google.golang.org/grpc"
)

// noHost is a reverse channel with no host behind it: the loader-threaded leg answers an error, so
// the parse runs with an empty registry snapshot.
type noHost struct{ pb.ExecutorServiceClient }

func (noHost) HostBuild(context.Context, *pb.HostBuildRequest, ...grpc.CallOption) (*pb.HostBuildReply, error) {
	return nil, errors.New("no host")
}

// TestTheRemoteScanLegCarriesTheWords pins that the build engine's candy scan hands on the words a
// composed candy writes, each with its line (DESIGN D-PLUG-4).
func TestTheRemoteScanLegCarriesTheWords(t *testing.T) {
	repo := t.TempDir()
	manifest := filepath.Join(repo, "charly.yml")
	body := "demo:\n    candy:\n        description: a candy\n        plan:\n            - run: install\n              package: {package: ripgrep}\n"
	if err := os.WriteFile(manifest, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	const ref = "github.com/opencharly/layer-demo"
	parse := parseCandyManifestLeg(context.Background(), sdk.NewInProcExecutor(noHost{}), nil)
	got, err := scanRemoteLeg(parse)(repo, ref, map[string]bool{ref: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []spec.WordUse{{Class: "kind", Word: "candy", Line: 2}, {Class: "verb", Word: "package", Line: 6}}
	if got[ref].Manifest != manifest || !reflect.DeepEqual(got[ref].Words, want) {
		t.Errorf("manifest = %q, words = %+v; want %q, %+v", got[ref].Manifest, got[ref].Words, manifest, want)
	}
}
