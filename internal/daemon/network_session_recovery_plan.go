package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/AidarKhusainov/podlaz/internal/api"
	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
)

type networkSessionAuthoritySnapshot struct {
	state             *networkSessionState // Current schema only. Never projected to the public API.
	intent            networkSessionIntent
	protectionPresent bool
	legacyMigration   bool
	recoveryEpoch     uint64
}

func inspectNetworkSessionRecoveryPlan(
	continuation networkSessionContinuationStore,
	gate *networkSessionStartupMutationGate,
) (*api.NetworkSessionRecoveryState, error) {
	if gate == nil {
		return nil, nil
	}

	authority, exists, err := inspectCurrentBootNetworkSessionAuthority(continuation)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, nil
	}
	blocked := gate.Blocked()
	if !blocked && authority.intent == networkSessionIntentResume {
		// A healthy active/resumable session with an open startup gate is not
		// recovery work. Terminal intent is different: it remains cleanup work
		// until exact teardown has converged, even when the gate is already open.
		return nil, nil
	}
	startupGate := api.NetworkSessionStartupGateOpen
	if blocked {
		startupGate = api.NetworkSessionStartupGateBlocked
	}

	plan := &api.NetworkSessionRecoveryState{
		Authority:         api.NetworkSessionRecoveryAuthorityPresent,
		Intent:            string(authority.intent),
		StartupGate:       startupGate,
		LastResumeOutcome: api.NetworkSessionResumeOutcomeNotAttempted,
		LegacyMigration:   authority.legacyMigration,
		CleanupAuthority:  api.NetworkSessionCleanupAuthorityNone,
	}
	if authority.protectionPresent {
		plan.CleanupAuthority = api.NetworkSessionCleanupAuthoritySessionProtection
	}

	if diagnostic, diagnosticExists, diagnosticErr := newNetworkSessionResumeDiagnosticStore(continuation.runtimeDir, continuation.readBootID).Load(); diagnosticErr != nil {
		return nil, diagnosticErr
	} else if diagnosticExists && diagnostic.RecoveryEpoch == authority.recoveryEpoch {
		plan.ResumeStage = diagnostic.ResumeStage
		plan.LastResumeOutcome = diagnostic.LastResumeOutcome
		plan.LastTUNFailurePhase = diagnostic.TUNFailurePhase
		plan.ReplayDisposition = diagnostic.ReplayDisposition
		plan.NetworkApplySubphase = diagnostic.NetworkApplySubphase
		plan.RollbackStatus = diagnostic.RollbackStatus
		plan.TransactionPresent = diagnostic.TransactionPresent
		plan.LegacyMigration = plan.LegacyMigration || diagnostic.LegacyMigration
	}

	plan.NextAction = networkSessionRecoveryAction(plan.Intent, plan.ReplayDisposition)
	if err := api.ValidateNetworkSessionRecoveryState(*plan); err != nil {
		return nil, fmt.Errorf("validate network session recovery plan: %w", err)
	}
	return plan, nil
}

// inspectCurrentBootNetworkSessionAuthority is intentionally mutation-free. In
// particular it must not call networkSessionStateStore.Load because that method
// is allowed to migrate legacy records and discard previous-boot state as part
// of normal startup convergence.
func inspectCurrentBootNetworkSessionAuthority(continuation networkSessionContinuationStore) (networkSessionAuthoritySnapshot, bool, error) {
	file, err := os.Open(continuation.path())
	if errors.Is(err, os.ErrNotExist) {
		return networkSessionAuthoritySnapshot{}, false, nil
	}
	if err != nil {
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("open network session authority: %w", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("stat network session authority: %w", err)
	}
	if info.Mode().Perm() != 0o600 {
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("network session authority permissions are %o, want 600", info.Mode().Perm())
	}
	if info.Size() > maxNetworkSessionStateBytes {
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("network session authority exceeds %d bytes", maxNetworkSessionStateBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxNetworkSessionStateBytes+1))
	if err != nil {
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("read network session authority: %w", err)
	}
	if len(data) > maxNetworkSessionStateBytes {
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("network session authority exceeds %d bytes", maxNetworkSessionStateBytes)
	}

	var header struct {
		SchemaVersion string `json:"schema_version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("decode network session authority header: %w", err)
	}
	bootID, err := continuation.currentBootID()
	if err != nil {
		return networkSessionAuthoritySnapshot{}, false, err
	}

	switch header.SchemaVersion {
	case networkSessionStateSchemaVersion:
		var state networkSessionState
		if err := json.Unmarshal(data, &state); err != nil {
			return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("decode network session state for recovery inspection: %w", err)
		}
		if err := validateNetworkSessionState(state); err != nil {
			return networkSessionAuthoritySnapshot{}, false, err
		}
		if strings.TrimSpace(state.BootID) != bootID {
			return networkSessionAuthoritySnapshot{}, false, nil
		}
		return networkSessionAuthoritySnapshot{
			state:             &state,
			intent:            state.Intent,
			protectionPresent: state.Protection != nil,
			recoveryEpoch:     state.RecoveryEpoch,
		}, true, nil

	case networkSessionContinuationSchemaVersion:
		var record networkSessionContinuation
		if err := json.Unmarshal(data, &record); err != nil {
			return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("decode legacy network session continuation for recovery inspection: %w", err)
		}
		if err := validateNetworkSessionContinuation(record); err != nil {
			return networkSessionAuthoritySnapshot{}, false, err
		}
		if strings.TrimSpace(record.BootID) != bootID {
			return networkSessionAuthoritySnapshot{}, false, nil
		}
		return networkSessionAuthoritySnapshot{
			intent:          networkSessionIntentResume,
			legacyMigration: true,
		}, true, nil

	default:
		return networkSessionAuthoritySnapshot{}, false, fmt.Errorf("unsupported network session authority schema %q", header.SchemaVersion)
	}
}

func successfulNetworkSessionRecoveryState(plan *api.NetworkSessionRecoveryState) *api.NetworkSessionRecoveryState {
	if plan == nil {
		return nil
	}
	out := api.CloneNetworkSessionRecoveryState(plan)
	out.StartupGate = api.NetworkSessionStartupGateOpen
	out.LastResumeOutcome = api.NetworkSessionResumeOutcomeSucceeded
	out.ResumeStage = ""
	out.LastTUNFailurePhase = ""
	out.ReplayDisposition = ""
	out.NetworkApplySubphase = ""
	out.RollbackStatus = ""
	out.TransactionPresent = false
	out.NextAction = api.NetworkSessionRecoveryActionNone
	return out
}

func failedNetworkSessionRecoveryState(plan *api.NetworkSessionRecoveryState, resumeErr error) *api.NetworkSessionRecoveryState {
	if plan == nil {
		return nil
	}
	out := api.CloneNetworkSessionRecoveryState(plan)
	out.StartupGate = api.NetworkSessionStartupGateBlocked
	if failure, ok := networkSessionResumeFailure(resumeErr); ok {
		out.ResumeStage = failure.ResumeStage
		out.LastResumeOutcome = failure.LastResumeOutcome
		out.LastTUNFailurePhase = failure.TUNFailurePhase
		out.RollbackStatus = failure.RollbackStatus
		out.TransactionPresent = failure.TransactionPresent
		out.LegacyMigration = out.LegacyMigration || failure.LegacyMigration
		if failure.ResumeStage == api.NetworkSessionResumeStageConnectReplay {
			out.ReplayDisposition = ""
			out.NetworkApplySubphase = ""
			if disposition, subphase, projected := networkSessionReplayProjection(resumeErr); projected {
				out.ReplayDisposition = string(disposition)
				out.NetworkApplySubphase = subphase
			} else {
				// Non-replay orchestration failures may still enter the connect-replay
				// stage without having passed through the authoritative replay
				// persistence boundary. Preserve their existing conservative fallback.
				disposition, _ := classifyNetworkSessionReplayFailure(context.Background(), resumeErr)
				out.ReplayDisposition = string(disposition)
				if failure.TUNFailurePhase == "network-apply" {
					out.NetworkApplySubphase = netexecutor.ApplyFailureSubphase(resumeErr)
				}
			}
		} else {
			out.ReplayDisposition = ""
			out.NetworkApplySubphase = ""
		}
	} else {
		out.LastResumeOutcome = api.NetworkSessionResumeOutcomeFailed
		out.ReplayDisposition = ""
		out.NetworkApplySubphase = ""
	}
	out.NextAction = networkSessionRecoveryAction(out.Intent, out.ReplayDisposition)
	return out
}

func networkSessionRecoveryAction(intent, replayDisposition string) string {
	switch networkSessionIntent(intent) {
	case networkSessionIntentDisconnect, networkSessionIntentTerminal:
		return api.NetworkSessionRecoveryActionContinueTeardown
	case networkSessionIntentResume:
		return networkSessionResumeRecoveryAction(replayDisposition)
	default:
		return api.NetworkSessionRecoveryActionManualDiagnosis
	}
}

func networkSessionResumeRecoveryAction(replayDisposition string) string {
	switch replayDisposition {
	case api.NetworkSessionReplayDispositionTerminal:
		return api.NetworkSessionRecoveryActionContinueTeardown
	case api.NetworkSessionReplayDispositionIncomplete:
		return api.NetworkSessionRecoveryActionManualDiagnosis
	case api.NetworkSessionReplayDispositionRetryable, api.NetworkSessionReplayDispositionInterrupted, "":
		return api.NetworkSessionRecoveryActionRetryResume
	default:
		return api.NetworkSessionRecoveryActionManualDiagnosis
	}
}
