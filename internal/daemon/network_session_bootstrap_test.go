package daemon

import (
	"context"
	"testing"

	"github.com/AidarKhusainov/podlaz/internal/api"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
)

func TestProtectedReplacementCannotInheritAnotherServersBootstrap(t *testing.T) {
	for _, target := range []string{"192.0.2.20", "replacement.example.test"} {
		t.Run(target, func(t *testing.T) {
			manager := NewXrayManager(t.TempDir())
			store := newNetworkSessionStateStore(manager.runtimeDir(), nil)
			previous := testContinuationRequest()
			if _, err := store.BeginOrResume(previous); err != nil {
				t.Fatal(err)
			}
			protection := testArmedPrivacyProtection()
			if err := store.SetProtection(&protection); err != nil {
				t.Fatal(err)
			}
			request := previous
			request.Handoff = api.HandoffReplacePodlaz
			request.Profile.ID = "profile-replacement"
			request.Profile.Server = target
			if _, err := store.BeginOrResume(request); err != nil {
				t.Fatal(err)
			}

			manager.snapshotCollector = func(_ context.Context, opts netsnapshot.Options) netsnapshot.Snapshot {
				return netsnapshot.Snapshot{ServerRoute: netsnapshot.Route{Destination: opts.Server}}
			}
			got := manager.collectTunResourceSnapshot(context.Background(), netsnapshot.Options{Server: target})
			if got.ServerRoute.Destination != target {
				t.Fatalf("replacement preflight looked up %q, want target %q", got.ServerRoute.Destination, target)
			}
		})
	}
}
