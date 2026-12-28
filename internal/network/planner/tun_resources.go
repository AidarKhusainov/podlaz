package planner

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"github.com/AidarKhusainov/podlaz/internal/network/snapshot"
	"github.com/AidarKhusainov/podlaz/internal/profile"
)

const tunAddressAllocationLastHost = 254
const tunRoutingTableAllocationLast = TunRoutingTableID + 99
const tunEgressMarkAllocationLast = TunEgressMark + 99

// TunResourceAllocation is the immutable set of collision-sensitive identities
// selected for one new TUN Network Session. It is derived from authoritative
// typed host evidence and must be persisted before mutation by the daemon.
type TunResourceAllocation struct {
	TunIPv4CIDR        string
	RoutingTableID     int
	ServerRulePriority int
	TunnelRulePriority int
	EgressMark         uint32
}

// AllocateTunResources selects deterministic, verified-free resources for one
// new Network Session. Historical values remain first-choice candidates only;
// their numeric shape never implies Podlaz ownership.
func AllocateTunResources(evidence snapshot.TunAllocationEvidence) (TunResourceAllocation, error) {
	if err := validateTunAllocationEvidence(evidence); err != nil {
		return TunResourceAllocation{}, err
	}

	cidr, err := allocateTunIPv4CIDR(evidence)
	if err != nil {
		return TunResourceAllocation{}, err
	}
	tableID, err := allocateTunRoutingTable(evidence)
	if err != nil {
		return TunResourceAllocation{}, err
	}
	serverPriority, tunnelPriority, err := allocateTunRulePriorities(evidence)
	if err != nil {
		return TunResourceAllocation{}, err
	}
	egressMark, err := allocateTunEgressMark(evidence)
	if err != nil {
		return TunResourceAllocation{}, err
	}
	return TunResourceAllocation{
		TunIPv4CIDR:        cidr,
		RoutingTableID:     tableID,
		ServerRulePriority: serverPriority,
		TunnelRulePriority: tunnelPriority,
		EgressMark:         egressMark,
	}, nil
}

func validateTunAllocationEvidence(evidence snapshot.TunAllocationEvidence) error {
	for _, address := range evidence.IPv4Addresses {
		if !address.IsValid() || !address.Addr().Is4() {
			return fmt.Errorf("allocate TUN resources: malformed IPv4 address inventory entry")
		}
	}
	for _, route := range evidence.IPv4Routes {
		if route.Table == 0 {
			return fmt.Errorf("allocate TUN resources: route inventory entry has no routing table")
		}
		if route.Default {
			if route.Destination.IsValid() {
				return fmt.Errorf("allocate TUN resources: default route inventory entry has a destination")
			}
			continue
		}
		if !route.Destination.IsValid() || !route.Destination.Addr().Is4() {
			return fmt.Errorf("allocate TUN resources: malformed IPv4 route inventory entry")
		}
	}
	for _, table := range evidence.ReservedRoutingTables {
		if table == 0 {
			return fmt.Errorf("allocate TUN resources: reserved routing table identity is unspecified")
		}
	}
	for _, rule := range evidence.IPv4PolicyRules {
		if rule.Priority == 0 || rule.Priority >= 32766 {
			return fmt.Errorf("allocate TUN resources: malformed policy-rule priority")
		}
	}
	return nil
}

func allocateTunIPv4CIDR(evidence snapshot.TunAllocationEvidence) (string, error) {
	for host := 1; host <= tunAddressAllocationLastHost; host++ {
		candidate := netip.MustParseAddr(fmt.Sprintf("198.18.0.%d", host))
		if !tunAllocationAddressOccupied(evidence, candidate) {
			return netip.PrefixFrom(candidate, 32).String(), nil
		}
	}
	return "", fmt.Errorf("allocate TUN resources: no collision-free TUN IPv4 address is available in the bounded session pool")
}

func tunAllocationAddressOccupied(evidence snapshot.TunAllocationEvidence, candidate netip.Addr) bool {
	for _, address := range evidence.IPv4Addresses {
		if address.Contains(candidate) {
			return true
		}
	}
	for _, route := range evidence.IPv4Routes {
		if !route.Default && route.Destination.Contains(candidate) {
			return true
		}
	}
	return false
}

func allocateTunRoutingTable(evidence snapshot.TunAllocationEvidence) (int, error) {
	used := map[uint32]struct{}{}
	for _, route := range evidence.IPv4Routes {
		used[route.Table] = struct{}{}
	}
	for _, table := range evidence.ReservedRoutingTables {
		used[table] = struct{}{}
	}
	for _, rule := range evidence.IPv4PolicyRules {
		if rule.Table != 0 {
			used[rule.Table] = struct{}{}
		}
	}
	for candidate := TunRoutingTableID; candidate <= tunRoutingTableAllocationLast; candidate++ {
		if _, occupied := used[uint32(candidate)]; !occupied {
			return candidate, nil
		}
	}
	return 0, fmt.Errorf("allocate TUN resources: no collision-free routing table is available in the bounded session pool")
}

func allocateTunRulePriorities(evidence snapshot.TunAllocationEvidence) (serverPriority, tunnelPriority int, err error) {
	used := map[uint32]struct{}{}
	upperTunnelPriority := TunRulePriority
	for _, rule := range evidence.IPv4PolicyRules {
		used[rule.Priority] = struct{}{}
		priority := int(rule.Priority)
		if priority <= upperTunnelPriority {
			upperTunnelPriority = priority - 1
		}
	}

	for tunnel := upperTunnelPriority; tunnel >= 2; tunnel-- {
		server := tunnel - 1
		_, serverOccupied := used[uint32(server)]
		_, tunnelOccupied := used[uint32(tunnel)]
		if !serverOccupied && !tunnelOccupied {
			return server, tunnel, nil
		}
	}
	return 0, 0, fmt.Errorf("allocate TUN resources: no collision-free policy-rule priority pair can precede the existing host policy rules")
}

func allocateTunEgressMark(evidence snapshot.TunAllocationEvidence) (uint32, error) {
	for candidate := TunEgressMark; candidate <= tunEgressMarkAllocationLast; candidate++ {
		occupied := false
		for _, rule := range evidence.IPv4PolicyRules {
			mask := rule.MarkMask
			if mask == 0 && rule.Mark != 0 {
				mask = ^uint32(0)
			}
			if mask != 0 && candidate&mask == rule.Mark&mask {
				occupied = true
				break
			}
		}
		if !occupied {
			return candidate, nil
		}
	}
	return 0, fmt.Errorf("allocate TUN resources: no collision-free Xray egress mark is available in the bounded session pool")
}

// PlanTunForSession builds a read-only plan from diagnostic snapshot evidence.
// Production mutation callers must use PlanTunForSessionWithAllocationEvidence.
func PlanTunForSession(p profile.Profile, s snapshot.Snapshot, opts TunOptions) (TunPlan, error) {
	evidence, err := snapshot.TunAllocationEvidenceFromSnapshot(s)
	if err != nil {
		return TunPlan{}, err
	}
	return PlanTunForSessionWithAllocationEvidence(p, s, evidence, opts)
}

// UsesMarkedTunEgress reports whether Xray owns endpoint selection. These
// profiles need a socket mark instead of a daemon-resolved server bypass.
func UsesMarkedTunEgress(p profile.Profile) bool {
	return profile.IsProviderXrayConfigProfile(p) || (p.Engine == profile.EngineXray && (p.Protocol == "vmess" || p.Protocol == "trojan" || p.Protocol == "shadowsocks"))
}

// PlanTunForSessionWithAllocationEvidence keeps diagnostic composition separate
// from collision-sensitive allocation authority.
func PlanTunForSessionWithAllocationEvidence(p profile.Profile, s snapshot.Snapshot, evidence snapshot.TunAllocationEvidence, opts TunOptions) (TunPlan, error) {
	if err := profile.Validate(p); err != nil {
		return TunPlan{}, err
	}
	resources, err := AllocateTunResources(evidence)
	if err != nil {
		return TunPlan{}, err
	}

	device := TunDevicePlan{Name: snapshot.DefaultTunName, MTU: DefaultTunMTU, Action: "verify", Reason: "Xray owns TUN link creation and lifetime; podlazd verifies the existing link before L3 mutations"}
	address := allocatedTunAddressPlan(device, resources.TunIPv4CIDR)
	table := strconv.Itoa(resources.RoutingTableID)
	routes := []TunRoutePlan{{
		Family:      "ipv4",
		Destination: IPv4DefaultRoute,
		Table:       table,
		Interface:   snapshot.DefaultTunName,
		Action:      "add",
		Reason:      "route default IPv4 traffic through the Podlaz TUN interface using this session's allocated table",
	}}
	policyRules := []TunPolicyRulePlan{{
		Family:   "ipv4",
		Priority: resources.TunnelRulePriority,
		Selector: IPv4DefaultSelector,
		Table:    table,
		Action:   "add",
		Reason:   "send default IPv4 traffic through this session's allocated routing table before pre-existing host policy rules",
	}}
	var serverBypass TunRoutePlan
	egressMark := uint32(0)
	dnsPlan := dnsPlan(s, device, normalizeDNSServers(opts.DNSServers))
	var firewall TunFirewallPlan
	if UsesMarkedTunEgress(p) {
		egressMark = resources.EgressMark
		policyRules = append([]TunPolicyRulePlan{{
			Family:   "ipv4",
			Priority: resources.ServerRulePriority,
			Selector: "fwmark " + strconv.FormatUint(uint64(resources.EgressMark), 10),
			Table:    MainRoutingTable,
			Action:   "add",
			Reason:   "keep Podlaz-marked Xray egress sockets on the ordinary main-table path before the full-tunnel policy rule",
		}}, policyRules...)
		firewall = firewallPlanForEgressMark(s, normalizeKillSwitchPolicy(opts.KillSwitchPolicy), device, resources.EgressMark)
	} else {
		serverIP := concreteServerBypassIP(s)
		serverBypass = allocatedServerBypassRoute(s, serverIP)
		if serverIP != "" {
			routes = append(routes, serverBypass)
			policyRules = append([]TunPolicyRulePlan{{
				Family:   "ipv4",
				Priority: resources.ServerRulePriority,
				Selector: "to " + serverIP + "/32",
				Table:    MainRoutingTable,
				Action:   "add",
				Reason:   "keep VPN server traffic on the concrete current bootstrap path before the full-tunnel policy rule",
			}}, policyRules...)
		}
		firewall = firewallPlan(s, normalizeKillSwitchPolicy(opts.KillSwitchPolicy), device, serverIP)
	}

	loopRisks := tunRouteLoopRisks(s)
	warnings := append([]string{}, s.Warnings...)
	warnings = append(warnings, tunSnapshotWarnings(s)...)
	warnings = append(warnings, dnsPlanWarnings(s, dnsPlan)...)
	warnings = append(warnings, firewallPlanWarnings(s, firewall)...)
	warnings = append(warnings, loopRisks...)

	steps := []string{
		"Collect the current host networking baseline read-only",
		fmt.Sprintf("Allocate TUN address %s, routing table %d, and policy priorities %d/%d for this Network Session", resources.TunIPv4CIDR, resources.RoutingTableID, resources.ServerRulePriority, resources.TunnelRulePriority),
		fmt.Sprintf("Plan Xray-owned TUN interface %s with MTU %d and daemon-side identity verification", device.Name, device.MTU),
		fmt.Sprintf("Plan daemon-owned IPv4 address %s on %s", address.CIDR, address.Interface),
		fmt.Sprintf("Plan routing table %d with IPv4 default route through %s", resources.RoutingTableID, device.Name),
	}
	if egressMark != 0 {
		steps = append(steps, fmt.Sprintf("Plan policy rule priority %d for Xray egress mark %d via %s", resources.ServerRulePriority, egressMark, MainRoutingTable))
	} else if serverBypass.Destination != "" {
		steps = append(steps, fmt.Sprintf("Plan policy rule priority %d for VPN server bootstrap via %s", resources.ServerRulePriority, MainRoutingTable))
	}
	steps = append(steps,
		fmt.Sprintf("Plan policy rule priority %d for default IPv4 traffic via table %d", resources.TunnelRulePriority, resources.RoutingTableID),
		fmt.Sprintf("Plan DNS backend %s on link %s with server(s) %s", dnsPlan.Backend, dnsPlan.TargetLink, strings.Join(dnsPlan.Servers, ", ")),
		fmt.Sprintf("Plan nftables table %s %s with %d chain(s), %d rule(s), and %s kill-switch policy", firewall.Family, firewall.Table, len(firewall.Chains), len(firewall.Rules), firewall.KillSwitch.Policy),
		"Leave unrelated TUN devices, routes, policy rules, DNS links, and firewall objects unchanged",
	)

	return TunPlan{
		Mode:          ModeTun,
		TunnelMode:    TunTunnelMode,
		ProfileID:     p.ID,
		ProfileName:   p.Name,
		Snapshot:      s,
		TunDevice:     device,
		TunAddress:    address,
		Routes:        routes,
		PolicyRules:   policyRules,
		ServerBypass:  serverBypass,
		EgressMark:    egressMark,
		DNS:           dnsPlan,
		Firewall:      firewall,
		LoopRisks:     loopRisks,
		Warnings:      compactWarnings(warnings),
		Steps:         steps,
		RollbackSteps: rollbackSteps(address, routes, policyRules, dnsPlan, firewall),
	}, nil
}

func allocatedTunAddressPlan(device TunDevicePlan, cidr string) TunAddressPlan {
	return TunAddressPlan{
		Family:      "ipv4",
		Interface:   device.Name,
		CIDR:        cidr,
		Scope:       "global",
		Action:      TunAddressActionAssign,
		Reason:      "assign the collision-free Podlaz-owned point address allocated for this Network Session",
		Owner:       TunAddressOwner,
		RollbackKey: device.Name + "/" + cidr,
		LinkKind:    "tun",
	}
}

func allocatedServerBypassRoute(s snapshot.Snapshot, serverIP string) TunRoutePlan {
	if serverIP == "" {
		return TunRoutePlan{Family: "ipv4", Destination: "<server-ip>", Table: MainRoutingTable, Action: "blocked", Reason: "server route did not resolve to a concrete IP address"}
	}
	action := "add"
	reason := "pin VPN server traffic to the concrete bootstrap path observed before the Podlaz full-tunnel policy"
	if exactServerBypassRouteExists(s, serverIP) {
		action = TunActionVerifyExisting
		reason = "use the exact pre-existing server bootstrap host route as a verified unowned prerequisite"
	}
	return TunRoutePlan{
		Family:      "ipv4",
		Destination: serverIP + "/32",
		Table:       MainRoutingTable,
		Interface:   s.ServerRoute.Interface,
		Gateway:     s.ServerRoute.Gateway,
		Action:      action,
		Reason:      reason,
	}
}

func exactServerBypassRouteExists(s snapshot.Snapshot, serverIP string) bool {
	if strings.TrimSpace(serverIP) == "" || s.IPv4Routes.Inspection.Status != snapshot.StatusDetected {
		return false
	}
	wantDestination := serverIP + "/32"
	for _, route := range s.IPv4Routes.Routes {
		if route.Status != snapshot.StatusDetected || strings.TrimSpace(route.Destination) != wantDestination {
			continue
		}
		if !mainTableIdentity(route.Table) {
			continue
		}
		if strings.TrimSpace(route.Interface) != strings.TrimSpace(s.ServerRoute.Interface) || strings.TrimSpace(route.Gateway) != strings.TrimSpace(s.ServerRoute.Gateway) {
			continue
		}
		return true
	}
	return false
}

func mainTableIdentity(table string) bool {
	switch strings.TrimSpace(table) {
	case "", MainRoutingTable, "254":
		return true
	default:
		return false
	}
}

// TunResourceAllocationFromPlan extracts and validates the exact allocated
// identities that must be persisted with a newly planned session.
func TunResourceAllocationFromPlan(plan TunPlan) (TunResourceAllocation, error) {
	allocation := TunResourceAllocation{TunIPv4CIDR: strings.TrimSpace(plan.TunAddress.CIDR)}
	for _, route := range plan.Routes {
		if route.Destination != IPv4DefaultRoute || route.Interface != snapshot.DefaultTunName {
			continue
		}
		table, err := strconv.Atoi(strings.TrimSpace(route.Table))
		if err != nil || table <= 0 {
			return TunResourceAllocation{}, fmt.Errorf("TUN plan has no exact numeric session routing table")
		}
		allocation.RoutingTableID = table
		break
	}
	for _, rule := range plan.PolicyRules {
		switch {
		case rule.Table == MainRoutingTable && strings.HasPrefix(strings.TrimSpace(rule.Selector), "to "):
			allocation.ServerRulePriority = rule.Priority
		case rule.Table == MainRoutingTable && strings.HasPrefix(strings.TrimSpace(rule.Selector), "fwmark "):
			mark, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(rule.Selector), "fwmark ")), 0, 32)
			if err != nil || mark == 0 {
				return TunResourceAllocation{}, fmt.Errorf("TUN plan has invalid Xray egress mark")
			}
			allocation.ServerRulePriority = rule.Priority
			allocation.EgressMark = uint32(mark)
		case rule.Priority > 0 && rule.Table == strconv.Itoa(allocation.RoutingTableID):
			allocation.TunnelRulePriority = rule.Priority
		}
	}
	if allocation.TunIPv4CIDR == "" || allocation.RoutingTableID <= 0 || allocation.ServerRulePriority <= 0 || allocation.TunnelRulePriority <= 0 || allocation.ServerRulePriority >= allocation.TunnelRulePriority {
		return TunResourceAllocation{}, fmt.Errorf("TUN plan is missing a complete exact session resource allocation")
	}
	return allocation, nil
}
