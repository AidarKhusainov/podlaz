package executor

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
)

const (
	OwnerDNS                = "podlaz:dns-link"
	resolvedRouteOnlyDomain = "~."

	defaultResolvedApplyAttempts      = 20
	defaultResolvedApplyPollInterval  = 100 * time.Millisecond
	defaultResolvedVerifyAttempts     = 20
	defaultResolvedVerifyPollInterval = 100 * time.Millisecond
)

// DNSExecutor owns systemd-resolved per-link DNS apply, verification, and cleanup.
type DNSExecutor interface {
	Apply(context.Context, planner.TunDNSPlan) (Step, error)
	Verify(context.Context, planner.TunDNSPlan) error
	Rollback(context.Context, planner.TunDNSPlan) error
}

// DNSAwareTunExecutor composes the existing TUN/route executor with DNS and
// optional firewall apply without changing the low-level route executor contract.
// DNS and firewall are applied only from already-inspected desired state and are
// rolled back before the TUN link is deleted.
type DNSAwareTunExecutor struct {
	Base     TunExecutor
	DNS      DNSExecutor
	Firewall FirewallExecutor
}

// NewOSDNSExecutor returns the canonical Linux iproute2 + systemd-resolved +
// nftables executor composition.
func NewOSDNSExecutor() DNSAwareTunExecutor {
	return newDNSExecutorWithRunner(OSRunner{})
}

// Apply applies TUN, routes, policy rules, systemd-resolved per-link DNS, and
// podlaz-owned nftables state from the already-inspected plan. A child executor
// may return a non-zero Step together with an error after mutating host state.
// Apply preserves that partial ownership for the transaction boundary and never
// performs rollback itself, so production diagnostics can run before cleanup.
func (e DNSAwareTunExecutor) Apply(ctx context.Context, plan planner.TunPlan) ([]Step, error) {
	return e.ApplyWithStepSink(ctx, plan, nil)
}

// ApplyWithStepSink keeps the complete address -> routes/rules -> DNS ->
// firewall ordering while making each owned mutation durable before the next
// child executor is invoked.
func (e DNSAwareTunExecutor) ApplyWithStepSink(ctx context.Context, plan planner.TunPlan, sink AppliedStepSink) ([]Step, error) {
	if err := e.validate(plan); err != nil {
		return nil, err
	}
	// The first real network mutation must not rely on an earlier diagnostic
	// snapshot: resolved ownership may have changed since connect preflight.
	if shouldApplyDNS(plan.DNS) {
		if err := checkDNSOwnershipBeforeMutation(ctx, e.DNS, plan.DNS.TargetLink); err != nil {
			return nil, withApplyFailureSubphase(applyFailureSubphaseDNS, err)
		}
	}
	steps, err := e.Base.ApplyWithStepSink(ctx, plan, sink)
	if err != nil {
		return steps, err
	}
	record := func(step Step, applyErr error) error {
		var persistErr error
		steps, persistErr = recordAppliedStep(steps, step, sink)
		return errors.Join(applyErr, persistErr)
	}
	if shouldApplyDNS(plan.DNS) {
		// A foreign owner may appear while routes and rules are being applied.
		// Refuse a new resolved mutation and let the transaction roll back only
		// the already-persisted Podlaz resources.
		if err := checkDNSOwnershipBeforeMutation(ctx, e.DNS, plan.DNS.TargetLink); err != nil {
			return steps, withApplyFailureSubphase(applyFailureSubphaseDNS, err)
		}
		dnsStep, applyErr := e.DNS.Apply(ctx, plan.DNS)
		if err := record(dnsStep, withApplyFailureSubphase(applyFailureSubphaseDNS, applyErr)); err != nil {
			return steps, err
		}
	}
	if shouldApplyFirewall(plan.Firewall) {
		firewallStep, applyErr := e.Firewall.Apply(ctx, plan.Firewall)
		if err := record(firewallStep, withApplyFailureSubphase(applyFailureSubphaseNFTables, applyErr)); err != nil {
			return steps, err
		}
	}
	return steps, nil
}

func checkDNSOwnershipBeforeMutation(ctx context.Context, dns DNSExecutor, targetLink string) error {
	if observer, ok := dns.(interface {
		CheckDefaultDNSOwnership(context.Context, string) error
	}); ok {
		return observer.CheckDefaultDNSOwnership(ctx, targetLink)
	}
	return nil
}

func isAppliedStep(step Step) bool {
	return strings.TrimSpace(step.Kind) != "" && strings.TrimSpace(step.Target) != "" && strings.TrimSpace(step.Owner) != ""
}

// Verify checks base TUN state, systemd-resolved per-link DNS state, and
// podlaz-owned nftables state.
func (e DNSAwareTunExecutor) Verify(ctx context.Context, plan planner.TunPlan) error {
	if err := e.validate(plan); err != nil {
		return err
	}
	if err := e.Base.Verify(ctx, plan); err != nil {
		return err
	}
	if shouldApplyDNS(plan.DNS) {
		if err := e.DNS.Verify(ctx, plan.DNS); err != nil {
			return err
		}
	}
	if shouldApplyFirewall(plan.Firewall) {
		return e.Firewall.Verify(ctx, plan.Firewall)
	}
	return nil
}

// Rollback proves the transaction-bound link identity before the first
// link-scoped mutation. Only after this read-only gate succeeds does rollback
// proceed in the canonical order: firewall, DNS, policy rules/routes, address,
// and finally any owned link cleanup performed by the base executor. Each phase
// is a safety gate: a blocker stops later dependent destructive mutations so a
// protected usable data plane is not degraded into a stranded host.
func (e DNSAwareTunExecutor) Rollback(ctx context.Context, plan planner.TunPlan) error {
	if err := e.Base.VerifyRollbackIdentity(ctx, plan); err != nil {
		return err
	}
	if e.Firewall != nil && strings.TrimSpace(plan.Firewall.Table) != "" {
		if err := e.Firewall.Rollback(ctx, plan.Firewall); err != nil {
			return err
		}
	}
	if e.DNS != nil && strings.TrimSpace(plan.DNS.TargetLink) != "" {
		if err := e.DNS.Rollback(ctx, plan.DNS); err != nil {
			return err
		}
	}
	return e.Base.Rollback(ctx, plan)
}

func (e DNSAwareTunExecutor) validate(plan planner.TunPlan) error {
	if e.DNS == nil {
		return errors.New("missing DNS executor")
	}
	if err := validateDNSPlan(plan.DNS); err != nil {
		return err
	}
	if hasFirewallPlan(plan.Firewall) {
		if e.Firewall == nil {
			return errors.New("missing firewall executor")
		}
		if err := validateFirewallPlan(plan.Firewall); err != nil {
			return err
		}
	}
	return e.Base.validatePlan(plan)
}

func (e DNSAwareTunExecutor) BindTunAddress(ctx context.Context, plan planner.TunPlan, proof TunLinkCreationProof) (planner.TunPlan, error) {
	return e.Base.BindTunAddress(ctx, plan, proof)
}

// ResolvedDNSExecutor applies per-link DNS through resolvectl only. It never
// edits /etc/resolv.conf.
type ResolvedDNSExecutor struct {
	Runner CommandRunner

	// ApplyAttempts and ApplyPollInterval bound retries while systemd-resolved
	// registers a newly-created podlaz0 link. Only missing-link errors are retried.
	ApplyAttempts     int
	ApplyPollInterval time.Duration

	// VerifyAttempts and VerifyPollInterval bound systemd-resolved propagation
	// polling after Apply. Zero values use conservative production defaults.
	VerifyAttempts     int
	VerifyPollInterval time.Duration

	// Sleep is injectable for deterministic tests.
	Sleep func(context.Context, time.Duration) error
}

// Apply first removes any stale podlaz-owned per-link record, then configures
// the DNS servers, route-only default DNS domain, and per-link DNS default route.
func (e ResolvedDNSExecutor) Apply(ctx context.Context, plan planner.TunDNSPlan) (Step, error) {
	if err := validateDNSPlan(plan); err != nil {
		return Step{}, err
	}
	link := strings.TrimSpace(plan.TargetLink)
	result, err := observeCommand(ctx, e.Runner, "resolvectl", "revert", link)
	if err != nil && !resolvedCommandResultIsMissing(ctx, result, err) {
		return Step{}, fmt.Errorf("refresh stale systemd-resolved DNS for %s: %w", link, err)
	}
	args := append([]string{"dns", link}, plan.Servers...)
	if err := e.runResolvedApplyCommand(ctx, args...); err != nil {
		return Step{}, fmt.Errorf("configure systemd-resolved DNS server for %s: %w", link, err)
	}
	step := Step{Kind: "dns", Target: link, Description: plan.Reason, Owner: OwnerDNS}
	if err := e.runResolvedApplyCommand(ctx, "domain", link, resolvedRouteOnlyDomain); err != nil {
		return step, fmt.Errorf("configure systemd-resolved route-only DNS domain for %s: %w", link, err)
	}
	if err := e.runResolvedApplyCommand(ctx, "default-route", link, "yes"); err != nil {
		return step, fmt.Errorf("configure systemd-resolved DNS default route for %s: %w", link, err)
	}
	return step, nil
}

func (e ResolvedDNSExecutor) runResolvedApplyCommand(ctx context.Context, args ...string) error {
	attempts := e.ApplyAttempts
	if attempts <= 0 {
		attempts = defaultResolvedApplyAttempts
	}
	pollInterval := e.ApplyPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultResolvedApplyPollInterval
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		result, err := observeCommand(ctx, e.Runner, "resolvectl", args...)
		if err == nil {
			return nil
		}
		lastErr = err
		if !resolvedCommandResultIsMissing(ctx, result, err) || attempt == attempts {
			return err
		}
		if err := sleepResolvedDNSPoll(ctx, e.Sleep, pollInterval); err != nil {
			return errors.Join(lastErr, err)
		}
	}
	return lastErr
}

// Verify checks the exact Podlaz-owned per-link DNS configuration: the DNS
// server set, route-only default domain and default-route flag. Current Scopes
// remains system-derived and is not an ownership/configuration field. Transient
// propagation gaps are polled for a bounded period instead of failing
// immediately.
func (e ResolvedDNSExecutor) Verify(ctx context.Context, plan planner.TunDNSPlan) error {
	if err := validateDNSPlan(plan); err != nil {
		return err
	}
	link := strings.TrimSpace(plan.TargetLink)
	attempts := e.VerifyAttempts
	if attempts <= 0 {
		attempts = defaultResolvedVerifyAttempts
	}
	pollInterval := e.VerifyPollInterval
	if pollInterval <= 0 {
		pollInterval = defaultResolvedVerifyPollInterval
	}

	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		err := e.verifyResolvedDNSOnce(ctx, link, plan)
		if err == nil {
			return nil
		}
		lastErr = err
		var verifyErr resolvedDNSVerifyError
		if !errors.As(err, &verifyErr) || !verifyErr.retryable || attempt == attempts {
			return err
		}
		if err := sleepResolvedDNSPoll(ctx, e.Sleep, pollInterval); err != nil {
			return errors.Join(lastErr, err)
		}
	}
	return lastErr
}

func (e ResolvedDNSExecutor) verifyResolvedDNSOnce(ctx context.Context, link string, plan planner.TunDNSPlan) error {
	result, err := observeCommand(ctx, e.Runner, "resolvectl", "status", "--no-pager")
	if err != nil {
		return &DefaultDNSOwnershipError{Unknown: true}
	}
	links, ownershipErr := checkDefaultDNSOwnershipStatus(result.Stdout, link)
	if ownershipErr != nil {
		return ownershipErr
	}
	return verifyResolvedDNSLinks(links, link, plan)
}

// CheckResolvedDNSSnapshot applies the same ownership and composition checks
// as live verification without polling, executing commands, or changing DNS.
func CheckResolvedDNSSnapshot(dns netsnapshot.DNS, plan planner.TunDNSPlan) error {
	if err := CheckDefaultDNSOwnershipSnapshot(dns, plan.TargetLink); err != nil {
		return err
	}
	return verifyResolvedDNSLinks(dns.ResolvedLinks, plan.TargetLink, plan)
}

func verifyResolvedDNSLinks(links []netsnapshot.ResolvedLink, link string, plan planner.TunDNSPlan) error {
	targetLinks := findResolvedLinks(links, link)
	if len(targetLinks) == 0 {
		return newResolvedDNSVerifyError(link, true, "link status not found")
	}
	if len(targetLinks) != 1 {
		return newResolvedDNSVerifyError(link, false, "duplicate target link status records: %d", len(targetLinks))
	}
	if mismatch := resolvedLinkMismatch(targetLinks[0], plan); mismatch != "" {
		return newResolvedDNSVerifyError(link, true, "%s", mismatch)
	}
	return nil
}

func resolvedLinkMismatch(link netsnapshot.ResolvedLink, plan planner.TunDNSPlan) string {
	if !sameNormalizedDNSValues(link.DNSServers, plan.Servers) {
		return fmt.Sprintf("DNS servers mismatch: got %s want %s", strings.Join(normalizedDNSValues(link.DNSServers), ","), strings.Join(normalizedDNSValues(plan.Servers), ","))
	}
	if current := strings.TrimSpace(link.CurrentDNSServer); current != "" && !containsDNSValue(plan.Servers, current) {
		return fmt.Sprintf("current DNS server %s is outside the planned server set", current)
	}
	if !sameNormalizedDNSValues(link.DNSDomains, []string{resolvedRouteOnlyDomain}) {
		return fmt.Sprintf("DNS domains mismatch: got %s want %s", strings.Join(normalizedDNSValues(link.DNSDomains), ","), resolvedRouteOnlyDomain)
	}
	if !containsDNSValue(link.Protocols, "+DefaultRoute") {
		return "DNS default route is not enabled"
	}
	return ""
}

func sameNormalizedDNSValues(left, right []string) bool {
	left = normalizedDNSValues(left)
	right = normalizedDNSValues(right)
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func normalizedDNSValues(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

type resolvedDNSVerifyError struct {
	message   string
	retryable bool
}

func (e resolvedDNSVerifyError) Error() string {
	return e.message
}

func newResolvedDNSVerifyError(link string, retryable bool, format string, args ...any) error {
	return resolvedDNSVerifyError{
		message:   fmt.Sprintf("verify systemd-resolved DNS for %s: %s", link, fmt.Sprintf(format, args...)),
		retryable: retryable,
	}
}

func sleepResolvedDNSPoll(ctx context.Context, sleep func(context.Context, time.Duration) error, duration time.Duration) error {
	if duration <= 0 {
		return nil
	}
	if sleep != nil {
		return sleep(ctx, duration)
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func findForeignRouteOnlyDNSOwner(links []netsnapshot.ResolvedLink, targetLink string) (netsnapshot.ResolvedLink, bool) {
	for _, link := range links {
		if strings.TrimSpace(link.Name) == "" || link.Name == targetLink {
			continue
		}
		if !containsDNSValue(link.DNSDomains, resolvedRouteOnlyDomain) {
			continue
		}
		if containsDNSValue(link.Protocols, "+DefaultRoute") || strings.TrimSpace(link.CurrentDNSServer) != "" || len(link.DNSServers) > 0 {
			return link, true
		}
	}
	return netsnapshot.ResolvedLink{}, false
}

func findResolvedLinks(links []netsnapshot.ResolvedLink, name string) []netsnapshot.ResolvedLink {
	matches := make([]netsnapshot.ResolvedLink, 0, 1)
	for _, link := range links {
		if link.Name == name {
			matches = append(matches, link)
		}
	}
	return matches
}

func containsDNSValue(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// Rollback reverts all systemd-resolved per-link state for the podlaz link.
func (e ResolvedDNSExecutor) Rollback(ctx context.Context, plan planner.TunDNSPlan) error {
	link := strings.TrimSpace(plan.TargetLink)
	if link == "" {
		return nil
	}
	result, err := observeCommand(ctx, e.Runner, "resolvectl", "revert", link)
	if err != nil && !resolvedCommandResultIsMissing(ctx, result, err) {
		return fmt.Errorf("revert systemd-resolved DNS for %s: %w", link, err)
	}
	return nil
}

func validateDNSPlan(plan planner.TunDNSPlan) error {
	if plan.Action == planner.DNSActionBlocked {
		return fmt.Errorf("DNS desired state is blocked: %s", plan.Reason)
	}
	if plan.Action != "" && plan.Action != planner.DNSActionConfigure {
		return fmt.Errorf("unsupported DNS action %q", plan.Action)
	}
	if strings.TrimSpace(plan.TargetLink) == "" {
		return errors.New("missing DNS target link")
	}
	if len(plan.Servers) == 0 {
		return errors.New("missing DNS servers")
	}
	if plan.Backend != "" && plan.Backend != planner.DNSBackendSystemdResolved {
		return fmt.Errorf("unsupported DNS backend %q", plan.Backend)
	}
	return nil
}

func shouldApplyDNS(plan planner.TunDNSPlan) bool {
	return plan.Action == planner.DNSActionConfigure && strings.TrimSpace(plan.TargetLink) != ""
}

func hasFirewallPlan(plan planner.TunFirewallPlan) bool {
	return strings.TrimSpace(plan.Backend) != "" || strings.TrimSpace(plan.Family) != "" || strings.TrimSpace(plan.Table) != "" || strings.TrimSpace(plan.TableAction) != ""
}
