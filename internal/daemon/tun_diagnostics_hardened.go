package daemon

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

func buildHardenedTunDiagnosticAdapters(input tunDiagnosticInput) tundiag.ProbeAdapters {
	adapters := buildTunDiagnosticAdapters(input)
	client := tundiag.NetworkClient{}
	adapters.ServerBypass = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunServerBypassPath(ctx, input.plan)
	}
	adapters.HTTPSCloudflare = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunHTTPSEvidence(ctx, client, "https-cloudflare-small", tundiag.ClassHTTPSFailure)
	}
	adapters.HTTPSGoogle = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunHTTPSEvidence(ctx, client, "https-google-small", tundiag.ClassHTTPSFailure)
	}
	adapters.PMTUCloudflare = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunHTTPSEvidence(ctx, client, "pmtu-cloudflare-16k", tundiag.ClassHTTPSFailure)
	}
	adapters.PMTUHetzner = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunHTTPSEvidence(ctx, client, "pmtu-hetzner-16k", tundiag.ClassHTTPSFailure)
	}
	return adapters
}

func probeTunServerBypassPath(ctx context.Context, plan planner.TunPlan) tundiag.ProbeResult {
	if plan.EgressMark != 0 {
		return probeTunMarkedEgressBypass(ctx, plan)
	}
	bypass := tunDiagnosticServerBypass(plan)
	target := strings.TrimSuffix(strings.TrimSpace(bypass.Destination), "/32")
	if net.ParseIP(target) == nil {
		return diagnosticFailure(tundiag.ClassServerBypassFailure, "transaction has no concrete VPN server bypass address")
	}
	route, routeCommand, routeErr := lookupTunRoute(ctx, "-4", target)
	ruleResult, ruleErr := tunDiagnosticCommandRunner(ctx, "ip", "-4", "rule", "show")
	result := tundiag.ProbeResult{Evidence: tundiag.Evidence{
		Route:    &route,
		Commands: []tundiag.CommandEvidence{routeCommand, commandEvidence(ruleResult)},
	}}
	if routeErr != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassServerBypassFailure
		result.Error = routeErr.Error()
		return result
	}
	if ruleErr != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassPolicyRuleFailure
		result.Error = "inspect VPN server bypass policy rule: " + ruleErr.Error()
		return result
	}
	plannedRule, ok := tunDiagnosticServerBypassPolicyRule(plan, target)
	if !ok {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassPolicyRuleFailure
		result.Error = "transaction has no exact persisted VPN server bypass policy rule"
		return result
	}
	rule := tunDiagnosticHardenedServerBypassRule(ruleResult.stdout, plannedRule)
	if rule == "" {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassPolicyRuleFailure
		result.Error = fmt.Sprintf("missing priority %d rule routing VPN server %s through %s", plannedRule.Priority, target, plannedRule.Table)
		return result
	}
	result.Evidence.PolicyRules = []string{rule}
	route.Rule = rule
	if route.Table == "" {
		route.Table = planner.MainRoutingTable
	}
	if route.Table != planner.MainRoutingTable {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassServerBypassFailure
		result.Error = fmt.Sprintf("VPN server route uses table %s; expected main", route.Table)
		return result
	}
	if route.Interface == netsnapshot.DefaultTunName || (bypass.Interface != "" && route.Interface != bypass.Interface) {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassServerBypassFailure
		result.Error = fmt.Sprintf("VPN server route uses interface %s; expected physical interface %s", route.Interface, emptyAs(bypass.Interface, "outside podlaz0"))
		return result
	}
	if bypass.Gateway != "" && route.Gateway != bypass.Gateway {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassServerBypassFailure
		result.Error = fmt.Sprintf("VPN server route uses gateway %s; expected %s", emptyAs(route.Gateway, "direct"), bypass.Gateway)
		return result
	}
	result.Status = tundiag.ProbePass
	return result
}

func probeTunMarkedEgressBypass(ctx context.Context, plan planner.TunPlan) tundiag.ProbeResult {
	expectedMark := strconv.FormatUint(uint64(plan.EgressMark), 10)
	var planned planner.TunPolicyRulePlan
	matches := 0
	for _, rule := range plan.PolicyRules {
		if rule.Priority <= 0 || strings.TrimSpace(rule.Table) != planner.MainRoutingTable {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(rule.Selector))
		if len(fields) != 2 || fields[0] != "fwmark" {
			continue
		}
		got, ok := canonicalTunFwmarkIdentity(fields[1])
		want, wantOK := canonicalTunFwmarkIdentity(expectedMark)
		if !ok || !wantOK || got != want {
			continue
		}
		planned = rule
		matches++
	}
	if matches != 1 {
		return diagnosticFailure(tundiag.ClassPolicyRuleFailure, "transaction has no exact persisted marked Xray egress policy rule")
	}

	ruleResult, err := tunDiagnosticCommandRunner(ctx, "ip", "-4", "rule", "show")
	result := tundiag.ProbeResult{Evidence: tundiag.Evidence{
		Commands: []tundiag.CommandEvidence{commandEvidence(ruleResult)},
	}}
	if err != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassPolicyRuleFailure
		result.Error = "inspect marked Xray egress policy rule: " + err.Error()
		return result
	}
	wantMark, _ := canonicalTunFwmarkIdentity(expectedMark)
	priority := strconv.Itoa(planned.Priority) + ":"
	for _, raw := range strings.Split(ruleResult.stdout, "\n") {
		line := strings.TrimSpace(raw)
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != priority {
			continue
		}
		fromAll := false
		toPresent := false
		mainTable := false
		mark := ""
		for i := 1; i+1 < len(fields); i++ {
			switch fields[i] {
			case "from":
				fromAll = fields[i+1] == "all"
			case "to":
				toPresent = true
			case "fwmark":
				mark = fields[i+1]
			case "lookup", "table":
				mainTable = fields[i+1] == planner.MainRoutingTable
			}
		}
		gotMark, ok := canonicalTunFwmarkIdentity(mark)
		if fromAll && !toPresent && mainTable && ok && gotMark == wantMark {
			result.Evidence.PolicyRules = []string{line}
			result.Status = tundiag.ProbePass
			return result
		}
	}
	result.Status = tundiag.ProbeFail
	result.Classification = tundiag.ClassPolicyRuleFailure
	result.Error = fmt.Sprintf("missing priority %d fwmark %d rule routing marked Xray egress through main", planned.Priority, plan.EgressMark)
	return result
}

func tunDiagnosticServerBypassPolicyRule(plan planner.TunPlan, target string) (planner.TunPolicyRulePlan, bool) {
	wantSelector := "to " + strings.TrimSuffix(strings.TrimSpace(target), "/32") + "/32"
	var match planner.TunPolicyRulePlan
	matches := 0
	for _, rule := range plan.PolicyRules {
		if rule.Priority <= 0 ||
			strings.TrimSpace(rule.Selector) != wantSelector ||
			strings.TrimSpace(rule.Table) != planner.MainRoutingTable {
			continue
		}
		match = rule
		matches++
	}
	return match, matches == 1
}

func tunDiagnosticHardenedServerBypassRule(output string, expected planner.TunPolicyRulePlan) string {
	if expected.Priority <= 0 ||
		strings.TrimSpace(expected.Table) != planner.MainRoutingTable ||
		!strings.HasPrefix(strings.TrimSpace(expected.Selector), "to ") {
		return ""
	}
	target := strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(expected.Selector), "to ")), "/32")
	if net.ParseIP(target) == nil {
		return ""
	}
	priority := strconv.Itoa(expected.Priority) + ":"
	for _, raw := range strings.Split(output, "\n") {
		line := strings.TrimSpace(raw)
		fields := strings.Fields(line)
		if len(fields) == 0 || fields[0] != priority {
			continue
		}
		targetOK := false
		mainOK := false
		fromOK := true
		hasMark := false
		for i := 1; i+1 < len(fields); i++ {
			switch fields[i] {
			case "from":
				fromOK = fields[i+1] == "all"
			case "to":
				targetOK = strings.TrimSuffix(fields[i+1], "/32") == target
			case "lookup", "table":
				mainOK = fields[i+1] == planner.MainRoutingTable
			case "fwmark":
				hasMark = true
			}
		}
		if targetOK && mainOK && fromOK && !hasMark {
			return line
		}
	}
	return ""
}

func probeTunHTTPSEvidence(ctx context.Context, client tundiag.NetworkClient, targetID string, classification tundiag.Classification) tundiag.ProbeResult {
	target, ok := tundiag.FindTarget(targetID)
	if !ok {
		return diagnosticFailure(tundiag.ClassInternalDiagnosticError, "missing endpoint catalog target "+targetID)
	}
	evidence, err := client.HTTPSWithEvidence(ctx, target)
	result := tundiag.ProbeResult{Evidence: tundiag.Evidence{Endpoint: target.URL, HTTP: &evidence}}
	if err != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = classification
		result.Error = err.Error()
		return result
	}
	if target.Kind == tundiag.TargetPMTU && evidence.BytesRead < target.MaxResponseBytes {
		evidence.FailurePhase = "short_body"
		result.Evidence.HTTP = &evidence
		result.Status = tundiag.ProbeFail
		result.Classification = classification
		result.Error = fmt.Sprintf("bounded transfer returned %d of %d requested bytes", evidence.BytesRead, target.MaxResponseBytes)
		return result
	}
	result.Status = tundiag.ProbePass
	return result
}

// Both supported Privacy Envelope compositions reject unmarked IPv6 TCP
// outside loopback and the owned TUN. Check the actual nftables composition
// for this active transaction without invoking any lifecycle transition.
func (m *XrayManager) directIPv6Blocked(ctx context.Context, transactionID, tunName string) bool {
	store := newNetworkSessionContinuationStore(m.runtimeDir(), nil)
	authority, exists, err := inspectCurrentBootNetworkSessionAuthority(store)
	if err != nil || !exists || authority.state == nil || authority.state.Replacement != nil {
		return false
	}
	state, process := m.activeTunRuntimeIdentity()
	if state.TransactionID != transactionID || process == nil {
		return false
	}
	source, err := loadProtectedTunReplacementSource(m.runtimeDir(), state, process, *authority.state)
	if err != nil || source.Kind != protectedTunReplacementActive || source.Protection.TunInterface != tunName {
		return false
	}
	envelope, err := privacyEnvelopePlanFromAuthority(source.Protection)
	if err != nil || (netexecutor.PrivacyEnvelopeExecutor{}).Verify(ctx, envelope) != nil {
		return false
	}
	current, child := m.activeTunRuntimeIdentity()
	return current.Connection == "active" && current.TransactionID == transactionID && child != nil && child.PID == process.PID
}

func probeTunIPv6Path(ctx context.Context, client tundiag.NetworkClient, input tunDiagnosticInput) tundiag.ProbeResult {
	plan, snapshot := input.plan, input.snapshot
	addressResult, addressErr := tunDiagnosticCommandRunner(ctx, "ip", "-6", "-brief", "address", "show")
	ruleResult, ruleErr := tunDiagnosticCommandRunner(ctx, "ip", "-6", "rule", "show")
	tunName := emptyAs(plan.TunDevice.Name, netsnapshot.DefaultTunName)
	uplinkAddresses, tunAddresses := parseTunDiagnosticGlobalIPv6Addresses(addressResult.stdout, snapshot.DefaultIPv4.Interface, tunName)
	evidence := tundiag.IPv6Evidence{
		State:            string(snapshot.IPv6.Status),
		DefaultInterface: snapshot.DefaultIPv6.Interface,
		RouteTable:       snapshot.DefaultIPv6.Raw,
		UplinkAddresses:  uplinkAddresses,
		TunAddresses:     tunAddresses,
	}
	result := tundiag.ProbeResult{Evidence: tundiag.Evidence{
		IPv6:        &evidence,
		Commands:    []tundiag.CommandEvidence{commandEvidence(addressResult), commandEvidence(ruleResult)},
		PolicyRules: nonEmptyLines(ruleResult.stdout),
	}}
	if addressErr != nil || ruleErr != nil ||
		(snapshot.IPv6.Status != netsnapshot.StatusDetected && snapshot.IPv6.Status != netsnapshot.StatusMissing) ||
		snapshot.DefaultIPv6.Status != snapshot.IPv6.Status {
		evidence.State = "inspection_unavailable"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassInternalDiagnosticError
		result.Error = "IPv6 address, rule or default route inspection unavailable"
		return result
	}
	if snapshot.IPv6.Status == netsnapshot.StatusMissing && len(uplinkAddresses) == 0 && len(tunAddresses) == 0 {
		evidence.State = "not_present"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassIPv6NotPresent
		result.Error = "host has no detected global-unicast IPv6 path"
		return result
	}
	if snapshot.DefaultIPv6.Status != netsnapshot.StatusDetected {
		evidence.State = "unusable"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassIPv6Unusable
		result.Error = "IPv6 is present but no usable default route was detected"
		return result
	}
	addresses, err := client.Resolve(ctx, "www.cloudflare.com")
	if err != nil {
		evidence.State = "unusable"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassIPv6Unusable
		result.Error = "resolve IPv6 diagnostic target: " + err.Error()
		return result
	}
	address := preferredAddress(addresses, true)
	result.Evidence.ResolvedAddresses = addresses
	if address == "" {
		evidence.State = "unusable"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassIPv6Unusable
		result.Error = "diagnostic target returned no IPv6 address"
		return result
	}
	route, routeCommand, err := lookupTunRouteForAddress(ctx, address)
	result.Evidence.Route = &route
	result.Evidence.Commands = append(result.Evidence.Commands, routeCommand)
	if err != nil {
		evidence.State = "unusable"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassIPv6Unusable
		result.Error = "lookup IPv6 route: " + err.Error()
		return result
	}
	if route.Interface != tunName {
		if route.Interface != "" && route.Interface != "lo" && input.directIPv6Blocked != nil &&
			input.directIPv6Blocked(ctx, input.state.TransactionID, tunName) {
			evidence.State = "direct_blocked"
			result.Status = tundiag.ProbePass
			return result
		}
		evidence.State = "possible_leak"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassIPv6Leak
		result.Error = "IPv6 route bypasses " + tunName + " via " + route.Interface
		return result
	}
	duration, err := client.TCP(ctx, address, 443)
	result.DurationMS = duration.Milliseconds()
	if err != nil {
		evidence.State = "unusable"
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassIPv6Unusable
		result.Error = "IPv6 TCP/443 connect failed: " + err.Error()
		return result
	}
	evidence.State = "through_tun"
	result.Status = tundiag.ProbePass
	return result
}

func parseTunDiagnosticGlobalIPv6Addresses(output, uplink, tunName string) ([]string, []string) {
	var uplinkAddresses []string
	var tunAddresses []string
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		name := strings.TrimSuffix(fields[0], ":")
		for _, field := range fields[2:] {
			candidate := strings.TrimSuffix(strings.TrimSpace(field), ",")
			ip, _, err := net.ParseCIDR(candidate)
			if err != nil {
				ip = net.ParseIP(strings.TrimSuffix(candidate, "/128"))
			}
			if ip == nil || ip.To4() != nil || !ip.IsGlobalUnicast() || ip.IsLinkLocalUnicast() {
				continue
			}
			if name == uplink {
				uplinkAddresses = append(uplinkAddresses, candidate)
			}
			if name == tunName {
				tunAddresses = append(tunAddresses, candidate)
			}
		}
	}
	sort.Strings(uplinkAddresses)
	sort.Strings(tunAddresses)
	return uplinkAddresses, tunAddresses
}

func nonEmptyLines(output string) []string {
	var lines []string
	for _, raw := range strings.Split(output, "\n") {
		if line := strings.TrimSpace(raw); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
