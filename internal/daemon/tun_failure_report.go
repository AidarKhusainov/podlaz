package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

// The daemon keeps only the revision and the sanitized lifecycle evidence
// needed to explain a failed write. A restart loses current-attempt attribution.
type tunFailureRecord struct {
	revision    *tundiag.Revision
	generatedAt time.Time
	phase       string
	rollback    string
	lifecycle   tundiag.ProbeResult
}

func (m *XrayManager) lastTunDiagnosticReport() (tundiag.Report, bool) {
	m.diagnosticMu.Lock()
	defer m.diagnosticMu.Unlock()

	var revision *tundiag.Revision
	if current := m.latestTunFailure; current != nil {
		revision = current.revision
		if revision == nil {
			report := tundiag.Report{
				GeneratedAt:    current.generatedAt,
				FailurePhase:   current.phase,
				RollbackStatus: current.rollback,
				Probes:         []tundiag.ProbeResult{current.lifecycle},
			}
			report = appendTunInternalDiagnosticFailure(report, "report-persistence", "failed to persist latest TUN diagnostics")
			return tundiag.Finalize(report), true
		}
	}
	store := tundiag.Store{RuntimeDir: m.runtimeDir()}
	report, _, err := store.LoadCurrent(revision)
	return report, err == nil
}

func (m *XrayManager) persistTunFailureReport(report tundiag.Report) tunFailureDiagnosticSummary {
	m.diagnosticMu.Lock()
	defer m.diagnosticMu.Unlock()

	store := tundiag.Store{RuntimeDir: m.runtimeDir()}
	revision, err := store.SavePending(report)
	lifecycle, _ := report.LifecycleFailure()
	current := &tunFailureRecord{
		revision:    revision,
		generatedAt: report.GeneratedAt,
		phase:       report.FailurePhase,
		rollback:    "pending",
		lifecycle:   lifecycle,
	}
	m.latestTunFailure = current
	summary := tunFailureDiagnosticSummary{PrimaryClassification: report.PrimaryClassification, record: current}
	if err != nil {
		summary.unavailableReason = "write-failed"
		return summary
	}
	summary.ReportPath = store.Path()
	summary.Persisted = true
	return summary
}

func (m *XrayManager) finalizeTunFailureDiagnosticRollback(ctx context.Context, summary tunFailureDiagnosticSummary, status string) tunFailureDiagnosticSummary {
	if summary.record == nil {
		return summary
	}
	finalizeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tunDiagnosticFinalizeTimeout)
	defer cancel()
	m.diagnosticMu.Lock()
	defer m.diagnosticMu.Unlock()

	current := summary.record
	if current != m.latestTunFailure || current.rollback != "pending" {
		return summary.withoutReport("superseded")
	}
	current.rollback = strings.TrimSpace(status)
	if !summary.Persisted {
		return summary
	}
	if finalizeCtx.Err() != nil {
		m.latestTunFailure = nil
		return summary.withoutReport("unavailable")
	}
	store := tundiag.Store{RuntimeDir: m.runtimeDir()}
	revision, err := store.FinalizeRollback(current.revision, current.rollback)
	current.revision = revision
	if err != nil {
		return summary.withoutReport("write-failed")
	}
	if revision == nil {
		m.latestTunFailure = nil
		return summary.withoutReport("superseded")
	}
	return summary
}

func (s tunFailureDiagnosticSummary) withoutReport(reason string) tunFailureDiagnosticSummary {
	s.Persisted = false
	s.ReportPath = ""
	s.unavailableReason = reason
	return s
}
