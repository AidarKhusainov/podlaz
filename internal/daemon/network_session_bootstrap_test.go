package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/AidarKhusainov/podlaz/internal/api"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
	"github.com/AidarKhusainov/podlaz/internal/profile"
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

func TestProtectedReplacementPinsCandidateUntilCommitOrCrashRecovery(t *testing.T) {
	for _, outcome := range []string{"commit", "crash"} {
		t.Run(outcome, func(t *testing.T) {
			ctx := context.Background()
			store, plan := seededPrivacyReplacementState(t)
			state, _, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			source := protectedTunReplacementSource{
				Kind:        protectedTunReplacementActive,
				Request:     state.Replacement.PreviousRequest,
				Protection:  *state.Replacement.PreviousProtection,
				Transaction: issue245DesiredRevalidationTransaction(),
			}
			endpoint, err := protectedReplacementBootstrap(ctx, source, state.Request, func(queryCtx context.Context, address planner.TunAddressPlan, name string) ([]string, error) {
				if _, ok := queryCtx.Deadline(); !ok || address.Interface != "podlaz0" || address.LinkIndex != 9 || name != state.Request.Profile.Server {
					t.Fatal("candidate DNS was not bounded and scoped to the source transaction")
				}
				return []string{"192.0.2.20", "192.0.2.21"}, nil
			})
			if err != nil || endpoint != "192.0.2.20" {
				t.Fatalf("candidate endpoint=%q, err=%v", endpoint, err)
			}
			plan.ServerBypass.Destination = endpoint + "/32"
			executor := &replacementRecoveryExecutor{exists: true, live: []string{"192.0.2.10"}}
			lifecycle := privacyEnvelopeLifecycle{store: store, executor: executor}
			if err := lifecycle.PrepareReplacement(ctx, plan); err != nil {
				t.Fatal(err)
			}
			if _, ok, err := networkSessionBootstrapServer(store, state.Request.Profile.ID); ok || err != nil {
				t.Fatalf("widened union granted resume authority, ok=%t err=%v", ok, err)
			}
			wantID, wantIP := source.Request.Profile.ID, "192.0.2.10"
			if outcome == "commit" {
				if err := lifecycle.Arm(ctx, plan); err != nil {
					t.Fatal(err)
				}
				if err := lifecycle.Verify(ctx); err != nil {
					t.Fatal(err)
				}
				if err := store.CommitReplacement(); err != nil {
					t.Fatal(err)
				}
				wantID, wantIP = state.Request.Profile.ID, endpoint
			} else if _, _, err := reconcileNetworkSessionProtection(ctx, store, executor); err != nil {
				t.Fatal(err)
			}
			got, ok, err := networkSessionBootstrapServer(store, wantID)
			if err != nil || !ok || got != wantIP || len(executor.live) != 1 || executor.live[0] != wantIP {
				t.Fatalf("resume=%q live=%v err=%v, want %s", got, executor.live, err, wantIP)
			}
		})
	}
}

func TestProtectedReplacementDoesNotResolveLiteralsRepairsOrMarkedProfiles(t *testing.T) {
	source := protectedTunReplacementSource{Kind: protectedTunReplacementDegraded, Request: testContinuationRequest(), Protection: testArmedPrivacyProtection()}
	target := source.Request
	target.Handoff = api.HandoffReplacePodlaz
	noDNS := func(context.Context, planner.TunAddressPlan, string) ([]string, error) {
		t.Fatal("unexpected DNS lookup")
		return nil, nil
	}
	ctx := context.Background()
	if got, err := protectedReplacementBootstrap(ctx, source, target, noDNS); err != nil || got != "192.0.2.10" {
		t.Fatalf("same request rebuild=%q err=%v", got, err)
	}
	target.Profile.Server = "192.0.2.20"
	if got, err := protectedReplacementBootstrap(ctx, source, target, noDNS); err != nil || got != target.Profile.Server {
		t.Fatalf("different literal=%q err=%v", got, err)
	}
	target.Profile.Server = "replacement.example.test"
	if _, err := protectedReplacementBootstrap(ctx, source, target, noDNS); err == nil {
		t.Fatal("degraded source allowed direct hostname lookup")
	}
	target.Profile.Protocol = profile.ProtocolXrayJSON
	if _, err := protectedReplacementBootstrap(ctx, source, target, noDNS); err == nil {
		t.Fatal("mixed endpoint and marked protection")
	}
	source.Protection.CompositionVersion = privacyEnvelopeMarkedCompositionVersion
	source.Protection.BootstrapIPv4 = nil
	source.Protection.EgressMarks = []uint32{1234}
	for _, protocol := range []string{profile.ProtocolXrayJSON, "vmess", "trojan", "shadowsocks"} {
		target.Profile.Protocol = protocol
		if got, err := protectedReplacementBootstrap(ctx, source, target, noDNS); err != nil || got != "" {
			t.Fatalf("marked %s bootstrap=%q err=%v", protocol, got, err)
		}
	}
}

func TestProtectedReplacementRejectsUnprovenCandidateDNS(t *testing.T) {
	source := protectedTunReplacementSource{
		Kind:        protectedTunReplacementActive,
		Request:     testContinuationRequest(),
		Protection:  testArmedPrivacyProtection(),
		Transaction: issue245DesiredRevalidationTransaction(),
	}
	target := source.Request
	target.Profile.Server = "replacement.example.test"
	target.Handoff = api.HandoffReplacePodlaz
	ctx := context.Background()
	cause := errors.New("query failed for " + target.Profile.Server)
	resolve := func(context.Context, planner.TunAddressPlan, string) ([]string, error) {
		return []string{"192.0.2.20"}, cause
	}
	if got, err := protectedReplacementBootstrap(ctx, source, target, resolve); got != "" || !errors.Is(err, cause) || strings.Contains(err.Error(), target.Profile.Server) {
		t.Fatalf("DNS error not retained privately, got=%q err=%v", got, err)
	}
	source.Transaction.DesiredPlan.TUNAddress.LinkIndex = 0
	if got, err := protectedReplacementBootstrap(ctx, source, target, resolve); got != "" || err == nil || errors.Is(err, cause) {
		t.Fatalf("missing source identity allowed DNS, got=%q err=%v", got, err)
	}
}
