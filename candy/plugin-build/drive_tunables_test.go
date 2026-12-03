package build

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/opencharly/sdk/buildkit"
	"github.com/opencharly/sdk/kit"
	"github.com/opencharly/spec/spec"
)

// drive_tunables_test.go — how this machine builds is the LOCAL document's build section
// (DESIGN D-STORE-15), and what pruning keeps its operations section (D-STORE-16): read through
// kit.LocalSection, the one reader of that file, and applied by applyDriveTunables. A CLI value
// wins over the section; the build plugin's own default applies where both are absent.

// localSectionFixture writes a per-host document carrying section: and reads it back through the
// same reader the resolve uses.
func localSectionFixture(t *testing.T, body string) spec.DocumentSection {
	t.Helper()
	path := filepath.Join(t.TempDir(), "local.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	section, err := kit.LocalSection(path)
	if err != nil {
		t.Fatalf("LocalSection: %v", err)
	}
	return section
}

func TestApplyDriveTunables_ReadsTheLocalSection(t *testing.T) {
	section := localSectionFixture(t, `section:
  build:
    concurrency: 3
    action_concurrency: 6
    cache: ci
    daemon:
      snapshotter: overlayfs
  operations:
    retention:
      image: 2
`)
	var reply spec.BuildResolveReply
	applyDriveTunables(&reply, spec.BuildRequest{}, section)
	if reply.Concurrency != 3 {
		t.Errorf("Concurrency = %d, want section.build.concurrency 3", reply.Concurrency)
	}
	if reply.ActionConcurrency != 6 {
		t.Errorf("ActionConcurrency = %d, want section.build.action_concurrency 6", reply.ActionConcurrency)
	}
	if reply.Cache != "ci" {
		t.Errorf("Cache = %q, want section.build.cache ci", reply.Cache)
	}
	if reply.Daemon == nil || reply.Daemon.Snapshotter != "overlayfs" {
		t.Errorf("Daemon = %+v, want section.build.daemon", reply.Daemon)
	}
	if reply.Retention == nil || reply.Retention.Image == nil || *reply.Retention.Image != 2 {
		t.Errorf("Retention = %+v, want section.operations.retention", reply.Retention)
	}
}

func TestApplyDriveTunables_TheCLIWinsOverTheSection(t *testing.T) {
	section := localSectionFixture(t, `section:
  build:
    concurrency: 3
    action_concurrency: 6
    cache: ci
`)
	var reply spec.BuildResolveReply
	applyDriveTunables(&reply, spec.BuildRequest{Concurrency: 5, ActionConcurrency: 7, Cache: "none"}, section)
	if reply.Concurrency != 5 || reply.ActionConcurrency != 7 || reply.Cache != "none" {
		t.Errorf("reply = {%d %d %q}, want the CLI's {5 7 none}", reply.Concurrency, reply.ActionConcurrency, reply.Cache)
	}
}

func TestApplyDriveTunables_AutoAndAbsentTakeTheFallbacks(t *testing.T) {
	orig := buildkit.NumCPU
	buildkit.NumCPU = func() int { return 64 }
	t.Cleanup(func() { buildkit.NumCPU = orig })

	// `auto` takes the host's CPU count up to action_concurrency_limit.
	auto := localSectionFixture(t, `section:
  build:
    action_concurrency: auto
    action_concurrency_limit: 12
`)
	var reply spec.BuildResolveReply
	applyDriveTunables(&reply, spec.BuildRequest{}, auto)
	if reply.ActionConcurrency != 12 {
		t.Errorf("auto ActionConcurrency = %d, want the limit 12", reply.ActionConcurrency)
	}

	// A local document with no section: the plugin's own defaults.
	none := localSectionFixture(t, "port_range: {from: 20000, to: 20999}\n")
	reply = spec.BuildResolveReply{}
	applyDriveTunables(&reply, spec.BuildRequest{}, none)
	if reply.Concurrency != concurrencyFallback {
		t.Errorf("Concurrency = %d, want concurrencyFallback %d", reply.Concurrency, concurrencyFallback)
	}
	if reply.ActionConcurrency != buildkit.ActionConcurrencyLimitFallback {
		t.Errorf("ActionConcurrency = %d, want ActionConcurrencyLimitFallback %d", reply.ActionConcurrency, buildkit.ActionConcurrencyLimitFallback)
	}
	if reply.Cache != "" || reply.Daemon != nil || reply.Retention != nil {
		t.Errorf("an absent section must set nothing else: %+v", reply)
	}
}
