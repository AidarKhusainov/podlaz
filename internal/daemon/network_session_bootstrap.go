package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/AidarKhusainov/podlaz/internal/api"
	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
)

// protectedSnapshotOptions substitutes only the exact concrete bootstrap
// endpoint already authorized by the current protected Network Session. It
// never broadens DNS/firewall permissions and never reuses authority for a
// different saved profile/server request.
func (m *XrayManager) protectedSnapshotOptions(opts netsnapshot.Options) (netsnapshot.Options, error) {
	requestedServer := strings.TrimSpace(opts.Server)
	if requestedServer == "" {
		return opts, nil
	}
	store := newNetworkSessionStateStore(m.runtimeDir(), nil)
	state, exists, err := store.Load()
	if err != nil {
		return opts, fmt.Errorf("load protected Network Session bootstrap state: %w", err)
	}
	if !exists || state.Intent != networkSessionIntentResume || state.Protection == nil {
		return opts, nil
	}
	if strings.TrimSpace(state.Request.Profile.Server) != requestedServer {
		return opts, nil
	}
	bootstrap, ok, err := networkSessionBootstrapServer(store, state.Request.Profile.ID)
	if err != nil {
		return opts, err
	}
	if !ok {
		return opts, nil
	}
	opts.Server = bootstrap
	return opts, nil
}

func protectedBootstrapIPv4(protection networkSessionProtection, server string) (string, error) {
	if len(protection.BootstrapIPv4) != 1 {
		return "", errors.New("protected Network Session requires one exact bootstrap IPv4 endpoint")
	}
	endpoint := protection.BootstrapIPv4[0]
	if literal := net.ParseIP(strings.TrimSpace(server)); literal != nil && literal.String() != endpoint {
		return "", errors.New("protected Network Session bootstrap does not match the literal server")
	}
	return endpoint, nil
}

// protectedReplacementBootstrap pins a single candidate before widening the
// envelope. All later route observations use this address, even after the
// source link and its DNS configuration have disappeared.
func protectedReplacementBootstrap(ctx context.Context, source protectedTunReplacementSource, target api.ConnectRequest, runner netexecutor.CommandRunner) (string, error) {
	marked := planner.UsesMarkedTunEgress(profileFromSnapshot(target.Profile))
	if marked != (source.Protection.CompositionVersion == privacyEnvelopeMarkedCompositionVersion) {
		return "", errors.New("protected replacement cannot mix endpoint and marked egress")
	}
	if marked {
		return "", nil
	}
	server := strings.TrimSpace(target.Profile.Server)
	if networkSessionRequestsEquivalentIgnoringHandoff(source.Request, target) {
		// In particular, a core-exit rebuild has no working TUN for DNS.
		return protectedBootstrapIPv4(source.Protection, server)
	}
	if literal := net.ParseIP(server); literal != nil {
		if literal.To4() == nil {
			return "", errors.New("protected replacement requires an IPv4 server")
		}
		return literal.String(), nil
	}
	if source.Kind != protectedTunReplacementActive {
		return "", errors.New("protected replacement hostname requires an active source tunnel")
	}
	if server == "" || strings.HasPrefix(server, "-") || strings.ContainsAny(server, " \t\r\n") {
		return "", errors.New("invalid protected replacement hostname")
	}
	address, err := tunRevalidationAddressPlan(source.Transaction.DesiredPlan.TUNAddress, source.Protection.TunInterface)
	if err != nil {
		return "", err
	}
	dns, err := tunRevalidationDNSPlan(source.Transaction.DesiredPlan.DNS, address.Interface)
	if err != nil {
		return "", err
	}
	queryCtx, cancel := context.WithTimeout(ctx, dnsProbeTimeout)
	defer cancel()
	// Scope alone cannot prove which resolvers currently serve the link.
	// Fence the lookup with the committed DNS configuration as well as the
	// exact TUN identity checked by VerifyScoped.
	verifier := netexecutor.ResolvedDNSExecutor{Runner: runner, VerifyAttempts: 1}
	if err := verifier.Verify(queryCtx, dns); err != nil {
		return "", newTunVerificationError("resolved-link", "The source VPN DNS configuration could not be verified", err)
	}
	answers, err := (netexecutor.TunDNSReadinessVerifier{Runner: runner}).VerifyScoped(queryCtx, address, server)
	if err != nil {
		if errors.Is(err, netexecutor.ErrResolvedLinkNotReady) {
			return "", newTunVerificationError("resolved-link", "The source VPN link is not ready for DNS verification", err)
		}
		return "", newTunVerificationError("resolved-link-query", "Could not resolve the replacement server through the active VPN", err)
	}
	if err := verifier.Verify(queryCtx, dns); err != nil {
		return "", newTunVerificationError("resolved-link", "The source VPN DNS configuration could not be reverified", err)
	}
	for _, answer := range answers {
		if ip := net.ParseIP(answer); ip != nil && ip.To4() != nil {
			return ip.String(), nil
		}
	}
	return "", errors.New("protected replacement DNS returned no IPv4 server address")
}
