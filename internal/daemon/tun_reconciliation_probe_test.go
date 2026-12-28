package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/AidarKhusainov/podlaz/internal/api"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

type reconciliationProbeClient struct {
	httpsTargets []string
	dnsUDPErr    error
	dnsTCPCalls  int
	tlsErr       error
	googleErr    error
}

func (c *reconciliationProbeClient) DNSUDP(context.Context, string, string, uint16) (tundiag.DNSEvidence, error) {
	if c.dnsUDPErr != nil {
		return tundiag.DNSEvidence{}, c.dnsUDPErr
	}
	return successfulDNSRevalidationEvidence(), nil
}

func (c *reconciliationProbeClient) DNSTCP(context.Context, string, string, uint16) (tundiag.DNSEvidence, error) {
	c.dnsTCPCalls++
	return successfulDNSRevalidationEvidence(), nil
}

func (c *reconciliationProbeClient) TCP(context.Context, string, uint16) (time.Duration, error) {
	return time.Millisecond, nil
}

func (c *reconciliationProbeClient) TLS(context.Context, string, uint16) (tundiag.TLSEvidence, error) {
	if c.tlsErr != nil {
		return tundiag.TLSEvidence{}, c.tlsErr
	}
	return tundiag.TLSEvidence{Version: "TLS 1.3"}, nil
}

func (c *reconciliationProbeClient) HTTPS(_ context.Context, target tundiag.Target) (tundiag.HTTPEvidence, error) {
	c.httpsTargets = append(c.httpsTargets, target.ID)
	if target.ID == "https-cloudflare-small" {
		return tundiag.HTTPEvidence{}, errors.New("synthetic Cloudflare endpoint failure")
	}
	if c.googleErr != nil {
		return tundiag.HTTPEvidence{}, c.googleErr
	}
	return tundiag.HTTPEvidence{StatusCode: 204}, nil
}

func TestReconciliationDistinguishesPartialReachabilityFromVerifiedHealth(t *testing.T) {
	now := time.Unix(100, 0)
	supervisor := newTunReconciliationSupervisorWithPolicy(func() time.Time { return now }, time.Minute, 1)
	client := &reconciliationProbeClient{}
	runtime := newTunEvidenceRevalidationRuntime(func(ctx context.Context) (tunReconciliationRound, error) {
		probes, err := collectTunRevalidationProbeEvidence(ctx, revalidationDataPlanePlanForTest(), client)
		return tunReconciliationRound{
			NetworkSessionID: "session-example",
			Evidence:         tunEvidenceSet{Mandatory: issue262ProvenMandatoryEvidence(), Probes: probes},
		}, err
	}, supervisor)
	runtime.PrepareInitialize()
	status := api.StatusResponse{Connection: "active", Mode: planner.ModeTun}
	check := func(trigger tunRevalidationTrigger, kind tunReconciliationDecisionKind, want api.TunHealthState, classification api.TunHealthClassification) {
		t.Helper()
		got := runtime.RunEvidenceRound(context.Background(), trigger, 1)
		if got.Kind != kind || got.Disposition != nil {
			t.Fatalf("unexpected decision with working DNS and TCP: %#v", got)
		}
		assertTunHealth(t, decorateTunHealth(status, runtime.tunRevalidationRuntime).TunHealth, want, 1, classification)
	}

	// Both specific web endpoints may be filtered while authenticated TLS
	// still works. A raw socket alone cannot establish that distinction.
	client.googleErr = errors.New("web endpoint filtered")
	check(tunRevalidationTriggerInitial, tunDecisionVerified, api.TunHealthVerified, "")
	client.tlsErr = errors.New("TLS handshake failed")
	check(tunRevalidationTriggerResume, tunDecisionRetry, api.TunHealthDegraded, api.TunHealthConnectivityFailed)
	check(tunRevalidationTriggerSourceResync, tunDecisionRetry, api.TunHealthDegraded, api.TunHealthConnectivityFailed)
	now = now.Add(2 * time.Minute)
	check(tunRevalidationTriggerSourceResync, tunDecisionBlockedOwnership, api.TunHealthDegraded, api.TunHealthRevalidationTimeout)

	// One independent HTTPS success restores the proof even if TLS and HTTPS
	// still fail for the other provider.
	client.googleErr = nil
	check(tunRevalidationTriggerRoute, tunDecisionVerified, api.TunHealthVerified, "")
}

func TestProbeEvidenceContinuesAfterOneProviderFailure(t *testing.T) {
	client := &reconciliationProbeClient{}
	evidence, err := collectTunRevalidationProbeEvidence(context.Background(), revalidationDataPlanePlanForTest(), client)
	if err != nil {
		t.Fatalf("collect probe evidence: %v", err)
	}

	var cloudflareFailed, googleSucceeded bool
	for _, item := range evidence {
		if item.Group != "https" {
			continue
		}
		switch item.Provider {
		case "cloudflare":
			cloudflareFailed = !item.Success && item.Cause != nil
		case "google":
			googleSucceeded = item.Success && item.Cause == nil
		}
	}
	if !cloudflareFailed || !googleSucceeded {
		t.Fatalf("provider evidence=%#v, want Cloudflare failure plus independent Google success", evidence)
	}
}

func TestProbeEvidenceContinuesAfterOneProbeDeadlineExceeded(t *testing.T) {
	client := &reconciliationProbeClient{dnsUDPErr: context.DeadlineExceeded}
	evidence, err := collectTunRevalidationProbeEvidence(context.Background(), revalidationDataPlanePlanForTest(), client)
	if err != nil {
		t.Fatalf("one probe timeout aborted independent sampling: %v", err)
	}
	if client.dnsTCPCalls == 0 {
		t.Fatal("DNS TCP probe did not run after DNS UDP timeout")
	}

	var timedOutUDP, googleSucceeded bool
	for _, item := range evidence {
		switch {
		case item.Group == "dns-udp" && item.Provider == "session-resolver":
			timedOutUDP = !item.Success && errors.Is(item.Cause, context.DeadlineExceeded)
		case item.Group == "https" && item.Provider == "google":
			googleSucceeded = item.Success && item.Cause == nil
		}
	}
	if !timedOutUDP || !googleSucceeded {
		t.Fatalf("probe evidence=%#v, want soft DNS UDP timeout plus later independent success", evidence)
	}
}

func TestProbeEvidenceDoesNotCountCloudflareStagesAsIndependentProviders(t *testing.T) {
	client := &reconciliationProbeClient{}
	evidence, err := collectTunRevalidationProbeEvidence(context.Background(), revalidationDataPlanePlanForTest(), client)
	if err != nil {
		t.Fatalf("collect probe evidence: %v", err)
	}

	providers := map[string]struct{}{}
	for _, item := range evidence {
		if item.Provider == "cloudflare" {
			providers[item.Provider] = struct{}{}
		}
	}
	if len(providers) != 1 {
		t.Fatalf("Cloudflare stages produced %d provider identities, want exactly one", len(providers))
	}
}
