package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/AidarKhusainov/podlaz/internal/api"
	netexecutor "github.com/AidarKhusainov/podlaz/internal/network/executor"
	"github.com/AidarKhusainov/podlaz/internal/network/planner"
)

type lifecycleService interface {
	Connect(context.Context, api.ConnectRequest) (api.LifecycleResponse, error)
	Disconnect(context.Context) (api.LifecycleResponse, error)
}

func registerLifecycleHandlers(mux *http.ServeMux, lifecycle lifecycleService, authorizers ...Authorizer) {
	authorizer := Authorizer(AllowAuthorizer{})
	if len(authorizers) > 0 && authorizers[0] != nil {
		authorizer = authorizers[0]
	}
	mux.HandleFunc(api.ConnectPath, func(w http.ResponseWriter, r *http.Request) {
		log.Printf("podlazd: connect request method=%s path=%s", r.Method, r.URL.Path)
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req api.ConnectRequest
		if err := decodeJSONBody(r, &req); err != nil {
			writeDaemonAPIHTTPError(w, daemonAPIBadRequest(err))
			return
		}
		if err := api.ValidateConnectRequest(req); err != nil {
			writeDaemonAPIHTTPError(w, daemonAPIBadRequest(err))
			return
		}
		action, err := connectAuthorizationAction(req.Mode)
		if err != nil {
			writeDaemonAPIHTTPError(w, daemonAPIBadRequest(err))
			return
		}
		if err := authorizeHTTPRequest(r, authorizer, action); err != nil {
			writeAuthorizationHTTPError(w, err)
			return
		}
		response, err := lifecycle.Connect(r.Context(), req)
		if err != nil {
			logConnectFailure(req, err)
			writeDaemonAPIHTTPError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
		log.Printf("podlazd: connect request handled")
	})
	mux.HandleFunc(api.DisconnectPath, func(w http.ResponseWriter, r *http.Request) {
		log.Printf("podlazd: disconnect request method=%s path=%s", r.Method, r.URL.Path)
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := authorizeHTTPRequest(r, authorizer, ActionDisconnect); err != nil {
			writeAuthorizationHTTPError(w, err)
			return
		}
		response, err := lifecycle.Disconnect(r.Context())
		if err != nil {
			writeDaemonAPIHTTPError(w, err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(response)
		log.Printf("podlazd: disconnect request handled")
	})
}

func logConnectFailure(req api.ConnectRequest, err error) {
	// A restore can itself fail verification. Looking up individual fields on
	// the joined error can mix two attempts in a single apparent failure.
	candidate := err
	restoreOutcome := "none"
	var restoreErr error
	var failed protectedPreviousGenerationRestoreError
	var replaced replacementCandidateError
	var blocked protectedReplacementCleanupError
	switch {
	case errors.As(err, &failed):
		candidate, restoreErr = failed.candidate, failed.restore
		restoreOutcome = "failed"
	case errors.As(err, &replaced):
		restoreOutcome = "stopped"
		if replaced.restored {
			restoreOutcome = "completed"
		}
	case errors.As(err, &blocked):
		restoreOutcome = "blocked"
	}

	var fields strings.Builder
	fmt.Fprintf(&fields, "podlazd: connect request failed mode=%s", safeLogField(req.Mode))
	restoreReport := tunFailureDiagnosticStatus(restoreErr)
	writeConnectFailureFields(&fields, "", candidate, restoreReport == "saved" || restoreReport == "write-failed")
	fmt.Fprintf(&fields, " previous_restore=%s", restoreOutcome)
	if restoreErr != nil {
		writeConnectFailureFields(&fields, "restore_", restoreErr, false)
	}
	log.Print(fields.String())
}

func writeConnectFailureFields(fields *strings.Builder, prefix string, err error, reportReplaced bool) {
	write := func(name, value string) {
		fmt.Fprintf(fields, " %s%s=%s", prefix, name, safeLogField(value))
	}
	phase, transactionID, rollbackStatus := tunFailureLogFields(err)
	classification := "error"
	var dnsOwnership *netexecutor.DefaultDNSOwnershipError
	switch {
	case errors.As(err, &dnsOwnership) && dnsOwnership.Unknown:
		classification = "dns-ownership-unavailable"
	case errors.As(err, &dnsOwnership):
		classification = "foreign-default-dns-conflict"
	case isRuntimeUnavailableError(err):
		classification = "runtime-unavailable"
	case isTunHandoffBlocker(err):
		classification = "handoff-blocked"
	case isTunStalePodlazStateBlocker(err):
		classification = "stale-podlaz-state"
	case isTunVerificationError(err):
		classification = "verification-failed"
	}
	tunPrimaryClassification, tunReportLocation := tunFailureDiagnosticLogFields(err)
	reportStatus := tunFailureDiagnosticStatus(err)
	if reportReplaced && reportStatus == "saved" {
		reportStatus, tunReportLocation = "superseded", ""
	}
	write("phase", phase)
	write("transaction_id", transactionID)
	write("rollback_status", rollbackStatus)
	write("classification", classification)
	write("tun_primary_classification", tunPrimaryClassification)
	write("tun_report_location", tunReportLocation)
	write("tun_report_status", reportStatus)

	var outer tunFailurePhaseError
	var pass, elapsed string
	if errors.As(err, &outer) {
		switch outer.phase {
		case "connectivity-verify":
			pass = "initial"
		case "privacy-connectivity-verify":
			pass = "protected"
		}
	}
	cause, duration, measured := tunScopedQueryFailureEvidence(err)
	if measured {
		elapsed = strconv.FormatInt(duration.Milliseconds(), 10)
	}
	write("connectivity_pass", pass)
	write("dns_query_cause", cause)
	write("dns_query_elapsed_ms", elapsed)
}

func safeLogField(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "unknown"
	}
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return "unknown"
	}
	return out
}

func connectAuthorizationAction(mode string) (AuthorizationAction, error) {
	switch strings.TrimSpace(mode) {
	case "":
		return "", errors.New("missing mode field")
	case planner.ModeProxyOnly:
		return ActionConnectProxyOnly, nil
	case planner.ModeTun:
		return ActionConnectTun, nil
	default:
		return "", fmt.Errorf("unsupported connect mode %q", mode)
	}
}

func decodeJSONBody(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON request body: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("invalid JSON request body: trailing data")
	}
	return nil
}

func activeConnectionError() error {
	return errConnectionAlreadyActive
}
