package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AidarKhusainov/podlaz/internal/api"
	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

func TestCompletedVerificationRollbackKeepsAttemptDiagnostics(t *testing.T) {
	original := newTunVerificationError("resolved-link-query", "private.example.test", netexecutor.ErrResolvedLinkQueryFailure)
	summary := tunFailureDiagnosticSummary{
		PrimaryClassification: tundiag.ClassDNSUDPFailure,
		ReportPath:            "/run/podlaz/diagnostics/tun-last.json",
		Persisted:             true,
	}
	err := withTunRollbackCompleted(withTunFailureDiagnosticSummary(original, summary))
	var verification *TunVerificationError
	if !errors.As(err, &verification) || !verification.RollbackCompleted || original.RollbackCompleted || !errors.Is(err, netexecutor.ErrResolvedLinkQueryFailure) {
		t.Fatalf("rollback changed the original failure or lost its typed cause: %v", err)
	}
	if phase, _, _ := tunFailureLogFields(err); phase != "resolved-link-query-verify" {
		t.Fatalf("original verification stage lost: %q", phase)
	}
	if classification, path := tunFailureDiagnosticLogFields(err); classification != string(summary.PrimaryClassification) || path != summary.ReportPath {
		t.Fatalf("diagnostic summary lost after rollback: classification=%q path=%q", classification, path)
	}
	if strings.Contains(err.Error(), "private.example.test") || strings.Contains(err.Error(), summary.ReportPath) {
		t.Fatal("ordinary connect error disclosed private diagnostics")
	}
}

func TestTunFailureFinalizationIsBoundToOneAttempt(t *testing.T) {
	manager := NewXrayManager(t.TempDir())
	manager.snapshotCollector = func(context.Context, netsnapshot.Options) netsnapshot.Snapshot {
		return netsnapshot.Snapshot{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Skip supplementary probes without cancelling rollback.
	first := manager.collectTunFailureDiagnostics(ctx, "first-private", transactionPlanForTest(),
		newTunVerificationError("route", "private", errors.New("route failed")))
	second := manager.collectTunFailureDiagnostics(ctx, "second-private", transactionPlanForTest(),
		newTunVerificationError("resolved-link-query", "private", netexecutor.ErrResolvedLinkQueryFailure))
	if !first.Persisted || !second.Persisted {
		t.Fatalf("expected two saved failures, got %v and %v", first, second)
	}
	superseded := manager.finalizeTunFailureDiagnosticRollback(ctx, first, "failed")
	if superseded.Persisted || superseded.ReportPath != "" || superseded.unavailableReason != "superseded" {
		t.Fatalf("superseded attempt advertised a current report: %v", superseded)
	}
	report := manager.TunDiagnostics(ctx)
	if report.FailurePhase != "resolved-link-query-verify" || report.RollbackStatus != "pending" {
		t.Fatalf("late rollback changed a subsequent failure: %s %s", report.FailurePhase, report.RollbackStatus)
	}
	manager.finalizeTunFailureDiagnosticRollback(ctx, second, "completed")
	report = manager.TunDiagnostics(ctx)
	if report.RollbackStatus != "completed" || report.Historical || report.ReportPath == "" {
		t.Fatalf("current failed attempt was not identified: %#v", report)
	}
	for _, verbose := range []bool{false, true} {
		human := tundiag.RenderHuman(report, verbose)
		for _, want := range []string{"latest failed TUN attempt", "resolved-link-query-verify", "resolved_link_query_failure"} {
			if !strings.Contains(human, want) {
				t.Fatalf("missing current failure information %q: %s", want, human)
			}
		}
	}
	var output bytes.Buffer
	if err := tundiag.WriteJSON(&output, report); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "private") || !strings.Contains(output.String(), `"failure_phase": "resolved-link-query-verify"`) {
		t.Fatalf("current failure privacy or phase mismatch: %s", output.String())
	}

	// A later request can fail at preflight, before collecting a new report.
	if _, err := manager.connectTun(ctx, api.ConnectRequest{}); err == nil {
		t.Fatal("expected invalid profile to fail")
	}
	for _, owner := range []*XrayManager{manager, NewXrayManager(manager.runtimeDir())} {
		saved := owner.TunDiagnostics(ctx)
		if !saved.Historical || !saved.GeneratedAt.Equal(report.GeneratedAt) || !strings.Contains(tundiag.RenderHuman(saved, false), "earlier saved result") {
			t.Fatalf("unrelated saved report attributed to current attempt: %#v", saved)
		}
	}
}

func TestTunDoctorShowsFailedWriteWithoutAdvertisingSavedReport(t *testing.T) {
	manager := NewXrayManager(t.TempDir())
	manager.snapshotCollector = func(context.Context, netsnapshot.Options) netsnapshot.Snapshot {
		return netsnapshot.Snapshot{}
	}
	manager.RuntimeDir = filepath.Join(manager.runtimeDir(), "blocked")
	if err := os.WriteFile(manager.RuntimeDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	summary := manager.collectTunFailureDiagnostics(ctx, "private", transactionPlanForTest(),
		newTunVerificationError("system-resolver", "private", errSystemResolverFailure))
	summary = manager.finalizeTunFailureDiagnosticRollback(ctx, summary, "completed")
	if summary.Persisted || summary.ReportPath != "" || summary.unavailableReason != "write-failed" {
		t.Fatalf("failed write advertised a current report: %v", summary)
	}
	report := manager.TunDiagnostics(ctx)
	if report.ReportPath != "" || report.Historical || report.RollbackStatus != "completed" || report.FailurePhase != "system-resolver-verify" {
		t.Fatalf("failed persistence did not retain the current failure: %#v", report)
	}
	if probe, ok := report.Probe("report-persistence"); !ok || probe.Status != tundiag.ProbeFail || !strings.Contains(tundiag.RenderHuman(report, false), "could not save") {
		t.Fatalf("write failure missing from diagnostics: %#v", report)
	}
}

func TestDelayedLiveDoctorCannotReplaceNewerRollbackEvidence(t *testing.T) {
	manager := NewXrayManager(t.TempDir())
	input := productionTunDiagnosticInput()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Skip the live probes. Only their completion order matters.
	summary := manager.persistTunFailureReport(tundiag.Finalize(tundiag.Report{
		FailurePhase:   "route-verify",
		RollbackStatus: "pending",
		Probes: []tundiag.ProbeResult{{
			ID: "lifecycle-failure-connectivity-verify", Layer: tundiag.LayerSession,
			Status: tundiag.ProbeFail, Classification: tundiag.ClassRouteFailure,
		}},
	}))
	for _, status := range []string{"pending", "completed"} {
		if status == "completed" {
			summary = manager.finalizeTunFailureDiagnosticRollback(ctx, summary, status)
		}
		if !summary.Persisted {
			t.Fatalf("newer failure was displaced before %s", status)
		}
		late := manager.runAndPersistTunDiagnostics(ctx, input)
		if _, ok := late.Probe("session-changed"); !ok || late.ReportPath != "" {
			t.Fatalf("stale live result was advertised as current: %#v", late)
		}
		current := manager.TunDiagnostics(ctx)
		if current.Historical || current.FailurePhase != "route-verify" || current.RollbackStatus != status {
			t.Fatalf("stale live result displaced %s failure: %#v", status, current)
		}
	}
}

func TestLiveDoctorCannotDisplacePendingTerminalRollbackForSameTransaction(t *testing.T) {
	manager := NewXrayManager(t.TempDir())
	input := productionTunDiagnosticInput()
	manager.state = input.state
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Skip the probes while exercising the real save and finalization paths.
	summary := manager.runAndPersistTunFailureDiagnostics(ctx, tunDiagnosticInput{
		state: input.state, failurePhase: "route-verify", rollbackStatus: "pending",
	}, newTunVerificationError("route", "route failed", errors.New("unavailable")))
	if !summary.Persisted {
		t.Fatal("terminal diagnostics were not saved")
	}
	// Terminal handling collects evidence while the doomed transaction
	// is still active, before disconnect has retired its identity.
	late := manager.runAndPersistTunDiagnostics(ctx, input)
	if _, ok := late.Probe("session-changed"); !ok || late.ReportPath != "" {
		t.Fatalf("same-transaction live result was advertised during rollback: %#v", late)
	}
	manager.state = xrayState{}
	summary = manager.finalizeTunFailureDiagnosticRollback(ctx, summary, "completed")
	current := manager.TunDiagnostics(ctx)
	if !summary.Persisted || current.Historical || current.FailurePhase != "route-verify" || current.RollbackStatus != "completed" {
		t.Fatalf("live doctor displaced terminal rollback evidence: %#v", current)
	}
}

func TestProtectedFailureReportSeparatesScopedLookupFromSupplementaryProbe(t *testing.T) {
	_, scoped := (netexecutor.ResolvedScopedQueryVerifier{Runner: wrongLinkReplayRunner{}}).Query(
		context.Background(), "podlaz0", 7, "private.example.test")
	if scoped == nil {
		t.Fatal("expected scoped command to reject a different link")
	}
	cause := withTunFailurePhase("privacy-connectivity-verify", "private-transaction", "pending",
		newTunVerificationError("resolved-link-query", "private", scoped))
	report := tundiag.Report{
		FailurePhase: tunLifecycleDiagnosticFailurePhase(cause),
		Probes: []tundiag.ProbeResult{{
			ID: "dns-udp", Layer: tundiag.LayerDNS, Status: tundiag.ProbeFail, Classification: tundiag.ClassDNSUDPFailure,
		}},
	}
	report = tundiag.Finalize(appendTunLifecycleFailureProbe(report, report.FailurePhase, cause))
	probe, ok := report.LifecycleFailure()
	elapsed, measured := netexecutor.ResolvedScopedQueryElapsed(scoped)
	if !ok || !measured || probe.DurationMS != elapsed.Milliseconds() || probe.ID != "lifecycle-failure-privacy-connectivity-verify" ||
		report.FailurePhase != "resolved-link-query-verify" || probe.FailurePhase != netexecutor.ResolvedScopedCauseLinkNotMatched ||
		probe.Classification != tundiag.ClassResolvedLinkQueryFailure || report.PrimaryClassification != tundiag.ClassDNSUDPFailure {
		t.Fatalf("diagnostic probes obscured the original DNS failure: %#v", report)
	}
	human := tundiag.RenderHuman(report, false)
	if !strings.Contains(human, "Scoped DNS    link-not-matched") || strings.Contains(human, "private") || strings.Contains(human, "foreign0") {
		t.Fatalf("unexpected compact evidence: %s", human)
	}
}

func TestRunnerReportsFinalWriteFailureAfterSuccessfulRollback(t *testing.T) {
	h := newFullTunnelRunnerHarness(t)
	h.verifyConnectivityErr = newTunVerificationError("system-resolver", "private", errSystemResolverFailure)
	runner := h.runner()
	runner.collectFailureDiagnostics = func(context.Context, string, planner.TunPlan, error) tunFailureDiagnosticSummary {
		return tunFailureDiagnosticSummary{
			PrimaryClassification: tundiag.ClassSystemResolverFailure,
			ReportPath:            "/run/podlaz/diagnostics/tun-last.json",
			Persisted:             true,
		}
	}
	runner.finalizeFailureDiagnostics = func(_ context.Context, summary tunFailureDiagnosticSummary, _ string) tunFailureDiagnosticSummary {
		return summary.withoutReport("write-failed")
	}
	_, err := runner.run(context.Background())
	classification, path := tunFailureDiagnosticLogFields(err)
	if !errors.Is(err, errSystemResolverFailure) || tunFailureDiagnosticStatus(err) != "write-failed" || path != "" || classification != string(tundiag.ClassSystemResolverFailure) {
		t.Fatalf("final write failure lost: %v %q %q", err, path, classification)
	}
	if phase, _, rollback := tunFailureLogFields(err); phase != "system-resolver-verify" || rollback != "completed" {
		t.Fatalf("diagnostic write changed lifecycle outcome: %q %q", phase, rollback)
	}
}
