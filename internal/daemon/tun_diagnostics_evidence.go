package daemon

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"

	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
	"github.com/AidarKhusainov/podlaz/internal/tundiag"
)

func buildTunDiagnosticAdapters(input tunDiagnosticInput) tundiag.ProbeAdapters {
	adapters := tunDiagnosticAdapters(input)
	client := tundiag.NetworkClient{}
	adapters.Session = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunDiagnosticOwnership(ctx, input)
	}
	adapters.DNSState = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunDNSRouting(ctx, input.plan, input.snapshot)
	}
	adapters.SystemResolver = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunSystemResolverRoute(ctx, client, input.plan, "example.com")
	}
	adapters.TCP443 = func(ctx context.Context) tundiag.ProbeResult {
		return probeTunTCPRoute(ctx, client, input.plan, "www.cloudflare.com", 443)
	}
	return adapters
}

func probeTunDiagnosticOwnership(ctx context.Context, input tunDiagnosticInput) tundiag.ProbeResult {
	base := probeTunDiagnosticSession(input)
	if base.Status != tundiag.ProbePass {
		return base
	}
	tunName := emptyAs(input.plan.TunDevice.Name, netsnapshot.DefaultTunName)
	foundTun := false
	for _, device := range input.snapshot.TunDevices {
		if device.Name == tunName && device.Status == netsnapshot.StatusDetected {
			foundTun = true
			break
		}
	}
	result := tundiag.ProbeResult{Status: tundiag.ProbePass, Evidence: tundiag.Evidence{Notes: []string{
		"active transaction and Xray process agree on TUN mode",
		"TUN interface " + tunName + " is present in the current snapshot",
	}}}
	if !foundTun {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassOwnershipMismatch
		result.Error = "active TUN metadata exists but " + tunName + " is not detected"
		return result
	}
	if !tunDiagnosticFirewallRequired(input.plan.Firewall) {
		result.Evidence.Notes = append(result.Evidence.Notes, "nftables ownership is not required by this transaction")
		return result
	}
	family := emptyAs(input.plan.Firewall.Family, netsnapshot.DefaultNFTFamily)
	tableName := emptyAs(input.plan.Firewall.Table, netsnapshot.DefaultNFTTable)
	if input.snapshot.Nftables.PodlazTable.Status != netsnapshot.StatusDetected {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassOwnershipMismatch
		result.Error = fmt.Sprintf("expected nftables table inet %s is not present in the current snapshot", tableName)
		return result
	}
	commandResult, err := tunDiagnosticCommandRunner(ctx, "nft", "list", "table", family, tableName)
	result.Evidence.Commands = append(result.Evidence.Commands, commandEvidence(commandResult))
	if err != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassOwnershipMismatch
		result.Error = "inspect expected nftables ownership: " + err.Error()
		return result
	}
	result.Evidence.Notes = append(result.Evidence.Notes, "nftables table "+family+" "+tableName+" is present and readable")
	return result
}

func probeTunDNSRouting(ctx context.Context, plan planner.TunPlan, snapshot netsnapshot.Snapshot) tundiag.ProbeResult {
	targetLink := emptyAs(plan.DNS.TargetLink, netsnapshot.DefaultTunName)
	result := probeTunDNSState(plan, snapshot)
	if result.Status != tundiag.ProbePass {
		return result
	}
	for _, server := range plan.DNS.Servers {
		route, command, err := lookupTunRouteForAddress(ctx, server)
		result.Evidence.Commands = append(result.Evidence.Commands, command)
		if err != nil {
			result.Status = tundiag.ProbeFail
			result.Classification = tundiag.ClassRouteFailure
			result.Error = fmt.Sprintf("lookup route to DNS server %s: %v", server, err)
			return result
		}
		if route.Interface != targetLink {
			result.Status = tundiag.ProbeFail
			result.Classification = tundiag.ClassRouteFailure
			result.Error = fmt.Sprintf("DNS server %s routes through %s; expected %s", server, route.Interface, targetLink)
			result.Evidence.Route = &route
			return result
		}
		result.Evidence.Notes = append(result.Evidence.Notes, fmt.Sprintf("DNS server %s routes through %s", server, targetLink))
	}
	return result
}

func probeTunSystemResolverRoute(ctx context.Context, client tundiag.NetworkClient, plan planner.TunPlan, name string) tundiag.ProbeResult {
	addresses, err := client.Resolve(ctx, name)
	if err != nil {
		return tundiag.ProbeResult{Status: tundiag.ProbeFail, Classification: tundiag.ClassDNSResolutionFailure, Error: err.Error()}
	}
	address := preferredAddress(addresses, false)
	if address == "" {
		return tundiag.ProbeResult{Status: tundiag.ProbeFail, Classification: tundiag.ClassDNSResolutionFailure, Error: "system resolver returned no usable IPv4 address", Evidence: tundiag.Evidence{ResolvedAddresses: addresses}}
	}
	route, command, err := lookupTunRouteForAddress(ctx, address)
	result := tundiag.ProbeResult{Evidence: tundiag.Evidence{ResolvedAddresses: addresses, Route: &route, Commands: []tundiag.CommandEvidence{command}}}
	if err != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassRouteFailure
		result.Error = "lookup route to resolved address: " + err.Error()
		return result
	}
	expectedInterface := emptyAs(plan.TunDevice.Name, netsnapshot.DefaultTunName)
	if route.Interface != expectedInterface {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassRouteFailure
		result.Error = fmt.Sprintf("resolved address %s routes through %s; expected %s", address, route.Interface, expectedInterface)
		return result
	}
	result.Status = tundiag.ProbePass
	return result
}

func probeTunTCPRoute(ctx context.Context, client tundiag.NetworkClient, plan planner.TunPlan, host string, port uint16) tundiag.ProbeResult {
	addresses, err := client.Resolve(ctx, host)
	if err != nil {
		return tundiag.ProbeResult{Status: tundiag.ProbeFail, Classification: tundiag.ClassDNSResolutionFailure, Error: err.Error()}
	}
	address := preferredAddress(addresses, false)
	if address == "" {
		return tundiag.ProbeResult{Status: tundiag.ProbeFail, Classification: tundiag.ClassDNSResolutionFailure, Error: "resolver returned no usable IPv4 address", Evidence: tundiag.Evidence{ResolvedAddresses: addresses}}
	}
	route, command, err := lookupTunRouteForAddress(ctx, address)
	result := tundiag.ProbeResult{Evidence: tundiag.Evidence{Endpoint: net.JoinHostPort(address, strconv.Itoa(int(port))), ResolvedAddresses: addresses, Route: &route, Commands: []tundiag.CommandEvidence{command}}}
	if err != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassRouteFailure
		result.Error = "lookup route to TCP target: " + err.Error()
		return result
	}
	expectedInterface := emptyAs(plan.TunDevice.Name, netsnapshot.DefaultTunName)
	if route.Interface != expectedInterface {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassRouteFailure
		result.Error = fmt.Sprintf("TCP target %s routes through %s; expected %s", address, route.Interface, expectedInterface)
		return result
	}
	duration, err := client.TCP(ctx, address, port)
	result.DurationMS = duration.Milliseconds()
	if err != nil {
		result.Status = tundiag.ProbeFail
		result.Classification = tundiag.ClassTCP443Failure
		result.Error = err.Error()
		return result
	}
	result.Status = tundiag.ProbePass
	return result
}

func lookupTunRouteForAddress(ctx context.Context, address string) (tundiag.RouteEvidence, tundiag.CommandEvidence, error) {
	ip := net.ParseIP(strings.TrimSpace(address))
	if ip == nil {
		return tundiag.RouteEvidence{Destination: address}, tundiag.CommandEvidence{}, fmt.Errorf("%q is not an IP address", address)
	}
	family := "-6"
	if ip.To4() != nil {
		family = "-4"
	}
	return lookupTunRoute(ctx, family, address)
}

func preferredAddress(addresses []string, ipv6 bool) string {
	copyOfAddresses := append([]string(nil), addresses...)
	sort.Strings(copyOfAddresses)
	for _, address := range copyOfAddresses {
		ip := net.ParseIP(address)
		if ip == nil {
			continue
		}
		if ipv6 && ip.To4() == nil {
			return address
		}
		if !ipv6 && ip.To4() != nil {
			return address
		}
	}
	return ""
}

func tunDiagnosticLocalAddresses(interfaceName string) []string {
	if strings.TrimSpace(interfaceName) == "" {
		return nil
	}
	iface, err := net.InterfaceByName(interfaceName)
	if err != nil {
		return nil
	}
	addresses, err := iface.Addrs()
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(addresses))
	for _, address := range addresses {
		out = append(out, address.String())
	}
	sort.Strings(out)
	return out
}

func tunDiagnosticConnectionName(snapshot netsnapshot.Snapshot) string {
	physicalInterface := snapshot.DefaultIPv4.Interface
	for _, connection := range snapshot.NetworkManager.ActiveConnections {
		if connection.Device == physicalInterface {
			return connection.Name
		}
	}
	return ""
}

func tunDiagnosticDoHEndpoints() []string {
	targets := tundiag.TargetsByKind(tundiag.TargetDoH)
	endpoints := make([]string, 0, len(targets))
	for _, target := range targets {
		endpoints = append(endpoints, target.URL)
	}
	return endpoints
}

func tunDiagnosticNftablesStatus(plan planner.TunPlan, snapshot netsnapshot.Snapshot) string {
	if !tunDiagnosticFirewallRequired(plan.Firewall) {
		return "not required by transaction"
	}
	if snapshot.Nftables.PodlazTable.Status != netsnapshot.StatusDetected {
		return "expected table not detected"
	}
	family := emptyAs(plan.Firewall.Family, netsnapshot.DefaultNFTFamily)
	table := emptyAs(plan.Firewall.Table, netsnapshot.DefaultNFTTable)
	return "owned table " + family + " " + table + " detected"
}

func tunDiagnosticFirewallRequired(firewall planner.TunFirewallPlan) bool {
	if firewall.Backend != planner.FirewallBackendNftables || strings.TrimSpace(firewall.Table) == "" {
		return false
	}
	return firewall.TableAction != planner.FirewallActionSkip && firewall.TableAction != planner.FirewallActionBlocked
}
