package daemon

import (
	"errors"
	"fmt"
	"strings"

	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

type tunFailureDiagnosticSummary struct {
	PrimaryClassification tundiag.Classification
	ReportPath            string
	Persisted             bool
	record                *tunFailureRecord
	unavailableReason     string
}

func (s tunFailureDiagnosticSummary) Empty() bool {
	return s.PrimaryClassification == "" && strings.TrimSpace(s.ReportPath) == "" && !s.Persisted
}

func (s tunFailureDiagnosticSummary) String() string {
	classification := strings.TrimSpace(string(s.PrimaryClassification))
	if classification == "" {
		classification = string(tundiag.ClassInternalDiagnosticError)
	}
	location := strings.TrimSpace(s.ReportPath)
	if !s.Persisted || location == "" {
		location = "unavailable"
	}
	return fmt.Sprintf("TUN diagnostics: %s; last report: %s; inspect with: podlaz debug doctor --tun --verbose", classification, location)
}

type tunFailureDiagnosticError struct {
	cause   error
	summary tunFailureDiagnosticSummary
}

func (e tunFailureDiagnosticError) Error() string {
	if e.cause == nil {
		return "Unable to connect.\n\nPodlaz could not verify the VPN connection.\n\nRun:\n  podlaz debug doctor --tun"
	}
	return e.cause.Error()
}

func (e tunFailureDiagnosticError) Unwrap() error { return e.cause }

func withTunFailureDiagnosticSummary(err error, summary tunFailureDiagnosticSummary) error {
	if summary.Empty() {
		return err
	}
	return tunFailureDiagnosticError{cause: err, summary: summary}
}

func tunFailureDiagnosticLogFields(err error) (string, string) {
	var diagnosticErr tunFailureDiagnosticError
	if !errors.As(err, &diagnosticErr) {
		return "", ""
	}
	return string(diagnosticErr.summary.PrimaryClassification), diagnosticErr.summary.ReportPath
}

func tunFailureDiagnosticStatus(err error) string {
	var diagnosticErr tunFailureDiagnosticError
	if errors.As(err, &diagnosticErr) {
		summary := diagnosticErr.summary
		if summary.Persisted && summary.ReportPath != "" {
			return "saved"
		}
		if summary.unavailableReason != "" {
			return summary.unavailableReason
		}
	}
	return "unavailable"
}
