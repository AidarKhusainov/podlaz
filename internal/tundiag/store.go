package tundiag

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	DiagnosticsDirName = "diagnostics"
	LastReportFileName = "tun-last.json"
	MaxReportBytes     = 256 * 1024
)

var diagnosticStoreMu sync.RWMutex

type Store struct {
	RuntimeDir    string
	Now           func() time.Time
	syncDirectory func(string) error
}

func (s Store) Path() string {
	runtimeDir := s.RuntimeDir
	if runtimeDir == "" {
		runtimeDir = "/run/podlaz"
	}
	return filepath.Join(runtimeDir, DiagnosticsDirName, LastReportFileName)
}

func (s Store) Save(report Report) (savedPath string, saveErr error) {
	diagnosticStoreMu.Lock()
	defer diagnosticStoreMu.Unlock()

	return s.saveLocked(report, nil)
}

// Revision identifies a particular atomic replacement without publishing a
// transaction identifier or relying on the wall clock for attempt identity.
type Revision struct {
	file os.FileInfo
}

func (s Store) SavePending(report Report) (*Revision, error) {
	diagnosticStoreMu.Lock()
	defer diagnosticStoreMu.Unlock()

	report.RollbackStatus = "pending"
	return s.saveRevisionLocked(report)
}

// FinalizeRollback returns no revision when another save already replaced
// this attempt. Compare and replace under the same lock as ordinary saves.
func (s Store) FinalizeRollback(pending *Revision, status string) (*Revision, error) {
	diagnosticStoreMu.Lock()
	defer diagnosticStoreMu.Unlock()

	if pending == nil {
		return nil, nil
	}
	report, _, err := s.loadLocked(pending)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if report.Historical || report.RollbackStatus != "pending" {
		return nil, nil
	}
	report.RollbackStatus = status
	return s.saveRevisionLocked(report)
}

func (s Store) saveRevisionLocked(report Report) (*Revision, error) {
	var revision Revision
	if _, err := s.saveLocked(report, &revision); err != nil {
		return nil, err
	}
	return &revision, nil
}

func (s Store) saveLocked(report Report, revision *Revision) (savedPath string, saveErr error) {
	path := s.Path()
	defer func() {
		if saveErr == nil {
			return
		}
		savedPath = ""
		if err := s.invalidate(path); err != nil {
			saveErr = errors.Join(saveErr, fmt.Errorf("invalidate public TUN diagnostic report %s: %w", path, err))
		}
	}()

	report.SchemaVersion = SchemaVersion
	if report.GeneratedAt.IsZero() {
		report.GeneratedAt = s.now()
	}
	report.ReportPath = path
	report = Finalize(report)
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode TUN diagnostic report: %w", err)
	}
	data = append(data, '\n')
	if len(data) > MaxReportBytes {
		return "", fmt.Errorf("TUN diagnostic report is %d bytes; limit is %d", len(data), MaxReportBytes)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("create diagnostic directory %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tun-last-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create diagnostic temp file: %w", err)
	}
	tmpPath := tmp.Name()
	removeTemp := true
	defer func() {
		if removeTemp {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("set diagnostic temp permissions: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write diagnostic temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync diagnostic temp file: %w", err)
	}
	if revision != nil {
		revision.file, err = tmp.Stat()
		if err != nil {
			_ = tmp.Close()
			return "", fmt.Errorf("identify saved diagnostic report: %w", err)
		}
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close diagnostic temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return "", fmt.Errorf("replace diagnostic report %s: %w", path, err)
	}
	removeTemp = false
	if err := s.syncDirectoryPath(dir); err != nil {
		return "", fmt.Errorf("sync diagnostic directory %s: %w", dir, err)
	}
	return path, nil
}

func (s Store) Load() (Report, string, error) {
	return s.LoadCurrent(nil)
}

// LoadCurrent treats any unconfirmed report as historical, including after
// daemon restart when the in-memory revision is no longer available.
func (s Store) LoadCurrent(current *Revision) (Report, string, error) {
	diagnosticStoreMu.RLock()
	defer diagnosticStoreMu.RUnlock()
	return s.loadLocked(current)
}

func (s Store) loadLocked(current *Revision) (Report, string, error) {
	path := s.Path()
	file, err := os.Open(path)
	if err != nil {
		return Report{}, path, err
	}
	defer file.Close()
	limited := io.LimitReader(file, MaxReportBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return Report{}, path, fmt.Errorf("read TUN diagnostic report: %w", err)
	}
	if len(data) > MaxReportBytes {
		return Report{}, path, fmt.Errorf("TUN diagnostic report exceeds %d bytes", MaxReportBytes)
	}
	var report Report
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		return Report{}, path, fmt.Errorf("decode TUN diagnostic report: %w", err)
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return Report{}, path, err
	}
	if report.SchemaVersion != SchemaVersion {
		return Report{}, path, fmt.Errorf("unsupported TUN diagnostic schema_version %d", report.SchemaVersion)
	}
	report.ReportPath = path
	report.Historical = true
	if current != nil && current.file != nil {
		info, err := file.Stat()
		if err != nil {
			return Report{}, path, fmt.Errorf("identify TUN diagnostic report: %w", err)
		}
		report.Historical = !os.SameFile(info, current.file) || info.Size() != current.file.Size() || !info.ModTime().Equal(current.file.ModTime())
	}
	return Finalize(report), path, nil
}

func (s Store) invalidate(path string) error {
	err := os.Remove(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := s.syncDirectoryPath(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync directory after report removal: %w", err)
	}
	return nil
}

func (s Store) syncDirectoryPath(path string) error {
	if s.syncDirectory != nil {
		return s.syncDirectory(path)
	}
	return syncDirectory(path)
}

func (s Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); errors.Is(err, io.EOF) {
		return nil
	} else if err != nil {
		return fmt.Errorf("decode trailing TUN diagnostic data: %w", err)
	}
	return errors.New("TUN diagnostic report contains trailing JSON data")
}
