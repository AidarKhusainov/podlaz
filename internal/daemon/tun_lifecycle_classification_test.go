package daemon

import (
	"context"
	"errors"
	"testing"

	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

func TestTunLifecycleFailureClassificationUsesStableTaxonomy(t *testing.T) {
	tests := []struct {
		name  string
		phase string
		cause error
		want  tundiag.Classification
	}{
		{name: "network apply", phase: "network-apply", cause: errors.New("apply failed"), want: tundiag.ClassNetworkApplyFailure},
		{name: "network verify", phase: "network-verify", cause: errors.New("verify failed"), want: tundiag.ClassNetworkVerifyFailure},
		{name: "initial route", phase: "route-verify", cause: newTunVerificationError("route", "route failed", errors.New("unavailable")), want: tundiag.ClassRouteFailure},
		{name: "resolved address route", phase: "dns-route-verify", cause: newTunVerificationError("dns-route", "wrong uplink", errors.New("unavailable")), want: tundiag.ClassRouteFailure},
		{name: "TCP reachability", phase: "tcp-verify", cause: newTunVerificationError("tcp", "TCP failed", errors.New("refused")), want: tundiag.ClassNetworkVerifyFailure},
		{name: "TCP timeout", phase: "tcp-verify", cause: newTunVerificationError("tcp", "TCP failed", context.DeadlineExceeded), want: tundiag.ClassTimeout},
		{name: "untyped route description", phase: "route-verify", cause: errors.New("unknown"), want: tundiag.ClassInternalDiagnosticError},
		{name: "cancelled", phase: "network-verify", cause: context.Canceled, want: tundiag.ClassCancelled},
		{name: "timeout", phase: "network-verify", cause: context.DeadlineExceeded, want: tundiag.ClassTimeout},
		{name: "resolved link not ready", phase: "connectivity-verify", cause: netexecutor.ErrResolvedLinkNotReady, want: tundiag.ClassResolvedLinkNotReady},
		{name: "resolved link query", phase: "connectivity-verify", cause: netexecutor.ErrResolvedLinkQueryFailure, want: tundiag.ClassResolvedLinkQueryFailure},
		{name: "system resolver", phase: "connectivity-verify", cause: errSystemResolverFailure, want: tundiag.ClassSystemResolverFailure},
		{name: "unknown lifecycle", phase: "connectivity-verify", cause: errors.New("unknown"), want: tundiag.ClassInternalDiagnosticError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tunLifecycleFailureClassification(tt.phase, tt.cause); got != tt.want {
				t.Fatalf("unexpected lifecycle classification: got %q want %q", got, tt.want)
			}
			report := tundiag.Finalize(appendTunLifecycleFailureProbe(tundiag.Report{}, tt.phase, tt.cause))
			if report.PrimaryClassification != tt.want {
				t.Fatalf("JSON primary classification drifted: got %q want %q", report.PrimaryClassification, tt.want)
			}
			if report.PrimaryClassification == tundiag.Classification(report.Status) {
				t.Fatalf("overall status leaked into classification taxonomy: %#v", report)
			}
		})
	}
}

func TestTunLifecycleFailureClassificationRemainsPrimaryAcrossPartialStateDiagnostics(t *testing.T) {
	report := tundiag.Report{
		Probes: []tundiag.ProbeResult{{
			ID:             "session",
			Layer:          tundiag.LayerSession,
			Status:         tundiag.ProbeFail,
			Classification: tundiag.ClassOwnershipMismatch,
			Error:          "expected partial pre-rollback ownership mismatch",
		}},
	}
	report = appendTunLifecycleFailureProbe(report, "network-apply", netexecutor.ErrTunAddressApply)
	report = tundiag.Finalize(report)

	if report.PrimaryClassification != tundiag.ClassTunAddressApplyFailure {
		t.Fatalf("lifecycle root classification was masked by partial-state diagnostics: got %q want %q", report.PrimaryClassification, tundiag.ClassTunAddressApplyFailure)
	}
}
