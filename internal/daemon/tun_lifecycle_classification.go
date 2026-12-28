package daemon

import (
	"context"
	"errors"
	"strings"

	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

func appendTunLifecycleFailureProbe(report tundiag.Report, phase string, cause error) tundiag.Report {
	classification := tunLifecycleFailureClassification(phase, cause)
	if classification == "" {
		classification = tundiag.ClassInternalDiagnosticError
	}
	id := "lifecycle-failure"
	var stage tunFailurePhaseError
	if errors.As(cause, &stage) {
		phase = stage.phase
	}
	if trimmed := strings.TrimSpace(phase); trimmed != "" {
		id += "-" + trimmed
	}
	if _, exists := report.Probe(id); exists {
		return report
	}
	probe := tundiag.ProbeResult{
		ID:             id,
		Layer:          tundiag.LayerSession,
		Status:         tundiag.ProbeFail,
		Classification: classification,
		Error:          "TUN lifecycle failed before commit",
	}
	if scoped, elapsed, measured := tunScopedQueryFailureEvidence(cause); scoped != "" {
		probe.FailurePhase = tundiag.FailurePhase(scoped)
		if measured {
			probe.DurationMS = elapsed.Milliseconds()
		}
	}
	report.Probes = append(report.Probes, probe)
	return report
}

func tunLifecycleFailureClassification(phase string, cause error) tundiag.Classification {
	var ownership *netexecutor.DefaultDNSOwnershipError
	if errors.As(cause, &ownership) && !ownership.Unknown {
		return tundiag.ClassForeignDNSConflict
	}
	switch {
	case errors.Is(cause, context.Canceled):
		return tundiag.ClassCancelled
	case errors.Is(cause, context.DeadlineExceeded):
		return tundiag.ClassTimeout
	case errors.Is(cause, netexecutor.ErrTunAddressConflict):
		return tundiag.ClassTunAddressConflict
	case errors.Is(cause, netexecutor.ErrTunAddressApply):
		return tundiag.ClassTunAddressApplyFailure
	case errors.Is(cause, netexecutor.ErrTunAddressVerify), errors.Is(cause, netexecutor.ErrTunLinkIdentityMismatch):
		return tundiag.ClassTunAddressVerifyFailure
	case errors.Is(cause, netexecutor.ErrResolvedLinkNotReady):
		return tundiag.ClassResolvedLinkNotReady
	case errors.Is(cause, netexecutor.ErrResolvedLinkQueryFailure):
		return tundiag.ClassResolvedLinkQueryFailure
	case errors.Is(cause, errSystemResolverFailure):
		return tundiag.ClassSystemResolverFailure
	}
	switch tunVerificationPhase(cause) {
	case "route", "dns-route":
		return tundiag.ClassRouteFailure
	case "tcp":
		// The lifecycle TCP check does not target the doctor's fixed port 443.
		return tundiag.ClassNetworkVerifyFailure
	}
	switch strings.TrimSpace(phase) {
	case "network-apply":
		return tundiag.ClassNetworkApplyFailure
	case "network-verify":
		return tundiag.ClassNetworkVerifyFailure
	default:
		return tundiag.ClassInternalDiagnosticError
	}
}
