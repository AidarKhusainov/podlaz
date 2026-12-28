package tundiag

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestStoreFailedReplacementInvalidatesPreviousReport(t *testing.T) {
	store := Store{RuntimeDir: t.TempDir()}
	if _, err := store.Save(Report{
		Session: Session{State: "inactive"},
		Probes:  []ProbeResult{{ID: "previous", Status: ProbePass}},
	}); err != nil {
		t.Fatalf("save previous report: %v", err)
	}

	probes := make([]ProbeResult, 2000)
	for i := range probes {
		probes[i] = ProbeResult{
			ID:             "oversized-probe",
			Status:         ProbeFail,
			Classification: ClassInternalDiagnosticError,
			Error:          string(make([]byte, 4096)),
		}
	}
	if path, err := store.Save(Report{Probes: probes}); err == nil || path != "" {
		t.Fatalf("expected failed replacement with empty path, got path=%q err=%v", path, err)
	}

	if _, _, err := store.Load(); err == nil || !os.IsNotExist(err) {
		t.Fatalf("failed replacement left a loadable previous report: %v", err)
	}
}

func TestStoreDirectorySyncFailureInvalidatesRenamedReport(t *testing.T) {
	runtimeDir := t.TempDir()
	store := Store{RuntimeDir: runtimeDir}
	if _, err := store.Save(Report{Probes: []ProbeResult{{ID: "previous", Status: ProbePass}}}); err != nil {
		t.Fatalf("save previous report: %v", err)
	}

	failingStore := Store{
		RuntimeDir: runtimeDir,
		syncDirectory: func(string) error {
			return errors.New("injected directory sync failure")
		},
	}
	if path, err := failingStore.Save(Report{Probes: []ProbeResult{{ID: "replacement", Status: ProbePass}}}); err == nil || path != "" {
		t.Fatalf("expected directory sync failure with empty path, got path=%q err=%v", path, err)
	}
	if _, _, err := store.Load(); err == nil || !os.IsNotExist(err) {
		t.Fatalf("directory sync failure left a loadable report: %v", err)
	}
}

func TestRollbackFinalizerOnlyReplacesItsExactPendingReport(t *testing.T) {
	store := Store{RuntimeDir: t.TempDir()}
	report := Report{GeneratedAt: time.Now().UTC(), FailurePhase: "network-verify", RollbackStatus: "pending"}
	first, err := store.SavePending(report)
	if err != nil {
		t.Fatal(err)
	}
	// The contents and timestamp can be identical. They cannot identify a save.
	second, err := store.SavePending(report)
	if err != nil {
		t.Fatal(err)
	}
	if revision, err := store.FinalizeRollback(first, "failed"); err != nil || revision != nil {
		t.Fatalf("superseded pending report finalized: %v, %v", revision, err)
	}
	loaded, _, err := store.LoadCurrent(second)
	if err != nil || loaded.Historical || loaded.RollbackStatus != "pending" {
		t.Fatalf("newer pending report changed: %v %v", loaded, err)
	}
	store.syncDirectory = func(string) error { return errors.New("injected final sync failure") }
	if revision, err := store.FinalizeRollback(second, "completed"); err == nil || revision != nil {
		t.Fatalf("final write failure unreported: %v, %v", revision, err)
	}
	if _, _, err := store.Load(); !os.IsNotExist(err) {
		t.Fatalf("failed final write left a loadable report: %v", err)
	}
}
