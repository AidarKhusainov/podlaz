package daemon

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/AidarKhusainov/podlaz/internal/api"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
)

type networkSessionLifecycle struct {
	lifecycle       lifecycleService
	continuation    networkSessionContinuationStore
	terminalReasons *productTerminalReasonStore
	// Excludes the request-local "connecting" overlay. Sampled only under
	// the daemon's lifecycle operation lock.
	verifiedStatus func(context.Context) api.StatusResponse

	continuationMu    sync.Mutex
	explicitStop      bool
	restoreGeneration uint64
	restoreCancel     context.CancelFunc
}

func newNetworkSessionLifecycle(lifecycle lifecycleService, continuation networkSessionContinuationStore) *networkSessionLifecycle {
	return &networkSessionLifecycle{lifecycle: lifecycle, continuation: continuation}
}

func (l *networkSessionLifecycle) productTerminalReasonStore() productTerminalReasonStore {
	if l.terminalReasons != nil {
		return *l.terminalReasons
	}
	return newProductTerminalReasonStore(l.continuation.runtimeDir, l.continuation.readBootID)
}

func (l *networkSessionLifecycle) Connect(ctx context.Context, request api.ConnectRequest) (api.LifecycleResponse, error) {
	l.continuationMu.Lock()
	if l.explicitStop {
		l.continuationMu.Unlock()
		return api.LifecycleResponse{}, errLifecycleShuttingDown
	}
	previous, previousExists, err := l.continuation.LoadCurrent()
	if err != nil {
		l.continuationMu.Unlock()
		return api.LifecycleResponse{}, fmt.Errorf("load existing network session continuation before connect: %w", err)
	}
	if response, verified := l.verifiedSameNetworkSession(ctx, request, previous, previousExists); verified {
		l.continuationMu.Unlock()
		return response, nil
	}
	if err := l.continuation.Save(request); err != nil {
		l.continuationMu.Unlock()
		return api.LifecycleResponse{}, err
	}
	replacementAttempt := previousExists && api.NormalizeHandoffPolicy(request.Handoff) == api.HandoffReplacePodlaz
	l.continuationMu.Unlock()

	previous = networkSessionReplayRequest(previous)

	// The durable Network Session save above is the lifecycle epoch admission
	// point. Request-facing startup/shutdown gates and the operation coordinator
	// reject before reaching it, so an unadmitted request cannot erase the last
	// valid product outcome. Once admitted, the new epoch supersedes that outcome
	// before any underlying networking mutation starts.
	reasonStore := l.productTerminalReasonStore()
	if err := reasonStore.Supersede(); err != nil {
		restoreErr := l.restorePreviousContinuation(previous, previousExists)
		if restoreErr != nil {
			return api.LifecycleResponse{}, errors.Join(err, restoreErr)
		}
		return api.LifecycleResponse{}, err
	}

	response, connectErr := l.lifecycle.Connect(ctx, request)
	if connectErr == nil {
		return response, nil
	}
	if replacementAttempt {
		// The full-TUN runner may finish transaction rollback while the
		// protected barrier's separate exact reconciliation still fails.
		// A completed transaction alone does not prove safe restoration of
		// the previous generation or permit erasing replacement authority.
		var incomplete protectedReplacementCleanupError
		_, _, rollbackStatus := tunFailureLogFields(connectErr)
		if errors.As(connectErr, &incomplete) || rollbackStatus == "failed" {
			return response, protectedReplacementCleanupError{cause: connectErr}
		}
		state, exists, stateErr := l.continuation.stateStore().Load()
		if stateErr != nil || !exists {
			return response, protectedReplacementCleanupError{cause: errors.Join(connectErr, stateErr)}
		}
		// A "not-started" transaction result only proves that the new data
		// plane did not start. Protected replacement preparation may already
		// have widened the live/privacy composition before that phase. Never
		// erase transitional exact ownership from metadata alone.
		if state.Replacement != nil {
			previousProtection := state.Replacement.PreviousProtection
			if rollbackStatus != "not-started" || previousProtection == nil ||
				state.Protection == nil || !reflect.DeepEqual(*previousProtection, *state.Protection) {
				return response, protectedReplacementCleanupError{cause: connectErr}
			}
		} else if state.Protection != nil &&
			!networkSessionRequestsEquivalentIgnoringHandoff(state.Request, previous) {
			// A committed or otherwise changed protected generation is not
			// evidence that the old request can be safely reactivated.
			return response, protectedReplacementCleanupError{cause: connectErr}
		}
	}
	if restoreErr := l.restorePreviousContinuation(previous, previousExists); restoreErr != nil {
		return response, errors.Join(connectErr, restoreErr)
	}
	if replacementAttempt {
		// A failed live check before handoff releases the reservation above.
		// It cannot authorize starting a core behind an unverified barrier.
		var unverified unverifiedReplacementProtectionError
		if errors.As(connectErr, &unverified) {
			return response, connectErr
		}
		restored, restoreErr := l.restorePreviousDataPlane(ctx, previous)
		if restoreErr != nil {
			return response, protectedPreviousGenerationRestoreError{candidate: connectErr, restore: restoreErr}
		}
		connectErr = replacementCandidateError{cause: connectErr, restored: restored}
	}
	if reasonErr := l.publishTerminalConnectReason(ctx, request, connectErr, previousExists); reasonErr != nil {
		return response, errors.Join(connectErr, reasonErr)
	}
	return response, connectErr
}

// verifiedSameNetworkSession is the only idempotent connect shortcut. Exact
// durable intent and current verified live status are both necessary; a
// matching profile ID from an earlier CLI status is insufficient.
func (l *networkSessionLifecycle) verifiedSameNetworkSession(
	ctx context.Context, request, previous api.ConnectRequest, previousExists bool,
) (api.LifecycleResponse, bool) {
	if !previousExists || l.verifiedStatus == nil ||
		request.Mode != planner.ModeTun ||
		!networkSessionRequestsEquivalentIgnoringHandoff(previous, request) {
		return api.LifecycleResponse{}, false
	}

	store := l.continuation.stateStore()
	before, exists, err := store.Load()
	if err != nil || !exists || before.Intent != networkSessionIntentResume ||
		before.Replacement != nil || before.Protection == nil ||
		before.Protection.State != networkSessionProtectionArmed ||
		!networkSessionRequestsEquivalentIgnoringHandoff(before.Request, request) {
		return api.LifecycleResponse{}, false
	}

	status := l.verifiedStatus(ctx)
	if ctx.Err() != nil || status.Connection != "active" ||
		status.Mode != planner.ModeTun || status.ProfileID != request.Profile.ID ||
		status.ProfileName != request.Profile.Name ||
		status.ActiveTransactionID == "" ||
		status.TunHealth == nil || status.TunHealth.State != api.TunHealthVerified ||
		status.LifecyclePhase != "" || len(status.InspectionWarnings) != 0 {
		return api.LifecycleResponse{}, false
	}
	if status.StartupScan != nil &&
		(status.StartupScan.Status != api.StartupScanStatusClean ||
			len(status.StartupScan.Candidates) != 0 || len(status.StartupScan.Warnings) != 0) {
		return api.LifecycleResponse{}, false
	}
	for _, tx := range status.Transactions {
		if tx.RequiresCleanup {
			return api.LifecycleResponse{}, false
		}
	}
	after, exists, err := store.Load()
	if err != nil || !exists || !reflect.DeepEqual(before, after) {
		return api.LifecycleResponse{}, false
	}
	return api.LifecycleResponse{
		Connection:        status.Connection,
		Mode:              status.Mode,
		ProfileID:         status.ProfileID,
		ProfileName:       status.ProfileName,
		Proxy:             status.Proxy,
		TUN:               status.TUN,
		Routes:            status.Routes,
		DNS:               status.DNS,
		Firewall:          status.Firewall,
		RuntimeConfigPath: status.RuntimeConfigPath,
		Warnings:          append([]string(nil), status.Warnings...),
	}, true
}

// ReconcileProtectedTun is the unwrapped automatic-repair entry point used only
// after the lifecycle operation lock has admitted and already owns the automatic
// mutation token. It does not acquire lifecycle serialization itself.
//
// The method first rechecks the durable Network Session identity and protection
// authority, then turns the current request into a one-shot replace-podlaz
// transition. Connect persists the exact previous request/protection as
// replacement rollback authority before the inner lifecycle is allowed to
// mutate the data plane.
func (l *networkSessionLifecycle) ReconcileProtectedTun(ctx context.Context, expectedSessionID string) error {
	if l == nil || l.lifecycle == nil {
		return errors.New("protected TUN reconciliation requires a lifecycle service")
	}
	expectedSessionID = strings.TrimSpace(expectedSessionID)
	if expectedSessionID == "" {
		return errors.New("protected TUN reconciliation requires a Network Session identity")
	}

	l.continuationMu.Lock()
	if l.explicitStop {
		l.continuationMu.Unlock()
		return errLifecycleShuttingDown
	}
	state, exists, err := l.continuation.stateStore().Load()
	if err != nil {
		l.continuationMu.Unlock()
		return fmt.Errorf("load Network Session before protected TUN reconciliation: %w", err)
	}
	if !exists || state.SessionID != expectedSessionID {
		l.continuationMu.Unlock()
		return errors.New("protected TUN reconciliation was superseded by another Network Session")
	}
	if state.Intent != networkSessionIntentResume {
		l.continuationMu.Unlock()
		return fmt.Errorf("protected TUN reconciliation cancelled by intent %q", state.Intent)
	}
	if state.Request.Mode != planner.ModeTun || state.Protection == nil {
		l.continuationMu.Unlock()
		return errors.New("protected TUN reconciliation requires a protected TUN Network Session")
	}
	if state.Replacement != nil {
		l.continuationMu.Unlock()
		return errors.New("protected TUN reconciliation replacement is already in progress")
	}
	request := state.Request
	request.Handoff = api.HandoffReplacePodlaz
	l.continuationMu.Unlock()

	_, err = l.Connect(ctx, request)
	if err != nil {
		return fmt.Errorf("reconcile protected TUN Network Session: %w", err)
	}
	return nil
}

// A stale client status can supply replace-podlaz on a first connection. That
// one-shot hint cannot authorize another handoff on rollback or daemon restart.
// Saving it again would reserve a self-replacement and reconnecting could tear
// down the previous generation even when candidate preflight left it intact.
func networkSessionReplayRequest(request api.ConnectRequest) api.ConnectRequest {
	if api.NormalizeHandoffPolicy(request.Handoff) == api.HandoffReplacePodlaz {
		request.Handoff = api.HandoffBlock
	}
	return request
}

func (l *networkSessionLifecycle) restorePreviousContinuation(previous api.ConnectRequest, exists bool) error {
	l.continuationMu.Lock()
	defer l.continuationMu.Unlock()
	if l.explicitStop {
		return nil
	}
	if exists {
		stateStore := l.continuation.stateStore()
		state, stateExists, err := stateStore.Load()
		if err != nil {
			return fmt.Errorf("load network session before failed replacement restore: %w", err)
		}
		if stateExists && state.Replacement != nil {
			if err := stateStore.RestoreReplacement(); err != nil {
				return fmt.Errorf("restore previous network session transition after failed connect: %w", err)
			}
		}
		if err := l.continuation.Save(previous); err != nil {
			return fmt.Errorf("restore previous network session continuation after failed connect: %w", err)
		}
		return nil
	}
	if err := l.continuation.Remove(); err != nil {
		return fmt.Errorf("disarm failed network session continuation: %w", err)
	}
	return nil
}

// disarmForExplicitStop makes service-stop intent terminal for this daemon
// instance before waiting for admitted lifecycle mutations to drain. Once set,
// a connect admitted before the shutdown fence cannot save or restore reconnect
// intent after the stop has been declared. Exact transaction and Privacy
// Envelope cleanup authority remain durable until final teardown succeeds.
func (l *networkSessionLifecycle) disarmForExplicitStop() error {
	l.continuationMu.Lock()
	defer l.continuationMu.Unlock()
	l.explicitStop = true
	l.cancelPreviousDataPlaneRestoreLocked()
	if err := l.continuation.disarm(networkSessionIntentDisconnect); err != nil {
		return fmt.Errorf("disarm network session continuation for explicit stop: %w", err)
	}
	return nil
}

func (l *networkSessionLifecycle) Disconnect(ctx context.Context) (api.LifecycleResponse, error) {
	l.continuationMu.Lock()
	err := l.continuation.disarm(networkSessionIntentDisconnect)
	l.continuationMu.Unlock()
	if err != nil {
		return api.LifecycleResponse{}, fmt.Errorf("disarm network session continuation before disconnect: %w", err)
	}

	response, disconnectErr := l.lifecycle.Disconnect(ctx)
	if disconnectErr != nil {
		return response, disconnectErr
	}

	l.continuationMu.Lock()
	finalizeErr := l.continuation.finalize()
	l.continuationMu.Unlock()
	if finalizeErr != nil {
		return response, fmt.Errorf("finalize network session state after disconnect: %w", finalizeErr)
	}
	return response, nil
}

func (l *networkSessionLifecycle) DisconnectForRestart(ctx context.Context) (api.LifecycleResponse, error) {
	return l.lifecycle.Disconnect(ctx)
}

type restartDisconnectLifecycle interface {
	DisconnectForRestart(context.Context) (api.LifecycleResponse, error)
}

type networkSessionLiveTerminalConverger interface {
	convergeLiveTerminalDataPlane(context.Context) error
}

// convergeLiveTerminalDataPlane delegates only to the explicit live terminal
// capability of the wrapped lifecycle. It must never call ordinary Disconnect:
// production Disconnect wrappers also own Privacy Envelope removal and Network
// Session finalization, which must run only after exact durable recovery.
func (l *networkSessionLifecycle) convergeLiveTerminalDataPlane(ctx context.Context) error {
	if l == nil || l.lifecycle == nil {
		return errors.New("live terminal data-plane convergence requires a lifecycle service")
	}
	live, ok := l.lifecycle.(networkSessionLiveTerminalConverger)
	if !ok {
		return nil
	}
	return live.convergeLiveTerminalDataPlane(ctx)
}

type networkSessionStatusFunc func(context.Context) api.StatusResponse
type networkSessionRecoveryFunc func(context.Context, api.StatusResponse) api.RecoveryResponse
type networkSessionPrivacyReconcileStage func(context.Context, networkSessionStateStore) error
type networkSessionExactRecoveryStage func(context.Context, string) api.RecoveryResponse
type networkSessionTeardownRecoveryStage func(context.Context, networkSessionStateStore) error

func resumeNetworkSession(
	ctx context.Context,
	continuation networkSessionContinuationStore,
	lifecycle lifecycleService,
	status networkSessionStatusFunc,
	recover networkSessionRecoveryFunc,
) (bool, error) {
	return resumeNetworkSessionWithTerminalObservation(ctx, continuation, lifecycle, status, recover, nil)
}

func resumeNetworkSessionWithTerminalObservation(
	ctx context.Context,
	continuation networkSessionContinuationStore,
	lifecycle lifecycleService,
	status networkSessionStatusFunc,
	recover networkSessionRecoveryFunc,
	observeTerminal networkSessionTerminalObservationStage,
) (bool, error) {
	recoveryEpoch := uint64(0)
	fail := func(stage, outcome string, legacyMigration, transactionPresent bool, err error) (bool, error) {
		wrapped := newNetworkSessionResumeOutcomeError(stage, outcome, legacyMigration, transactionPresent, err)
		return false, persistNetworkSessionResumeFailure(continuation, recoveryEpoch, wrapped)
	}

	stateStore := continuation.stateStore()
	state, exists, err := stateStore.Load()
	if err != nil {
		return fail(api.NetworkSessionResumeStageStateLoad, api.NetworkSessionResumeOutcomeFailed, false, false, err)
	}

	legacyMigration := false
	if !exists {
		migrateLegacy := continuation.migrateLegacy
		if migrateLegacy == nil {
			migrateLegacy = migrateLegacyUpgradeContinuation
		}
		migrated, migrateErr := migrateLegacy(continuation.runtimeDir, continuation)
		if migrateErr != nil {
			return fail(api.NetworkSessionResumeStageLegacyMigration, api.NetworkSessionResumeOutcomeFailed, true, false, fmt.Errorf("migrate legacy package upgrade continuation: %w", migrateErr))
		}
		legacyMigration = migrated
		if migrated {
			state, exists, err = stateStore.Load()
			if err != nil {
				return fail(api.NetworkSessionResumeStageLegacyMigration, api.NetworkSessionResumeOutcomeFailed, true, false, err)
			}
			if !exists {
				return fail(api.NetworkSessionResumeStageLegacyMigration, api.NetworkSessionResumeOutcomeFailed, true, false, errors.New("legacy package upgrade migration did not persist continuation"))
			}
		}
	}
	if exists {
		recoveryEpoch = state.RecoveryEpoch
	}

	reconcilePrivacy := continuation.reconcilePrivacy
	if reconcilePrivacy == nil {
		reconcilePrivacy = reconcileProductionNetworkSessionProtection
	}
	recoverExact := continuation.recoverExact
	if recoverExact == nil {
		recoverExact = recoverExactNetworkSessionTransactions
	}
	continueTeardown := continuation.continueTeardown
	if continueTeardown == nil {
		continueTeardown = continuePersistedNetworkSessionTeardown
	}

	if !exists {
		exactRecovery := recoverExact(ctx, continuation.runtimeDir)
		if !networkSessionRecoveryConverged(exactRecovery) {
			return fail(api.NetworkSessionResumeStageExactRecovery, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, networkSessionRecoveryResponseHasTransaction(exactRecovery), errNetworkSessionRecoveryIncomplete)
		}
		if err := finalizeRetainedNetworkSessionReplayEvidence(continuation.runtimeDir, continuation.readBootID); err != nil {
			return false, fmt.Errorf("finalize retained Network Session replay evidence without session authority: %w", err)
		}
		return false, nil
	}

	switch state.Intent {
	case networkSessionIntentResume:
		if status == nil || recover == nil {
			return fail(api.NetworkSessionResumeStageGenericRecovery, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, errors.New("network session resume requires status and recovery functions"))
		}
		if err := reconcilePrivacy(ctx, stateStore); err != nil {
			return fail(api.NetworkSessionResumeStagePrivacyReconcile, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, fmt.Errorf("reconcile network session privacy protection: %w", err))
		}
		exactRecovery := recoverExact(ctx, continuation.runtimeDir)
		if !networkSessionRecoveryConverged(exactRecovery) {
			return fail(api.NetworkSessionResumeStageExactRecovery, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, networkSessionRecoveryResponseHasTransaction(exactRecovery), errNetworkSessionRecoveryIncomplete)
		}
		recovery := recover(ctx, status(ctx))
		if !networkSessionRecoveryConverged(recovery) {
			return fail(api.NetworkSessionResumeStageGenericRecovery, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, networkSessionRecoveryResponseHasTransaction(recovery), errNetworkSessionRecoveryIncomplete)
		}
		state, exists, err = stateStore.Load()
		if err != nil {
			return fail(api.NetworkSessionResumeStageStateLoad, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, fmt.Errorf("reload Network Session before startup replay: %w", err))
		}
		if !exists {
			return fail(api.NetworkSessionResumeStageConnectReplay, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, errors.New("Network Session authority disappeared before startup replay"))
		}
		if state.Intent != networkSessionIntentResume {
			return fail(api.NetworkSessionResumeStageConnectReplay, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, false, fmt.Errorf("Network Session startup replay cancelled by intent %q", state.Intent))
		}
		currentAttempt, currentAttemptExists, currentAttemptErr := currentNetworkSessionReplayAttempt(continuation, state)
		if currentAttemptErr != nil {
			return fail(api.NetworkSessionResumeStageStateLoad, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, fmt.Errorf("load Network Session replay evidence: %w", currentAttemptErr))
		}
		if currentAttemptExists {
			if currentAttempt.ReplayDisposition == networkSessionReplayDispositionTerminal {
				terminalized, terminalErr := terminalizeNetworkSessionReplay(ctx, continuation, stateStore, currentAttempt, exactRecovery, observeTerminal, continueTeardown)
				if terminalErr != nil {
					return fail(api.NetworkSessionResumeStageTerminalTeardown, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, currentAttempt.TransactionPresent, terminalErr)
				}
				if !terminalized {
					return fail(api.NetworkSessionResumeStageConnectReplay, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, currentAttempt.TransactionPresent, errors.New("terminal Network Session replay transition was superseded"))
				}
				return false, nil
			}
			if blocker := networkSessionReplayReadmissionBlocker(currentAttempt); blocker != nil {
				return false, blocker
			}
		}

		attemptState, attemptExists, beginErr := stateStore.BeginRecoveryAttempt()
		if beginErr != nil {
			return fail(api.NetworkSessionResumeStageStateLoad, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, fmt.Errorf("begin Network Session recovery epoch: %w", beginErr))
		}
		if !attemptExists {
			return fail(api.NetworkSessionResumeStageConnectReplay, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, errors.New("Network Session authority disappeared before recovery replay admission"))
		}
		recoveryEpoch = attemptState.RecoveryEpoch
		state = attemptState
		if state.Intent != networkSessionIntentResume {
			return fail(api.NetworkSessionResumeStageConnectReplay, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, false, fmt.Errorf("Network Session startup replay cancelled by intent %q", state.Intent))
		}
		if _, err := lifecycle.Connect(ctx, networkSessionReplayRequest(state.Request)); err != nil {
			replayErr := persistNetworkSessionReplayFailure(ctx, continuation, state, legacyMigration, fmt.Errorf("resume network session: %w", err))
			currentAttempt, currentAttemptExists, currentAttemptErr = currentNetworkSessionReplayAttempt(continuation, state)
			if currentAttemptErr != nil {
				return false, errors.Join(replayErr, fmt.Errorf("reload Network Session replay evidence after failed replay: %w", currentAttemptErr))
			}
			if !currentAttemptExists || currentAttempt.ReplayDisposition != networkSessionReplayDispositionTerminal {
				return false, replayErr
			}

			exactRecovery = recoverExact(ctx, continuation.runtimeDir)
			if !networkSessionRecoveryConverged(exactRecovery) {
				return fail(api.NetworkSessionResumeStageExactRecovery, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, networkSessionRecoveryResponseHasTransaction(exactRecovery), errNetworkSessionRecoveryIncomplete)
			}
			recovery = recover(ctx, status(ctx))
			if !networkSessionRecoveryConverged(recovery) {
				return fail(api.NetworkSessionResumeStageGenericRecovery, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, networkSessionRecoveryResponseHasTransaction(recovery), errNetworkSessionRecoveryIncomplete)
			}
			terminalized, terminalErr := terminalizeNetworkSessionReplay(ctx, continuation, stateStore, currentAttempt, exactRecovery, observeTerminal, continueTeardown)
			if terminalErr != nil {
				return fail(api.NetworkSessionResumeStageTerminalTeardown, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, currentAttempt.TransactionPresent, terminalErr)
			}
			if !terminalized {
				return false, replayErr
			}
			return false, nil
		}
		_ = newNetworkSessionResumeDiagnosticStore(continuation.runtimeDir, continuation.readBootID).Remove()
		return true, nil

	case networkSessionIntentDisconnect, networkSessionIntentTerminal:
		// Same-daemon recovery first uses live supervisor authority when available.
		// Restart recovery has no such authority and therefore skips this stage,
		// relying only on the exact durable transaction evidence below.
		if live, ok := lifecycle.(networkSessionLiveTerminalConverger); ok {
			if err := live.convergeLiveTerminalDataPlane(ctx); err != nil {
				return fail(api.NetworkSessionResumeStageTerminalTeardown, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, true, fmt.Errorf("continue live terminal data-plane teardown: %w", err))
			}
		}
		// Exact transaction recovery converges any durable residue left by a crash
		// or already-completed live teardown. Once that succeeds, continueTeardown
		// owns session protection removal, remaining-host verification, and Network
		// Session authority cleanup. Generic standalone recovery is deliberately
		// not interposed in this terminal path.
		exactRecovery := recoverExact(ctx, continuation.runtimeDir)
		if !networkSessionRecoveryConverged(exactRecovery) {
			return fail(api.NetworkSessionResumeStageExactRecovery, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, networkSessionRecoveryResponseHasTransaction(exactRecovery), errNetworkSessionRecoveryIncomplete)
		}
		if err := continueTeardown(ctx, stateStore); err != nil {
			return fail(api.NetworkSessionResumeStageTerminalTeardown, api.NetworkSessionResumeOutcomeIncomplete, legacyMigration, false, fmt.Errorf("continue persisted network session teardown: %w", err))
		}
		if err := finalizeNetworkSessionReplayEvidenceAfterTeardown(continuation, stateStore); err != nil {
			return false, fmt.Errorf("finalize terminal replay evidence after persisted teardown: %w", err)
		}
		return false, nil

	default:
		return fail(api.NetworkSessionResumeStageStateLoad, api.NetworkSessionResumeOutcomeFailed, legacyMigration, false, fmt.Errorf("unsupported network session intent %q", state.Intent))
	}
}

func networkSessionRecoveryConverged(response api.RecoveryResponse) bool {
	if len(response.Warnings) != 0 {
		return false
	}
	for _, result := range response.Results {
		if result.Status != "recovered" {
			return false
		}
	}
	return true
}
