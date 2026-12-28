package daemon

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AidarKhusainov/podlaz/internal/api"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
)

type verifiedConnectSpy struct {
	calls          atomic.Int32
	store          networkSessionStateStore
	protectOnFirst bool
	firstEntered   chan struct{}
	releaseFirst   <-chan struct{}
}

func (s *verifiedConnectSpy) Connect(ctx context.Context, req api.ConnectRequest) (api.LifecycleResponse, error) {
	if s.calls.Add(1) == 1 {
		if s.protectOnFirst {
			p := testArmedPrivacyProtection()
			if err := s.store.SetProtection(&p); err != nil {
				return api.LifecycleResponse{}, err
			}
		}
		if s.firstEntered != nil {
			close(s.firstEntered)
		}
		if s.releaseFirst != nil {
			select {
			case <-s.releaseFirst:
			case <-ctx.Done():
				return api.LifecycleResponse{}, ctx.Err()
			}
		}
	}
	return api.LifecycleResponse{
		Connection: "active", Mode: planner.ModeTun,
		ProfileID: req.Profile.ID, ProfileName: req.Profile.Name,
		Proxy: "active", TUN: "active",
	}, nil
}

func (s *verifiedConnectSpy) Disconnect(context.Context) (api.LifecycleResponse, error) {
	return api.LifecycleResponse{Connection: "inactive", Proxy: "inactive", TUN: "disabled"}, nil
}

func verifiedConnectStatus(req api.ConnectRequest) api.StatusResponse {
	return api.StatusResponse{
		Daemon: "running", Service: api.ServiceManual, Connection: "active",
		Mode: planner.ModeTun, ProfileID: req.Profile.ID, ProfileName: req.Profile.Name,
		RuntimeDirectory: "/run/podlaz", ActiveTransactionID: "tx-verified",
		Proxy: "active", TUN: "active",
		TunHealth: &api.TunHealthStatus{State: api.TunHealthVerified, NetworkGeneration: 1},
	}
}

func TestVerifiedRepeatedConnectDoesNotRewriteDurableAuthorityOrRestartCore(t *testing.T) {
	continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
	original := testContinuationRequest()
	if err := continuation.Save(original); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(continuation.stateStore().path())
	if err != nil {
		t.Fatal(err)
	}
	spy := &verifiedConnectSpy{}
	lifecycle := newNetworkSessionLifecycle(spy, continuation)
	lifecycle.verifiedStatus = func(context.Context) api.StatusResponse {
		return verifiedConnectStatus(original)
	}

	for _, policy := range []string{api.HandoffBlock, api.HandoffReplacePodlaz} {
		request := original
		request.Handoff = policy
		response, err := newLifecycleOperationLock().wrap(lifecycle).Connect(context.Background(), request)
		if err != nil || response.Connection != "active" || response.ProfileID != original.Profile.ID {
			t.Fatalf("idempotent %s connect: response=%#v err=%v", policy, response, err)
		}
	}
	if got := spy.calls.Load(); got != 0 {
		t.Fatalf("idempotent connect restarted core %d times", got)
	}
	after, err := os.ReadFile(continuation.stateStore().path())
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("idempotent connect rewrote durable Network Session or its protection")
	}
}

func TestVerifiedConnectNoOpRequiresExactLiveAndDurableEvidence(t *testing.T) {
	for _, tt := range []struct {
		name          string
		changeRequest func(*api.ConnectRequest)
		changeStatus  func(*api.StatusResponse)
		noProtection  bool
	}{
		{name: "different profile id", changeRequest: func(req *api.ConnectRequest) {
			req.Profile.ID = "other-profile"
			req.Profile.Name = "Other profile"
		}},
		{name: "same id changed endpoint", changeRequest: func(req *api.ConnectRequest) {
			req.Profile.Server = "changed.example.test"
		}},
		{name: "missing armed privacy authority", noProtection: true},
		{name: "missing verified health", changeStatus: func(s *api.StatusResponse) {
			s.TunHealth = nil
		}},
		{name: "revalidating generation", changeStatus: func(s *api.StatusResponse) {
			s.TunHealth = &api.TunHealthStatus{State: api.TunHealthRevalidating, Classification: api.TunHealthUplinkRevalidating, NetworkGeneration: 2}
		}},
		{name: "missing active transaction", changeStatus: func(s *api.StatusResponse) {
			s.ActiveTransactionID = ""
		}},
		{name: "status inspection incomplete", changeStatus: func(s *api.StatusResponse) {
			s.InspectionWarnings = []api.RecoveryWarning{{Target: "ownership", Message: "incomplete"}}
		}},
		{name: "startup scan incomplete", changeStatus: func(s *api.StatusResponse) {
			s.StartupScan = &api.StartupScanStatus{Status: api.StartupScanStatusIncomplete}
		}},
		{name: "status from another generation", changeStatus: func(s *api.StatusResponse) {
			s.ProfileID = "other-profile"
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
			original := testContinuationRequest()
			if err := continuation.Save(original); err != nil {
				t.Fatal(err)
			}
			if !tt.noProtection {
				protection := testArmedPrivacyProtection()
				if err := continuation.stateStore().SetProtection(&protection); err != nil {
					t.Fatal(err)
				}
			}
			request := original
			request.Handoff = api.HandoffReplacePodlaz
			if tt.changeRequest != nil {
				tt.changeRequest(&request)
			}
			status := verifiedConnectStatus(original)
			if tt.changeStatus != nil {
				tt.changeStatus(&status)
			}
			spy := &verifiedConnectSpy{}
			lifecycle := newNetworkSessionLifecycle(spy, continuation)
			lifecycle.verifiedStatus = func(context.Context) api.StatusResponse { return status }
			if _, err := lifecycle.Connect(context.Background(), request); err != nil {
				t.Fatalf("non-noop connect: %v", err)
			}
			if got := spy.calls.Load(); got != 1 {
				t.Fatalf("unverified/changed intent incorrectly reported no-op: core calls=%d", got)
			}
		})
	}
}

func TestProtectedMismatchIsTypedConflictWithoutTouchingAuthority(t *testing.T) {
	continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
	original := testContinuationRequest()
	if err := continuation.Save(original); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}
	before, _, err := continuation.stateStore().Load()
	if err != nil {
		t.Fatal(err)
	}
	blocked := original
	blocked.Profile.ID = "different"
	blocked.Profile.Server = "different.example.test"
	_, err = continuation.stateStore().BeginOrResume(blocked)
	if !errors.Is(err, errProtectedNetworkSessionChangeWithoutHandoff) {
		t.Fatalf("protected mismatch error=%v", err)
	}
	// Continuation.Save wraps this sentinel before the HTTP handler sees it.
	// The public conflict must remain typed and actionable without surfacing
	// the internal one-shot handoff policy.
	wrapped := errors.Join(errors.New("persist network session continuation"), err)
	if got := daemonAPIHTTPStatusCode(wrapped); got != 409 {
		t.Fatalf("blocked switch HTTP status=%d, want 409", got)
	}
	if !strings.Contains(wrapped.Error(), "podlaz debug doctor --tun") ||
		strings.Contains(wrapped.Error(), "replace-podlaz") {
		t.Fatalf("protected conflict exposed internal handoff policy or lacks safe guidance: %v", wrapped)
	}
	after, _, err := continuation.stateStore().Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("blocked switch altered exact protection authority: err=%v", err)
	}
}

type incompleteReplacementSpy struct {
	calls []string
	cause error
}

func (s *incompleteReplacementSpy) Connect(_ context.Context, req api.ConnectRequest) (api.LifecycleResponse, error) {
	s.calls = append(s.calls, req.Profile.ID)
	return api.LifecycleResponse{}, withTunFailurePhase("network-apply", "synthetic-tx", "failed", s.cause)
}

func (s *incompleteReplacementSpy) Disconnect(context.Context) (api.LifecycleResponse, error) {
	return api.LifecycleResponse{}, nil
}

func TestIncompleteProtectedReplacementKeepsAuthorityAndDoesNotStartOldCore(t *testing.T) {
	continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
	original := testContinuationRequest()
	if err := continuation.Save(original); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}
	target := original
	target.Profile.ID = "target"
	target.Profile.Server = "target.example.test"
	target.Handoff = api.HandoffReplacePodlaz
	cause := errors.New("private candidate rollback details")
	spy := &incompleteReplacementSpy{cause: cause}
	lifecycle := newNetworkSessionLifecycle(spy, continuation)

	_, err := lifecycle.Connect(context.Background(), target)
	if !errors.Is(err, cause) || daemonAPIHTTPStatusCode(err) != 503 {
		t.Fatalf("incomplete replacement must return typed 503 retaining private cause: %v", err)
	}
	if strings.Contains(err.Error(), "private candidate") {
		t.Fatalf("public incomplete rollback error exposed private cause: %s", err)
	}
	if len(spy.calls) != 1 || spy.calls[0] != target.Profile.ID {
		t.Fatalf("incomplete rollback started old core: calls=%#v", spy.calls)
	}
	state, exists, loadErr := continuation.stateStore().Load()
	if loadErr != nil || !exists || state.Replacement == nil ||
		state.Protection == nil || state.Request.Profile.ID != target.Profile.ID {
		t.Fatalf("incomplete replacement lost recoverable authority: exists=%v err=%v state=%#v", exists, loadErr, state)
	}
}

func TestSerializedConnectsUsePostAdmissionStateForNoOpAndConflict(t *testing.T) {
	for _, tt := range []struct {
		name          string
		secondProfile bool
		wantConflict  bool
	}{
		{name: "same profile is a single generation"},
		{name: "stale second profile cannot bypass protected handoff", secondProfile: true, wantConflict: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
			first := testContinuationRequest()
			second := first
			if tt.secondProfile {
				second.Profile.ID = "second"
				second.Profile.Server = "second.example.test"
			}
			entered := make(chan struct{})
			release := make(chan struct{})
			spy := &verifiedConnectSpy{
				store: continuation.stateStore(), protectOnFirst: true,
				firstEntered: entered, releaseFirst: release,
			}
			lifecycle := newNetworkSessionLifecycle(spy, continuation)
			lifecycle.verifiedStatus = func(context.Context) api.StatusResponse {
				return verifiedConnectStatus(first)
			}
			locked := newLifecycleOperationLock().wrap(lifecycle)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			firstDone := make(chan error, 1)
			go func() {
				_, err := locked.Connect(ctx, first)
				firstDone <- err
			}()
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("first generation did not enter")
			}

			secondDone := make(chan error, 1)
			go func() {
				_, err := locked.Connect(ctx, second)
				secondDone <- err
			}()
			select {
			case err := <-secondDone:
				t.Fatalf("queued second connect returned before first completed: %v", err)
			case <-time.After(25 * time.Millisecond):
			}
			close(release)
			if err := <-firstDone; err != nil {
				t.Fatalf("first connect: %v", err)
			}
			secondErr := <-secondDone
			if tt.wantConflict && (!errors.Is(secondErr, errProtectedNetworkSessionChangeWithoutHandoff) || daemonAPIHTTPStatusCode(secondErr) != 409) {
				t.Fatalf("stale second connect error=%v, want typed 409", secondErr)
			}
			if !tt.wantConflict && secondErr != nil {
				t.Fatalf("same-profile concurrent connect: %v", secondErr)
			}
			if got := spy.calls.Load(); got != 1 {
				t.Fatalf("serialized operations started %d cores, want one", got)
			}
			state, exists, err := continuation.stateStore().Load()
			if err != nil || !exists || state.Request.Profile.ID != first.Profile.ID ||
				state.Protection == nil || state.Replacement != nil {
				t.Fatalf("concurrent connect lost first protected generation: state=%#v err=%v", state, err)
			}
		})
	}
}

// Unknown failure after entering protected replacement cannot erase pending
// durable rollback authority or start the old generation over candidate state.
func TestUnknownProtectedReplacementFailureWithPendingAuthorityFailsClosed(t *testing.T) {
	continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
	previous := testContinuationRequest()
	if err := continuation.Save(previous); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}
	target := previous
	target.Profile.ID = "replacement"
	target.Profile.Server = "replacement.example.test"
	target.Handoff = api.HandoffReplacePodlaz
	spy := &protectedPrivacyFailureSpy{err: errors.New("candidate outcome unknown")}
	_, err := newNetworkSessionLifecycle(spy, continuation).Connect(context.Background(), target)
	var blocked protectedReplacementCleanupError
	if !errors.As(err, &blocked) || daemonAPIHTTPStatusCode(err) != 503 {
		t.Fatalf("unknown candidate outcome returned non-cleanup error: %v", err)
	}
	if len(spy.calls) != 1 || spy.calls[0] != target.Profile.ID {
		t.Fatalf("started previous core with pending candidate: %#v", spy.calls)
	}
	state, exists, loadErr := continuation.stateStore().Load()
	if loadErr != nil || !exists || state.Replacement == nil || state.Protection == nil {
		t.Fatalf("pending protected rollback authority missing: state=%#v err=%v", state, loadErr)
	}
}

type protectedPrivacyFailureSpy struct {
	calls []string
	err   error
}

func (s *protectedPrivacyFailureSpy) Connect(_ context.Context, req api.ConnectRequest) (api.LifecycleResponse, error) {
	s.calls = append(s.calls, req.Profile.ID)
	return api.LifecycleResponse{}, s.err
}

func (s *protectedPrivacyFailureSpy) Disconnect(context.Context) (api.LifecycleResponse, error) {
	return api.LifecycleResponse{}, nil
}

// Exact barrier cleanup can fail even when the transaction rollback completed
// or when a later stage is labelled "not-started". Neither permits a reconnect.
func TestIncompletePrivacyReconciliationDominatesCompletedTransactionAndPreflight(t *testing.T) {
	for _, phase := range []string{"completed", "not-started"} {
		t.Run(phase, func(t *testing.T) {
			continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
			previous := testContinuationRequest()
			if err := continuation.Save(previous); err != nil {
				t.Fatal(err)
			}
			protection := testArmedPrivacyProtection()
			if err := continuation.stateStore().SetProtection(&protection); err != nil {
				t.Fatal(err)
			}
			target := previous
			target.Profile.ID = "target"
			target.Handoff = api.HandoffReplacePodlaz
			private := errors.New("private failed nft composition")
			cause := protectedReplacementCleanupError{
				cause: withTunFailurePhase("network-apply", "tx-a", phase, private),
			}
			spy := &protectedPrivacyFailureSpy{err: cause}
			_, err := newNetworkSessionLifecycle(spy, continuation).Connect(context.Background(), target)
			if !errors.Is(err, private) || daemonAPIHTTPStatusCode(err) != 503 {
				t.Fatalf("incomplete privacy reconciliation was downgraded: %v", err)
			}
			if len(spy.calls) != 1 {
				t.Fatalf("previous data-plane started over incomplete barrier: %#v", spy.calls)
			}
			if strings.Contains(err.Error(), "private failed nft") {
				t.Fatalf("sanitized HTTP error exposed private cleanup details: %v", err)
			}
			state, exists, loadErr := continuation.stateStore().Load()
			if loadErr != nil || !exists || state.Replacement == nil || state.Protection == nil {
				t.Fatalf("lost durable barrier reconciliation authority: state=%#v err=%v", state, loadErr)
			}
		})
	}
}

type previousReconnectFailureSpy struct {
	store       networkSessionStateStore
	target      string
	targetCause error
	preflight   bool
	restored    api.ConnectRequest
	restoreErr  error
	calls       []string
}

func (s *previousReconnectFailureSpy) Connect(_ context.Context, req api.ConnectRequest) (api.LifecycleResponse, error) {
	s.calls = append(s.calls, req.Profile.ID)
	if req.Profile.ID == s.target {
		if s.preflight {
			return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", s.targetCause)
		}
		// Simulate inner exact transaction/barrier restoration before the
		// outer lifecycle independently reconnects the previous data plane.
		if err := s.store.RestoreReplacement(); err != nil {
			return api.LifecycleResponse{}, err
		}
		return api.LifecycleResponse{}, withTunFailurePhase("connectivity-verify", "tx-target", "completed", s.targetCause)
	}
	s.restored = req
	return api.LifecycleResponse{}, s.restoreErr
}

func (s *previousReconnectFailureSpy) Disconnect(context.Context) (api.LifecycleResponse, error) {
	return api.LifecycleResponse{}, nil
}

func TestRestoringProtectedSessionDoesNotReplayItsOriginalHandoff(t *testing.T) {
	for _, stage := range []string{"preflight", "rolled-back"} {
		t.Run(stage, func(t *testing.T) {
			continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
			previous := testContinuationRequest()
			previous.Handoff = api.HandoffReplacePodlaz
			store := continuation.stateStore()
			initial, err := store.BeginOrResume(previous)
			if err != nil {
				t.Fatal(err)
			}
			protection := testArmedPrivacyProtection()
			if err := store.SetProtection(&protection); err != nil {
				t.Fatal(err)
			}
			target := previous
			target.Profile.ID = "candidate"
			target.Profile.Server = "candidate.example.test"
			cause := errors.New("candidate rejected")
			spy := &previousReconnectFailureSpy{
				store: store, target: target.Profile.ID, targetCause: cause, preflight: stage == "preflight",
			}
			if spy.preflight {
				spy.restoreErr = errConnectionAlreadyActive
			}
			lifecycle := newNetworkSessionLifecycle(spy, continuation)
			lifecycle.verifiedStatus = func(context.Context) api.StatusResponse {
				return verifiedConnectStatus(previous)
			}
			_, err = lifecycle.Connect(context.Background(), target)
			var candidate replacementCandidateError
			if !errors.Is(err, cause) || !errors.As(err, &candidate) || !candidate.restored {
				t.Fatalf("previous generation should be restored and candidate failure preserved: %v", err)
			}
			want := previous
			want.Handoff = api.HandoffBlock
			state, exists, err := store.Load()
			if err != nil || !exists || state.SessionID != initial.SessionID || state.Replacement != nil ||
				!reflect.DeepEqual(state.Protection, &protection) || !reflect.DeepEqual(state.Request, want) ||
				!reflect.DeepEqual(spy.restored, want) {
				t.Fatalf("restoration replayed handoff or changed protected authority: persisted=%q restored=%q pending=%t err=%v",
					state.Request.Handoff, spy.restored.Handoff, state.Replacement != nil, err)
			}
			if _, err := lifecycle.Connect(context.Background(), previous); err != nil || len(spy.calls) != 2 {
				t.Fatalf("verified previous generation must remain a no-op after rollback: calls=%d err=%v", len(spy.calls), err)
			}
		})
	}
}

func TestPreviousProtectedGenerationFailureAfterRollbackIsRecoveryRequired(t *testing.T) {
	continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
	previous := testContinuationRequest()
	if err := continuation.Save(previous); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}

	target := previous
	target.Profile.ID = "replacement"
	target.Handoff = api.HandoffReplacePodlaz
	spy := &previousReconnectFailureSpy{
		store: continuation.stateStore(), target: target.Profile.ID,
		targetCause: errors.New("candidate credentials rejected"),
		restoreErr:  errors.New("previous generation revalidation failed"),
	}
	response, err := newNetworkSessionLifecycle(spy, continuation).Connect(context.Background(), target)
	var recoveryRequired protectedPreviousGenerationRestoreError
	if !errors.As(err, &recoveryRequired) || daemonAPIHTTPStatusCode(err) != 503 {
		t.Fatalf("failed old-generation revalidation must be recovery-required: %v", err)
	}
	if response.Connection == "active" || strings.Contains(err.Error(), "credentials rejected") ||
		strings.Contains(err.Error(), "revalidation failed") {
		t.Fatalf("failed restore leaked private cause or false active: response=%#v error=%v", response, err)
	}
	if !reflect.DeepEqual(spy.calls, []string{"replacement", previous.Profile.ID}) {
		t.Fatalf("unexpected recovery order: %#v", spy.calls)
	}
	state, exists, stateErr := continuation.stateStore().Load()
	if stateErr != nil || !exists || state.Protection == nil ||
		state.Intent != networkSessionIntentResume || state.Request.Profile.ID != previous.Profile.ID {
		t.Fatalf("failed revalidation erased old protected recovery authority: state=%#v err=%v", state, stateErr)
	}
}

type transitionalPrivacyFailureLifecycle struct {
	store networkSessionStateStore
	calls int
	cause error
}

func (s *transitionalPrivacyFailureLifecycle) Connect(_ context.Context, _ api.ConnectRequest) (api.LifecycleResponse, error) {
	s.calls++
	state, exists, err := s.store.Load()
	if err != nil || !exists || state.Replacement == nil || state.Protection == nil {
		return api.LifecycleResponse{}, errors.New("missing exact replacement fixture")
	}
	// The target's data-plane transaction has not started, but widening the
	// previous barrier already persisted transitional exact ownership.
	widened := cloneNetworkSessionProtection(*state.Protection)
	widened.State = networkSessionProtectionArming
	widened.PreviousBootstrapIPv4 = []string{"192.0.2.10"}
	widened.BootstrapIPv4 = []string{"192.0.2.10", "192.0.2.20"}
	if err := s.store.SetProtection(&widened); err != nil {
		return api.LifecycleResponse{}, err
	}
	return api.LifecycleResponse{}, withTunFailurePhase("privacy-envelope-replace", "", "not-started", s.cause)
}

func (s *transitionalPrivacyFailureLifecycle) Disconnect(context.Context) (api.LifecycleResponse, error) {
	return api.LifecycleResponse{}, nil
}

func TestUnconvergedPrivacyTransitionCannotBeRestoredFromPreflightLabel(t *testing.T) {
	continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
	first := testContinuationRequest()
	if err := continuation.Save(first); err != nil {
		t.Fatal(err)
	}
	protection := testNetworkSessionProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}
	second := first
	second.Profile.ID = "next"
	second.Profile.Server = "next.example.test"
	second.Handoff = api.HandoffReplacePodlaz
	cause := errors.New("private atomic privacy replace failure")
	spy := &transitionalPrivacyFailureLifecycle{store: continuation.stateStore(), cause: cause}
	lifecycle := newNetworkSessionLifecycle(spy, continuation)

	_, err := lifecycle.Connect(context.Background(), second)
	if !errors.Is(err, cause) || daemonAPIHTTPStatusCode(err) != 503 {
		t.Fatalf("unconverged protected transition must remain recovery-required: %v", err)
	}
	if strings.Contains(err.Error(), "private atomic") {
		t.Fatalf("private failure leaked in conflict response: %v", err)
	}
	if spy.calls != 1 {
		t.Fatalf("previous data plane was started before exact reconciliation: calls=%d", spy.calls)
	}
	state, exists, loadErr := continuation.stateStore().Load()
	if loadErr != nil || !exists || state.Replacement == nil || state.Protection == nil {
		t.Fatalf("transition lost exact cleanup authority: state=%#v err=%v", state, loadErr)
	}
	if state.Request.Profile.ID != second.Profile.ID ||
		state.Protection.State != networkSessionProtectionArming ||
		len(state.Protection.PreviousBootstrapIPv4) != 1 ||
		len(state.Protection.BootstrapIPv4) != 2 {
		t.Fatalf("unconverged privacy composition was overwritten: %#v", state)
	}
}

func TestProtectedPreviousGenerationActiveConflictRequiresVerifiedExactAuthority(t *testing.T) {
	for _, tt := range []struct {
		name     string
		status   func(api.ConnectRequest) api.StatusResponse
		verified bool
	}{
		{name: "status unavailable remains recovery required"},
		{name: "wrong currently active profile remains recovery required", status: func(req api.ConnectRequest) api.StatusResponse {
			result := verifiedConnectStatus(req)
			result.ProfileID = "other-profile"
			return result
		}},
		{name: "degraded previous generation remains recovery required", status: func(req api.ConnectRequest) api.StatusResponse {
			result := verifiedConnectStatus(req)
			result.TunHealth = &api.TunHealthStatus{
				State: api.TunHealthDegraded, Classification: api.TunHealthConnectivityFailed, NetworkGeneration: 2,
			}
			return result
		}},
		{name: "same verified protected old generation accepts already-active conflict", status: verifiedConnectStatus, verified: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			continuation := newNetworkSessionContinuationStore(t.TempDir(), fixedBootID("boot-a"))
			old := testContinuationRequest()
			if err := continuation.Save(old); err != nil {
				t.Fatal(err)
			}
			protection := testArmedPrivacyProtection()
			if err := continuation.stateStore().SetProtection(&protection); err != nil {
				t.Fatal(err)
			}
			target := old
			target.Profile.ID = "new"
			target.Profile.Server = "new.example.test"
			target.Handoff = api.HandoffReplacePodlaz
			cause := newTunVerificationError("system-resolver", "target DNS failure", errors.New("private target details"))
			spy := &previousReconnectFailureSpy{
				store:       continuation.stateStore(),
				target:      target.Profile.ID,
				targetCause: cause,
				restoreErr:  errConnectionAlreadyActive,
			}
			lifecycle := newNetworkSessionLifecycle(spy, continuation)
			if tt.status != nil {
				lifecycle.verifiedStatus = func(context.Context) api.StatusResponse {
					return tt.status(old)
				}
			}
			response, err := lifecycle.Connect(context.Background(), target)
			if err == nil || response.Connection == "active" ||
				len(spy.calls) != 2 {
				t.Fatalf("failed target unexpectedly claimed active: response=%#v err=%v calls=%#v", response, err, spy.calls)
			}
			var restoreBlocked protectedPreviousGenerationRestoreError
			if got := errors.As(err, &restoreBlocked); got == tt.verified {
				t.Fatalf("restoration verification mismatch: blocked=%v verified=%v err=%v", got, tt.verified, err)
			}
			if daemonAPIHTTPStatusCode(err) != 503 {
				t.Fatalf("attempt must report typed verification/recovery failure: %v", err)
			}
			state, exists, loadErr := continuation.stateStore().Load()
			if loadErr != nil || !exists || state.Protection == nil ||
				state.Request.Profile.ID != old.Profile.ID || state.Intent != networkSessionIntentResume {
				t.Fatalf("restore lost durable protected prior authority: state=%#v err=%v", state, loadErr)
			}
		})
	}
}
