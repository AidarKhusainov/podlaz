package daemon

import (
	"bytes"
	"context"
	"errors"
	"log"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/AidarKhusainov/podlaz/internal/api"
	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

func connectFailureJournal(t *testing.T, request api.ConnectRequest, err error) map[string]string {
	t.Helper()
	var output bytes.Buffer
	writer := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(writer)
	logConnectFailure(request, err)
	line := output.String()
	if strings.Contains(line, "private") || strings.Contains(line, "example.test") || strings.Contains(line, "foreign0") {
		t.Fatalf("journal exposed private command, profile or diagnostic detail: %q", line)
	}
	fields := make(map[string]string)
	for _, field := range strings.Fields(line) {
		if name, value, ok := strings.Cut(field, "="); ok {
			fields[name] = value
		}
	}
	return fields
}

func TestFailedSwitchJournalKeepsCandidateAndRestoreEvidenceSeparate(t *testing.T) {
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
	target.Handoff = api.HandoffReplacePodlaz
	target.Profile.ID = "private-target"
	_, scopedErr := (netexecutor.ResolvedScopedQueryVerifier{Runner: wrongLinkReplayRunner{}}).Query(
		context.Background(), "podlaz0", 7, "private.example.test")
	if scopedErr == nil {
		t.Fatal("expected scoped command to reject a different link")
	}
	summary := tunFailureDiagnosticSummary{
		PrimaryClassification: tundiag.ClassDNSUDPFailure,
		ReportPath:            "/run/podlaz/diagnostics/tun-last.json",
		Persisted:             true,
	}
	restoreErr := newTunVerificationError("resolved-link-query", "private restore", scopedErr)
	for _, tc := range []struct {
		name        string
		candidate   error
		phase       string
		report      string
		diagnostics string
	}{
		{"untyped candidate", errors.New("private rejection"), "connectivity-verify", "unavailable", "unknown"},
		{"typed candidate", withTunRollbackCompleted(withTunFailureDiagnosticSummary(
			newTunVerificationError("system-resolver", "private candidate", errSystemResolverFailure), summary)),
			"system-resolver-verify", "superseded", "dns_udp_failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &previousReconnectFailureSpy{
				store:       continuation.stateStore(),
				target:      target.Profile.ID,
				targetCause: tc.candidate,
				restoreErr: withTunFailurePhase("privacy-connectivity-verify", "restore", "failed",
					withTunFailureDiagnosticSummary(restoreErr, summary)),
			}
			_, err := newNetworkSessionLifecycle(spy, continuation).Connect(context.Background(), target)
			if !errors.Is(err, tc.candidate) || !errors.Is(err, scopedErr) || daemonAPIHTTPStatusCode(err) != 503 {
				t.Fatalf("candidate or restore failure lost: %v", err)
			}
			fields := connectFailureJournal(t, target, err)
			for key, want := range map[string]string{
				"phase":                      tc.phase,
				"rollback_status":            "completed",
				"connectivity_pass":          "initial",
				"dns_query_cause":            "unknown",
				"dns_query_elapsed_ms":       "unknown",
				"tun_report_status":          tc.report,
				"tun_report_location":        "unknown",
				"tun_primary_classification": tc.diagnostics,
				"previous_restore":           "failed",
				"restore_phase":              "resolved-link-query-verify",
				"restore_rollback_status":    "failed",
				"restore_connectivity_pass":  "protected",
				"restore_dns_query_cause":    "link-not-matched",
				"restore_tun_report_status":  "saved",
			} {
				if got := fields[key]; got != want {
					t.Errorf("journal %s=%q, want %q (all fields: %v)", key, got, want, fields)
				}
			}
			if ms, err := strconv.ParseInt(fields["restore_dns_query_elapsed_ms"], 10, 64); err != nil || ms < 0 {
				t.Fatalf("expected measured scoped command duration: %v", fields)
			}
		})
	}
}

func TestNetworkSessionLifecycleFailedProtectedReplacementReconnectsPreviousDataPlane(t *testing.T) {
	runtimeDir := t.TempDir()
	continuation := newNetworkSessionContinuationStore(runtimeDir, fixedBootID("boot-a"))
	previous := testContinuationRequest()
	if err := continuation.Save(previous); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}

	target := previous
	target.Handoff = api.HandoffReplacePodlaz
	target.Profile.ID = "profile-replacement"
	target.Profile.Name = "Replacement profile"
	target.Profile.Server = "replacement.example.test"

	inner := &replacementRestoringLifecycle{
		store:     continuation.stateStore(),
		targetID:  target.Profile.ID,
		targetErr: errors.New("synthetic target generation failure"),
	}
	lifecycle := newNetworkSessionLifecycle(inner, continuation)

	_, err := lifecycle.Connect(context.Background(), target)
	if !errors.Is(err, inner.targetErr) {
		t.Fatalf("replacement error=%v, want target failure", err)
	}
	if got := connectFailureJournal(t, target, err)["previous_restore"]; got != "completed" {
		t.Fatalf("successful previous-generation restore reported as %q", got)
	}
	wantCalls := []string{"profile-replacement", "profile-example"}
	if !reflect.DeepEqual(inner.calls, wantCalls) {
		t.Fatalf("inner connect calls=%#v, want target then previous restore %#v", inner.calls, wantCalls)
	}
	state, exists, loadErr := continuation.stateStore().Load()
	if loadErr != nil || !exists {
		t.Fatalf("load restored session: exists=%v err=%v", exists, loadErr)
	}
	if state.Replacement != nil || state.Request.Profile.ID != previous.Profile.ID {
		t.Fatalf("previous session authority not restored: %#v", state)
	}
	if state.Protection == nil || state.Protection.State != networkSessionProtectionArmed {
		t.Fatalf("previous privacy barrier not retained: %#v", state.Protection)
	}
}

func TestNetworkSessionLifecycleFailedProtectedReplacementRestoresPreviousDataPlaneAfterCallerCancellation(t *testing.T) {
	runtimeDir := t.TempDir()
	continuation := newNetworkSessionContinuationStore(runtimeDir, fixedBootID("boot-a"))
	previous := testContinuationRequest()
	if err := continuation.Save(previous); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}

	target := previous
	target.Handoff = api.HandoffReplacePodlaz
	target.Profile.ID = "profile-replacement"
	target.Profile.Name = "Replacement profile"
	target.Profile.Server = "replacement.example.test"

	ctx, cancel := context.WithCancel(context.Background())
	inner := &replacementRestoringLifecycle{
		store:        continuation.stateStore(),
		targetID:     target.Profile.ID,
		targetErr:    context.Canceled,
		cancelTarget: cancel,
	}
	lifecycle := newNetworkSessionLifecycle(inner, continuation)

	_, err := lifecycle.Connect(ctx, target)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("replacement error=%v, want caller cancellation", err)
	}
	if inner.previousContextErr != nil {
		t.Fatalf("previous data-plane restore inherited caller cancellation: %v", inner.previousContextErr)
	}
	if !inner.previousHasDeadline {
		t.Fatal("previous data-plane restore must use a bounded daemon-owned context")
	}
	wantCalls := []string{"profile-replacement", "profile-example"}
	if !reflect.DeepEqual(inner.calls, wantCalls) {
		t.Fatalf("inner connect calls=%#v, want target then previous restore %#v", inner.calls, wantCalls)
	}
}

func TestNetworkSessionLifecycleExplicitStopCancelsInFlightPreviousDataPlaneRestore(t *testing.T) {
	runtimeDir := t.TempDir()
	continuation := newNetworkSessionContinuationStore(runtimeDir, fixedBootID("boot-a"))
	previous := testContinuationRequest()
	if err := continuation.Save(previous); err != nil {
		t.Fatal(err)
	}
	protection := testArmedPrivacyProtection()
	if err := continuation.stateStore().SetProtection(&protection); err != nil {
		t.Fatal(err)
	}

	target := previous
	target.Handoff = api.HandoffReplacePodlaz
	target.Profile.ID = "profile-replacement"
	target.Profile.Name = "Replacement profile"
	target.Profile.Server = "replacement.example.test"
	targetErr := errors.New("synthetic target generation failure")
	previousEntered := make(chan struct{})
	continuePrevious := make(chan struct{})
	inner := &replacementRestoringLifecycle{
		store:            continuation.stateStore(),
		targetID:         target.Profile.ID,
		targetErr:        targetErr,
		previousEntered:  previousEntered,
		continuePrevious: continuePrevious,
	}
	lifecycle := newNetworkSessionLifecycle(inner, continuation)

	connectDone := make(chan error, 1)
	go func() {
		_, err := lifecycle.Connect(context.Background(), target)
		connectDone <- err
	}()
	<-previousEntered

	if err := lifecycle.disarmForExplicitStop(); err != nil {
		t.Fatalf("persist explicit stop during previous data-plane restore: %v", err)
	}
	close(continuePrevious)
	err := <-connectDone
	if !errors.Is(err, targetErr) {
		t.Fatalf("replacement result=%v, want original target failure", err)
	}
	if got := connectFailureJournal(t, target, err)["previous_restore"]; got != "stopped" {
		t.Fatalf("interrupted previous-generation restore reported as %q", got)
	}
	if !errors.Is(inner.previousContextErr, context.Canceled) {
		t.Fatalf("in-flight previous data-plane restore context=%v, want cancellation from explicit stop", inner.previousContextErr)
	}
	state, exists, err := continuation.stateStore().Load()
	if err != nil || !exists {
		t.Fatalf("load explicitly stopped session: exists=%v err=%v", exists, err)
	}
	if state.Intent != networkSessionIntentDisconnect {
		t.Fatalf("explicit stop intent=%q, want disconnect", state.Intent)
	}
}

type replacementRestoringLifecycle struct {
	store               networkSessionStateStore
	targetID            string
	targetErr           error
	cancelTarget        context.CancelFunc
	previousEntered     chan struct{}
	continuePrevious    chan struct{}
	previousContextErr  error
	previousHasDeadline bool
	calls               []string
}

func (l *replacementRestoringLifecycle) Connect(ctx context.Context, request api.ConnectRequest) (api.LifecycleResponse, error) {
	l.calls = append(l.calls, request.Profile.ID)
	if request.Profile.ID == l.targetID {
		// Production connectTun restores the previous barrier/request before
		// returning a target-generation failure. Model that inner guarantee here
		// so this test isolates the outer lifecycle's responsibility to restore
		// the previous Data Plane Generation as well.
		if err := l.store.RestoreReplacement(); err != nil {
			return api.LifecycleResponse{}, err
		}
		if l.cancelTarget != nil {
			l.cancelTarget()
		}
		return api.LifecycleResponse{}, l.targetErr
	}
	if l.previousEntered != nil {
		close(l.previousEntered)
	}
	if l.continuePrevious != nil {
		<-l.continuePrevious
	}
	l.previousContextErr = ctx.Err()
	_, l.previousHasDeadline = ctx.Deadline()
	if l.previousContextErr != nil {
		return api.LifecycleResponse{}, l.previousContextErr
	}
	return api.LifecycleResponse{Connection: "active", Proxy: "inactive", TUN: "active"}, nil
}

func (l *replacementRestoringLifecycle) Disconnect(context.Context) (api.LifecycleResponse, error) {
	return api.LifecycleResponse{Connection: "inactive", Proxy: "inactive", TUN: "disabled"}, nil
}
