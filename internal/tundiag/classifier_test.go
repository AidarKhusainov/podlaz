package tundiag

import "testing"

func TestFinalizeDoesNotReportPMTUWhenLowerLayerFailureExists(t *testing.T) {
	report := Finalize(Report{Probes: []ProbeResult{
		{ID: "dns-udp", Status: ProbeFail, Classification: ClassDNSUDPFailure},
		{ID: "pmtu", Status: ProbeFail, Classification: ClassLikelyPMTUBlackhole},
	}})
	if report.PrimaryClassification != ClassDNSUDPFailure {
		t.Fatalf("expected DNS root cause to win, got %q", report.PrimaryClassification)
	}
}

func TestFinalizeTreatsOneDoHProviderFailureAsDegraded(t *testing.T) {
	report := Finalize(Report{Probes: []ProbeResult{
		{ID: "doh-cloudflare", Layer: LayerDoH, Status: ProbePass},
		{ID: "doh-google", Layer: LayerDoH, Status: ProbeFail, Classification: ClassDoHFailure},
	}})
	if report.Status != StatusDegraded || report.PrimaryClassification != ClassDoHPartialFailure {
		t.Fatalf("unexpected DoH partial result: %#v", report)
	}
}

func TestFinalizeTreatsHistoricalInactiveReportAsUnavailable(t *testing.T) {
	report := Finalize(Report{Historical: true, Probes: []ProbeResult{{ID: "session", Status: ProbeFail, Classification: ClassSessionInactive}}})
	if report.Status != StatusUnavailable {
		t.Fatalf("expected unavailable historical status, got %q", report.Status)
	}
}

func TestFinalizeTreatsLiveInactiveReportAsUnavailable(t *testing.T) {
	report := Finalize(Report{Probes: []ProbeResult{{ID: "session", Status: ProbeFail, Classification: ClassSessionInactive}}})
	if report.Status != StatusUnavailable {
		t.Fatalf("expected unavailable live status, got %q", report.Status)
	}
}

func TestFinalizeTreatsOnePMTUTransferFailureAsDegradedEvidence(t *testing.T) {
	report := Finalize(Report{Probes: []ProbeResult{
		{ID: "https-small", Layer: LayerHTTPS, Status: ProbePass},
		{ID: "pmtu-cloudflare-16k", Layer: LayerPMTU, Status: ProbeFail, Classification: ClassHTTPSFailure, Evidence: Evidence{HTTP: &HTTPEvidence{ResponseAccepted: true, FailurePhase: "body_timeout"}}},
	}})
	if report.Status != StatusDegraded || report.PrimaryClassification != "" {
		t.Fatalf("unexpected single PMTU evidence result: %#v", report)
	}
}

func TestFinalizeRequiresTwoIndependentPMTUTransportFailures(t *testing.T) {
	report := Finalize(Report{Probes: []ProbeResult{
		{ID: "https-small", Layer: LayerHTTPS, Status: ProbePass},
		{ID: "pmtu-cloudflare-16k", Layer: LayerPMTU, Status: ProbeFail, Classification: ClassHTTPSFailure, Evidence: Evidence{HTTP: &HTTPEvidence{StatusCode: 200, ResponseAccepted: true, FailurePhase: "body_transport"}}},
		{ID: "pmtu-hetzner-16k", Layer: LayerPMTU, Status: ProbeFail, Classification: ClassTimeout, Evidence: Evidence{HTTP: &HTTPEvidence{StatusCode: 206, ResponseAccepted: true, FailurePhase: "body_timeout"}}},
	}})
	if report.Status != StatusUnhealthy || report.PrimaryClassification != ClassLikelyPMTUBlackhole {
		t.Fatalf("unexpected corroborated PMTU result: %#v", report)
	}
}

func TestPMTUCorroborationRequiresIndependentTargetsAndHealthyLowerLayers(t *testing.T) {
	failure := func(id string) ProbeResult {
		return ProbeResult{
			ID: id, Layer: LayerPMTU, Status: ProbeFail, Classification: ClassTimeout,
			Evidence: Evidence{HTTP: &HTTPEvidence{StatusCode: 200, ResponseAccepted: true, FailurePhase: "body_timeout"}},
		}
	}
	for _, tc := range []struct {
		name   string
		second string
		lower  ProbeResult
	}{
		{"duplicate transfer", "pmtu-cloudflare-16k", ProbeResult{}},
		{"unidentified provider", "unidentified", ProbeResult{}},
		{"DNS timeout", "pmtu-hetzner-16k", ProbeResult{ID: "dns-udp", Layer: LayerDNS, Status: ProbeFail, Classification: ClassTimeout}},
		{"invalid route", "pmtu-hetzner-16k", ProbeResult{ID: "route-ipv4", Layer: LayerRoute, Status: ProbeFail, Classification: ClassRouteFailure}},
		{"system resolver", "pmtu-hetzner-16k", ProbeResult{ID: "lifecycle-failure", Layer: LayerSession, Status: ProbeFail, Classification: ClassSystemResolverFailure}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := Finalize(Report{Probes: []ProbeResult{
				{ID: "https-cloudflare-small", Layer: LayerHTTPS, Status: ProbePass},
				failure("pmtu-cloudflare-16k"), failure(tc.second),
			}})
			if tc.lower.ID != "" {
				report.Probes = append(report.Probes, tc.lower)
			}
			report = Finalize(report)
			if _, claimed := report.Probe("pmtu-corroboration"); claimed || report.PrimaryClassification == ClassLikelyPMTUBlackhole {
				t.Fatalf("PMTU diagnosis lacks independent evidence: %#v", report)
			}
			if tc.lower.ID != "" && report.PrimaryClassification != tc.lower.Classification {
				t.Fatalf("lower-layer failure was lost: %#v", report)
			}
		})
	}
}
