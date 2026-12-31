package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func newStatusStore(c config) *statusStore {
	return &statusStore{root: c.OutputRoot, httpTimers: make(map[string]*time.Timer)}
}

func (s *statusStore) path(id string) string { return filepath.Join(s.root, id, "status.json") }
func (s *statusStore) read(id string) (taskStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readUnlocked(id)
}
func (s *statusStore) readUnlocked(id string) (taskStatus, error) {
	var out taskStatus
	data, err := os.ReadFile(s.path(id))
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("invalid status file: %w", err)
	}
	return out, nil
}
func (s *statusStore) write(v taskStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeUnlocked(v)
}
func (s *statusStore) writeUnlocked(v taskStatus) error {
	v.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	dir := filepath.Dir(s.path(v.RequestID))
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".status-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err = tmp.Chmod(0600); err == nil {
		_, err = tmp.Write(data)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	prev, _ := s.readUnlocked(v.RequestID)
	if err := os.Rename(name, s.path(v.RequestID)); err != nil {
		return err
	}
	s.transitions(prev, v)
	return nil
}

func (s *statusStore) create(v taskStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopping[v.RequestID] {
		return errConflict
	}
	dir := filepath.Join(s.root, v.RequestID)
	if err := os.Mkdir(dir, 0700); err != nil {
		if os.IsExist(err) {
			return errDuplicate
		}
		return err
	}
	for _, d := range []string{"inputs", "outputs", "work"} {
		if err := os.MkdirAll(filepath.Join(v.OutputDir, d), 0700); err != nil {
			os.RemoveAll(dir)
			return err
		}
	}
	if err := s.writeUnlocked(v); err != nil {
		os.RemoveAll(dir)
		return err
	}
	s.scheduleHTTPUnlocked(v.RequestID, retentionAge)
	return nil
}

func (s *statusStore) continueUnlocked(v taskStatus) (taskStatus, error) {
	if v.Status == "waiting_for_input" {
		if v.SessionID == "" {
			v.Status, v.Error, v.FinishedAt = "failed", "Codex session ID is missing", nowUTC()
			v.Question, v.Options, v.Phase = "", nil, ""
			return v, s.writeUnlocked(v)
		}
	} else {
		if v.SessionID == "" {
			return v, errSession
		}
		v.StartedAt = nowUTC()
	}
	v.Status = "running"
	v.FinishedAt, v.Error, v.Question, v.Options, v.Phase = "", "", "", nil, ""
	if err := s.writeUnlocked(v); err != nil {
		return taskStatus{}, err
	}
	s.scheduleHTTPUnlocked(v.RequestID, retentionAge)
	return v, nil
}

func (s *statusStore) updateSessionID(id, startedAt, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.readUnlocked(id)
	if err != nil {
		return err
	}
	if v.Status != "running" || v.StartedAt != startedAt {
		return nil
	}
	v.SessionID = sessionID
	return s.writeUnlocked(v)
}

func (s *statusStore) claimQueued(id, createdAt string) (taskStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, err := s.readUnlocked(id)
	if err != nil {
		return taskStatus{}, err
	}
	if v.Status != "queued" || createdAt != "" && v.CreatedAt != createdAt {
		return v, errors.New("request is not queued")
	}
	v.Status = "running"
	v.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.writeUnlocked(v); err != nil {
		return taskStatus{}, err
	}
	return v, nil
}

func (s *statusStore) terminateUnlocked(id string) (taskStatus, error) {
	v, err := s.readUnlocked(id)
	if err != nil {
		return taskStatus{}, err
	}
	if v.Transferring {
		return v, errConflict
	}
	if terminalStatus(v.Status) {
		return v, nil
	}

	v.setPending("failed")
	v.Status = "terminated"
	v.Error = "terminated by user"
	v.Question, v.Options, v.Phase = "", nil, ""
	v.FinishedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.writeUnlocked(v); err != nil {
		return taskStatus{}, err
	}
	return v, nil
}

func terminalStatus(status string) bool {
	return status == "succeeded" || status == "failed" || status == "terminated"
}

// Only the current timer may delete or reschedule a task. Stop alone cannot
// prevent an already fired callback from running after resume or ID reuse.
func (s *statusStore) scheduleHTTPUnlocked(id string, delay time.Duration) {
	if s.httpTimers == nil {
		return
	}
	if prev := s.httpTimers[id]; prev != nil {
		prev.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.httpTimers[id] != timer {
			return
		}
		delete(s.httpTimers, id)
		now := time.Now().UTC()
		result := s.cleanUnlocked(config{OutputRoot: s.root}, id, now, false)
		if seconds, retry := cleanupRescheduleDelay(result, now); retry {
			s.scheduleHTTPUnlocked(id, time.Duration(seconds)*time.Second)
		}
	})
	s.httpTimers[id] = timer
}

// removeTaskData keeps statusPath until every other task artifact is gone, so a
// failed cleanup can be retried with the same request ID.
func removeTaskData(taskDir, statusPath string, removeAll func(string) error) error {
	entries, err := os.ReadDir(taskDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		path := filepath.Join(taskDir, entry.Name())
		if filepath.Clean(path) == filepath.Clean(statusPath) {
			continue
		}
		if err := removeAll(path); err != nil {
			return err
		}
	}
	if err := os.Remove(statusPath); err != nil {
		return err
	}
	return os.Remove(taskDir)
}

func (s *statusStore) cleanup(c config, id string, now time.Time) cleanupResponse {
	return s.clean(c, id, now, false)
}

func (s *statusStore) clean(c config, id string, now time.Time, manual bool) cleanupResponse {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanUnlocked(c, id, now, manual)
}

func (s *statusStore) cleanUnlocked(c config, id string, now time.Time, manual bool) cleanupResponse {
	result := cleanupResponse{RequestID: id}
	v, err := s.readUnlocked(id)
	if errors.Is(err, os.ErrNotExist) {
		result.Status, result.Error = "not_found", "request not found"
		return result
	}
	if err != nil || v.RequestID != id {
		result.Status, result.Error = "failed", "invalid task status"
		return result
	}
	dir := filepath.Join(s.root, id, "workspace")
	if s.stopping[id] || v.Transferring || s.readers[id] > 0 ||
		v.Status == "running" || v.Status == "queued" || !manual && !terminalStatus(v.Status) {
		result.Status, result.Error = "deferred", "request is not terminal"
		return result
	}
	finishedAt, err := time.Parse(time.RFC3339Nano, v.FinishedAt)
	if !manual && err != nil {
		result.Status, result.Error = "not_due", "request has no valid completion time"
		return result
	}
	if !manual && finishedAt.Add(retentionAge).After(now) {
		result.Status, result.Error = "not_due", "retention period has not elapsed"
		result.retryAt = finishedAt.Add(retentionAge)
		return result
	}
	if filepath.Clean(v.OutputDir) != dir {
		result.Status, result.Error = "skipped", "request output directory is not dedicated"
		return result
	}
	if err := os.RemoveAll(filepath.Dir(codexHomeDir(c, id))); err != nil {
		log.Printf("event=skill2api_cleanup request_id=%s result=session_remove_failed error=%q", id, err)
		result.Status, result.Error = "failed", "remove private Codex session"
		return result
	}
	if err := removeTaskData(filepath.Join(s.root, id), s.path(id), os.RemoveAll); err != nil {
		log.Printf("event=skill2api_cleanup request_id=%s result=data_remove_failed error=%q", id, err)
		result.Status, result.Error = "failed", "remove task data"
		return result
	}
	if timer := s.httpTimers[id]; timer != nil {
		timer.Stop()
		delete(s.httpTimers, id)
	}
	log.Printf("event=skill2api_cleanup request_id=%s result=deleted", id)
	result.Status = "deleted"
	return result
}

func cleanupRescheduleDelay(result cleanupResponse, now time.Time) (int, bool) {
	if result.Status == "deferred" {
		return int(retentionAge.Seconds()), true
	}
	if result.Status != "not_due" || result.retryAt.IsZero() {
		return 0, false
	}
	delay := result.retryAt.Sub(now)
	if delay <= 0 {
		return 1, true
	}
	return int((delay + time.Second - 1) / time.Second), true
}
