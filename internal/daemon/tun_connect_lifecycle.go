package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/AidarKhusainov/podlaz/internal/api"
	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
	netsnapshot "github.com/AidarKhusainov/podlaz/internal/network/snapshot"
	"github.com/AidarKhusainov/podlaz/internal/profile"
	txstate "github.com/AidarKhusainov/podlaz/internal/state"
)

var (
	preflightNativeTunSupport          = preflightXrayNativeTunSupport
	preflightTunRuntimeConfig          = preflightXrayTunSupport
	validateTunRuntimeDependenciesHook = validateTunRuntimeDependencies
)

type tunCoreRuntimePlan struct {
	RuntimeConfigPath string
	XrayConfig        []byte
	Status            string
	Warnings          []string
	ConnectivityProbe tunConnectivityProbeConfig
}

func (m *XrayManager) connectTun(ctx context.Context, req api.ConnectRequest) (response api.LifecycleResponse, retErr error) {
	// Even an admission that fails before collecting diagnostics supersedes
	// attribution to the previous attempt. Retain the saved evidence as history.
	m.diagnosticMu.Lock()
	m.latestTunFailure = nil
	m.diagnosticMu.Unlock()

	p := profileFromSnapshot(req.Profile)
	if err := profile.Validate(p); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	if err := validateE2ETunHookConfig(); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	coreIdentity, err := tunCoreExecutionIdentity()
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", err)
	}

	runtimeDir := m.runtimeDir()
	runtimeConfigPath := filepath.Join(runtimeDir, generatedDirName, generatedXrayName)
	preflightConfigPath := filepath.Join(runtimeDir, "preflight", generatedXrayName)
	xrayPath, err := m.resolveXrayPath()
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", wrapRuntimeUnavailable("Xray", err))
	}
	if err := validatePackagedRuntimeArchitecture(xrayPath, "Xray"); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", err)
	}
	if err := validateTunRuntimeDependenciesHook(); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", err)
	}
	if err := preflightNativeTunSupport(ctx, xrayPath, coreIdentity); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", err)
	}

	policy := api.NormalizeHandoffPolicy(req.Handoff)
	m.mu.Lock()
	active := m.cmd != nil || m.state.Connection == "active"
	activeMode := m.state.Mode
	m.mu.Unlock()
	if active && (policy != api.HandoffReplacePodlaz || activeMode != planner.ModeTun) {
		return api.LifecycleResponse{}, withTunFailurePhase("handoff", "", "not-started", errConnectionAlreadyActive)
	}

	sessionStore := newNetworkSessionStateStore(runtimeDir, nil)
	replacementSource, protectedReplacement, err := m.loadProtectedTunReplacementForRequest(sessionStore, req)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("handoff", "", "not-started", err)
	}
	snapshotOpts := netsnapshot.Options{Server: p.Server}
	if protectedReplacement {
		snapshotOpts.Server, err = protectedReplacementBootstrap(ctx, replacementSource, req, resolveTunDNSNameScoped)
		if err != nil {
			return api.LifecycleResponse{}, withTunFailurePhase("server-bypass", "", "not-started", err)
		}
	}
	snapshot := m.collectTunResourceSnapshot(ctx, snapshotOpts)
	// A proven competing ~. owner blocks immediately. Missing/unsupported
	// resolved remains subject to the existing, more specific DNS planner
	// preflight, which also refuses mutation before active handoff.
	if snapshot.DNS.Resolved.Status == netsnapshot.StatusDetected {
		if err := netexecutor.CheckDefaultDNSOwnershipSnapshot(snapshot.DNS, netsnapshot.DefaultTunName); err != nil {
			return api.LifecycleResponse{}, withTunFailurePhase("dns-ownership-preflight", "", "not-started", err)
		}
	}
	allocationEvidence, err := m.collectTunAllocationEvidence(ctx, snapshot)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	preHandoffPlan, err := planner.PlanTunForSessionWithAllocationEvidence(p, snapshot, allocationEvidence, planner.TunOptions{})
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	preHandoffPlan = xrayOwnedTunPlan(preHandoffPlan)
	if preHandoffPlan.EgressMark == 0 {
		server, err := requireTunRuntimeServerBypass(preHandoffPlan)
		if err != nil {
			return api.LifecycleResponse{}, withTunFailurePhase("server-bypass", "", "not-started", err)
		}
		if protectedReplacement && server != snapshotOpts.Server {
			return api.LifecycleResponse{}, withTunFailurePhase("server-bypass", "", "not-started", errors.New("preflight route does not match the replacement server"))
		}
	}
	if err := requireTunPlanMutationFreePreflight(preHandoffPlan); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	if err := m.requireTunAddressPreflightBeforeHandoff(ctx, preHandoffPlan, req.Handoff); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	preHandoffPreflightConfig, err := tunRuntimePreflightConfig(p, runtimeConfigPath, preHandoffPlan)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", err)
	}
	if err := preflightTunRuntimeConfig(ctx, xrayPath, preflightConfigPath, preHandoffPreflightConfig, coreIdentity); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-config-preflight", "", "not-started", err)
	}

	if !protectedReplacement {
		if err := m.preflightActiveReplacementSessionOwnership(ctx, preHandoffPlan.Snapshot, req.Handoff); err != nil {
			return api.LifecycleResponse{}, withTunFailurePhase("handoff", "", "not-started", err)
		}
	}

	var replacementLifecycle *privacyEnvelopeLifecycle
	replacementPrepared := false
	if protectedReplacement {
		replacementLifecycle, err = productionProtectedTunReplacementLifecycle(ctx, sessionStore, replacementSource, preHandoffPlan)
		if err != nil {
			return api.LifecycleResponse{}, withTunFailurePhase("privacy-envelope-replace", "", "not-started", err)
		}
		replacementPrepared = true
	} else if active && policy == api.HandoffReplacePodlaz {
		// Compatibility for an active legacy replacement that has no durable
		// protected source proof. This path never grants degraded cleanup
		// authority; it only preserves the already-existing protected behavior.
		candidate := &privacyEnvelopeLifecycle{
			store:    sessionStore,
			executor: netexecutor.PrivacyEnvelopeExecutor{},
		}
		state, exists, loadErr := candidate.store.Load()
		if loadErr != nil {
			return api.LifecycleResponse{}, withTunFailurePhase("privacy-envelope-replace", "", "not-started", loadErr)
		}
		if exists && state.Replacement != nil && state.Protection != nil {
			if err := candidate.PrepareReplacement(ctx, preHandoffPlan); err != nil {
				return api.LifecycleResponse{}, withTunFailurePhase("privacy-envelope-replace", "", "not-started", err)
			}
			replacementLifecycle = candidate
			replacementPrepared = true
		}
	}
	defer func() {
		if retErr == nil || !replacementPrepared || replacementLifecycle == nil {
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tunRollbackCleanupTimeout)
		defer cancel()
		if cleanupErr := replacementLifecycle.CleanupAfterFailedDataPlane(cleanupCtx); cleanupErr != nil {
			// Network rollback and exact privacy-barrier reconciliation are
			// separate convergence obligations. A failed latter step must
			// take precedence over an otherwise completed transaction.
			retErr = protectedReplacementCleanupError{cause: errors.Join(retErr, fmt.Errorf("restore previous protected Network Session: %w", cleanupErr))}
		}
	}()

	// Active sources use the existing controlled disconnect. A degraded source
	// has no live core to disconnect; after its envelope has been widened, the
	// exact persisted transaction is recovered below while the barrier remains
	// armed. prepareActivePodlazReplace is therefore intentionally a no-op for
	// the degraded manager state.
	if err := m.prepareActivePodlazReplace(ctx, req.Handoff); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("handoff", "", "not-started", err)
	}

	m.mu.Lock()
	if m.cmd != nil || m.state.Connection == "active" {
		m.mu.Unlock()
		return api.LifecycleResponse{}, withTunFailurePhase("handoff", "", "not-started", errConnectionAlreadyActive)
	}
	m.mu.Unlock()

	snapshot = m.collectTunResourceSnapshot(ctx, snapshotOpts)
	// The previously clean observation cannot authorize a recovery mutation
	// after ownership has changed in the meantime.
	if err := netexecutor.CheckDefaultDNSOwnershipSnapshot(snapshot.DNS, netsnapshot.DefaultTunName); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("dns-ownership-preflight", "", "not-started", err)
	}
	snapshot, err = m.autoRecoverTunOwnedState(ctx, snapshot, req.Handoff, snapshotOpts)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("recovery", "", "not-started", err)
	}
	snapshot, err = m.prepareTunCoexistence(ctx, snapshot, req.Handoff, snapshotOpts)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("handoff", "", "not-started", err)
	}
	allocationEvidence, err = m.collectTunAllocationEvidence(ctx, snapshot)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	plan, err := planner.PlanTunForSessionWithAllocationEvidence(p, snapshot, allocationEvidence, planner.TunOptions{})
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	plan = xrayOwnedTunPlan(plan)
	if protectedReplacement && plan.EgressMark == 0 && (tunRuntimeServerAddress(plan) != snapshotOpts.Server || plan.ServerBypass.Interface == plan.TunDevice.Name) {
		return api.LifecycleResponse{}, withTunFailurePhase("server-bypass", "", "not-started", errors.New("replacement server has no matching bootstrap route outside the tunnel"))
	}
	if err := requireTunPlanMutationFreePreflight(plan); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	if err := requireTunAddressPreflight(plan); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("preflight", "", "not-started", err)
	}
	corePlan, err := planTunCoreRuntime(p, runtimeConfigPath, plan)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", err)
	}
	runtimePreflightConfig, err := tunRuntimePreflightConfig(p, runtimeConfigPath, plan)
	if err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("core-preflight", "", "not-started", err)
	}

	executor := m.tunPlanExecutor()
	runner := fullTunnelTransactionRunner{
		runtimeDir: runtimeDir,
		profile:    p,
		plan:       plan,
		corePlan:   corePlan,
		executor:   executor,
		now:        time.Now,
		preflightCore: func(preflightCtx context.Context) error {
			// Fresh read-only observation before opening a transaction. The DNS
			// executor will fence again immediately before host-network apply.
			current := m.collectTunResourceSnapshot(preflightCtx, snapshotOpts)
			if err := netexecutor.CheckDefaultDNSOwnershipSnapshot(current.DNS, plan.DNS.TargetLink); err != nil {
				return err
			}
			return preflightTunRuntimeConfig(preflightCtx, xrayPath, preflightConfigPath, runtimePreflightConfig, coreIdentity)
		},
		startCore: func(context.Context) (fullTunnelCoreHandle, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.cmd != nil || m.state.Connection == "active" {
				return fullTunnelCoreHandle{}, errFullTunnelConnectionBecameActive
			}
			cmd, done, err := m.startXrayLocked(p, xrayPath, corePlan.RuntimeConfigPath, corePlan.XrayConfig, coreIdentity)
			if err != nil {
				return fullTunnelCoreHandle{}, err
			}
			pid := 0
			if cmd.Process != nil {
				pid = cmd.Process.Pid
			}
			return fullTunnelCoreHandle{cmd: cmd, done: done, pid: pid}, nil
		},
		stopCore: func(core fullTunnelCoreHandle) error {
			return m.stopStartedCoreForTransaction(core.cmd, core.done)
		},
		collectFailureDiagnostics:  m.collectTunFailureDiagnostics,
		finalizeFailureDiagnostics: m.finalizeTunFailureDiagnosticRollback,
		commitActiveState: func(store txstate.TransactionStore, transactionID string, core fullTunnelCoreHandle, active xrayState) error {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.cmd != core.cmd || m.done != core.done {
				return errFullTunnelCoreExitedBeforeCommit
			}
			if err := commitTunTransaction(store, transactionID); err != nil {
				return err
			}
			if replacementPrepared && replacementLifecycle != nil {
				if err := replacementLifecycle.store.CommitReplacement(); err != nil {
					return fmt.Errorf("commit protected Network Session replacement: %w", err)
				}
			}
			m.state = active
			return nil
		},
	}
	if err := m.configurePrivacyEnvelope(&runner); err != nil {
		return api.LifecycleResponse{}, withTunFailurePhase("privacy-envelope-preflight", "", "not-started", err)
	}
	activeState, err := runner.run(ctx)
	if err != nil {
		return api.LifecycleResponse{}, err
	}
	return lifecycleResponse(activeState), nil
}

func (m *XrayManager) disconnectTun(ctx context.Context, transactionID string) (api.LifecycleResponse, error) {
	return m.runTunCleanup(ctx, transactionID)
}

func tunRuntimePreflightConfig(p profile.Profile, runtimeConfigPath string, plan planner.TunPlan) ([]byte, error) {
	preflightPlan := plan
	preflightPlan.TunDevice.Name = xrayTunPreflightInterfaceName
	if preflightPlan.TunAddress.Interface != "" {
		preflightPlan.TunAddress.Interface = xrayTunPreflightInterfaceName
	}
	corePlan, err := planTunCoreRuntime(p, runtimeConfigPath, preflightPlan)
	if err != nil {
		return nil, err
	}
	return corePlan.XrayConfig, nil
}
