package build

import (
	"errors"
	"reflect"
	"testing"

	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// TestAnImageListThatCannotBeInvalidatedFailsTheBuild pins that the end of a build returns the
// cache's error (DESIGN D-LAW-5), and the built refs when the cache is invalidated.
func TestAnImageListThatCannotBeInvalidatedFailsTheBuild(t *testing.T) {
	orig := kit.InvalidateImageCache
	t.Cleanup(func() { kit.InvalidateImageCache = orig })
	boxes := []spec.BuildResolveBox{{FullTag: "ghcr.io/opencharly/demo:2026.348.0001"}}

	broken := errors.New("cache cannot be opened")
	kit.InvalidateImageCache = func() error { return broken }
	if refs, err := builtRefs(boxes); !errors.Is(err, broken) || refs != nil {
		t.Errorf("builtRefs with a broken cache = %v, %v; want the cache's error and no refs", refs, err)
	}

	kit.InvalidateImageCache = func() error { return nil }
	refs, err := builtRefs(boxes)
	if err != nil || !reflect.DeepEqual(refs, []string{"ghcr.io/opencharly/demo:2026.348.0001"}) {
		t.Errorf("builtRefs = %v, %v", refs, err)
	}
}
