package deepreview

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type runLockRecord struct {
	RunID        string `json:"run_id"`
	PID          int    `json:"pid"`
	Repo         string `json:"repo"`
	SourceBranch string `json:"source_branch"`
	CreatedAt    string `json:"created_at"`
}

func (o *Orchestrator) runLockFilePath() string {
	return filepath.Join(
		append(
			[]string{o.workspaceRoot, "locks"},
			append(o.repoIdentity.NamespaceSegments(), FilesystemSafeKey(o.config.SourceBranch)+".lock")...,
		)...,
	)
}
func flockWithRetry(fd int, how int) error {
	for {
		err := syscall.Flock(fd, how)
		if err == nil || !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
func writeRunLockAtomically(lockPath string, data []byte) (os.FileInfo, error) {
	dir := filepath.Dir(lockPath)
	tmp, err := os.CreateTemp(dir, ".run-lock-*.tmp")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	defer func() {
		_ = os.Remove(tmpPath)
	}()
	if err := tmp.Chmod(privateFileMode); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Link(tmpPath, lockPath); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENOSYS) {
			return writeRunLockExclusiveFallback(lockPath, data)
		}
		return nil, err
	}
	return os.Stat(lockPath)
}
func writeRunLockExclusiveFallback(lockPath string, data []byte) (os.FileInfo, error) {
	file, err := openPrivateFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return nil, err
	}
	removeOnFailure := true
	defer func() {
		if removeOnFailure {
			_ = os.Remove(lockPath)
		}
	}()
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	info, err := os.Stat(lockPath)
	if err != nil {
		return nil, err
	}
	removeOnFailure = false
	return info, nil
}
func (o *Orchestrator) acquireRunLock() error {
	lockPath := o.runLockFilePath()
	if err := mkdirPrivate(filepath.Dir(lockPath)); err != nil {
		return err
	}
	guard, err := openPrivateFile(lockPath+".guard", os.O_CREATE|os.O_RDWR)
	if err != nil {
		return err
	}
	defer guard.Close()
	if err := flockWithRetry(int(guard.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() {
		_ = flockWithRetry(int(guard.Fd()), syscall.LOCK_UN)
	}()

	record := runLockRecord{
		RunID:        o.config.RunID,
		PID:          os.Getpid(),
		Repo:         o.repoIdentity.Slug(),
		SourceBranch: o.config.SourceBranch,
		CreatedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	payload, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	data := append(payload, '\n')

	if info, err := writeRunLockAtomically(lockPath, data); err == nil {
		o.runLockPath = lockPath
		o.runLockInfo = info
		return nil
	} else if !os.IsExist(err) {
		return err
	}

	existingPayload, readErr := os.ReadFile(lockPath)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	if lockLooksStale(lockPath, existingPayload) {
		_ = os.Remove(lockPath)
		if info, err := writeRunLockAtomically(lockPath, data); err == nil {
			o.runLockPath = lockPath
			o.runLockInfo = info
			return nil
		} else if !os.IsExist(err) {
			return err
		}
	}

	return NewDeepReviewError(
		"another deepreview run is active for repo `%s` on source branch `%s`; wait for it to finish before starting another run",
		o.repoIdentity.Slug(),
		o.config.SourceBranch,
	)
}
func (o *Orchestrator) releaseRunLock() {
	lockPath := strings.TrimSpace(o.runLockPath)
	if lockPath == "" {
		return
	}
	lockInfo := o.runLockInfo
	o.runLockPath = ""
	o.runLockInfo = nil

	guard, err := openPrivateFile(lockPath+".guard", os.O_CREATE|os.O_RDWR)
	if err == nil {
		defer guard.Close()
		if flockWithRetry(int(guard.Fd()), syscall.LOCK_EX) == nil {
			defer func() {
				_ = flockWithRetry(int(guard.Fd()), syscall.LOCK_UN)
			}()
		}
	}

	currentInfo, err := os.Stat(lockPath)
	if err != nil {
		return
	}
	if lockInfo != nil && !os.SameFile(lockInfo, currentInfo) {
		return
	}
	payload, err := os.ReadFile(lockPath)
	if err != nil {
		return
	}
	var record runLockRecord
	if err := json.Unmarshal(payload, &record); err != nil {
		return
	}
	if strings.TrimSpace(record.RunID) == "" || record.RunID != o.config.RunID {
		return
	}
	if err := os.Remove(lockPath); err != nil && !os.IsNotExist(err) {
		// best-effort cleanup
	}
}
func lockLooksStale(lockPath string, payload []byte) bool {
	if len(bytes.TrimSpace(payload)) == 0 {
		return true
	}
	var record runLockRecord
	if json.Unmarshal(payload, &record) == nil && record.PID > 0 {
		return !isPIDAlive(record.PID)
	}

	info, err := os.Stat(lockPath)
	if err != nil {
		return true
	}
	return time.Since(info.ModTime()) > 12*time.Hour
}

// inspectRunLock checks a repo+branch run lock without creating directories or
// files, so non-mutating commands like doctor can report lock health safely.
func inspectRunLock(lockPath string) (active bool, stale bool, record runLockRecord, err error) {
	payload, readErr := os.ReadFile(lockPath)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return false, false, runLockRecord{}, nil
		}
		return false, false, runLockRecord{}, readErr
	}
	_ = json.Unmarshal(payload, &record)
	if lockLooksStale(lockPath, payload) {
		return false, true, record, nil
	}
	return true, false, record, nil
}
func isPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = process.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrProcessDone) {
		return false
	}
	if errno, ok := err.(syscall.Errno); ok && errno == syscall.ESRCH {
		return false
	}
	return true
}
