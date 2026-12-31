package main

import (
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type service struct {
	store   *statusStore
	manager *taskManager
	c       config
}

type taskMessage struct {
	ID    int    `json:"id"`
	State string `json:"state"`
	Text  string `json:"text,omitempty"`
}

var errConflict = errors.New("task is busy or cannot perform this operation")
var errSession = errors.New("session unavailable, use start with restart=true to reuse the workspace")
var errDuplicate = errors.New("request_id already exists")

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (m *taskManager) active(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cancels[id] != nil
}

// submit reserves the canonical ID before starting any I/O or execution.
func (s *service) submit(req generateRequest, httpTask, auto bool, files []remoteFile) (taskStatus, error) {
	var v taskStatus
	if httpTask {
		req.OutputDir = filepath.Join(req.RequestID, "workspace")
	}
	if err := validateRequest(req, s.c); err != nil {
		return v, err
	}
	names, err := skillNames(s.c, req.SkillName)
	if err != nil {
		return v, err
	}
	req.SkillName = strings.Join(names, ",")
	req.OutputDir, err = resolveOutputDir(req.OutputDir, s.c.OutputRoot)
	if err != nil {
		return v, err
	}
	v = taskStatus{RequestID: req.RequestID, Status: "queued", CreatedAt: nowUTC(), SkillName: req.SkillName, Model: req.Model, OutputDir: req.OutputDir, HTTP: httpTask}
	if httpTask {
		if s.c.byok != nil {
			if req.Environment["OPENAI_API_KEY"] == "" {
				return taskStatus{}, errors.New("missing model API key")
			}
			v.KeyTag = s.c.keyTag(req.RequestID, req.Environment["OPENAI_API_KEY"])
		}
		v.Prompt = req.Prompt
		v.Status = "created"
		if len(files) > 0 {
			v.Transferring = true
		} else if auto {
			v.Status = "queued"
		}
	}
	if s.manager.active(v.RequestID) {
		return v, errConflict
	}
	if err = s.store.create(v, req.Force); err != nil {
		return v, err
	}
	req.createdAt = v.CreatedAt
	if !httpTask {
		go scheduleCleanup(s.c, v.RequestID)
	}
	if v.Transferring {
		if !auto {
			req.Environment = nil
		}
		s.fetch(v, files, auto, req.Environment)
	} else if v.Status == "queued" {
		go execute(s.store, s.manager, s.c, req)
	}
	return v, nil
}

func (s *service) start(id string, restart bool, instruction string, env map[string]string) (taskStatus, error) {
	st := s.store
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.readUnlocked(id)
	if err != nil {
		return v, err
	}
	if st.stopping[id] || !v.HTTP || v.Transferring || s.manager.active(id) || !(v.Status == "created" || restart && (terminalStatus(v.Status) || v.Status == "interrupted")) {
		return v, errConflict
	}
	if strings.TrimSpace(instruction) != "" {
		v.enqueue(instruction)
	}
	return s.queueUnlocked(v, env)
}

func (s *service) queueUnlocked(v taskStatus, env map[string]string) (taskStatus, error) {
	st := s.store
	id := v.RequestID
	v.StartedAt = ""
	v.Status, v.Error, v.FinishedAt, v.SessionID = "queued", "", "", ""
	if err := st.writeUnlocked(v); err != nil {
		return v, err
	}
	go execute(st, s.manager, s.c, generateRequest{createdAt: v.CreatedAt, Environment: env, RequestID: id, SkillName: v.SkillName, Prompt: v.Prompt, Model: v.Model, OutputDir: v.OutputDir})
	return v, nil
}

func (v *taskStatus) enqueue(text string) {
	v.Messages = append(v.Messages, taskMessage{ID: len(v.Messages) + 1, State: "pending", Text: text})
}

func (s *service) message(id, text string) (taskStatus, error) {
	st := s.store
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.readUnlocked(id)
	if err != nil {
		return v, err
	}
	if strings.TrimSpace(text) == "" {
		return v, errors.New("instruction required")
	}
	if !v.HTTP || !(v.Status == "created" || v.Status == "queued" || v.Status == "running") {
		return v, errConflict
	}
	v.enqueue(text)
	return v, st.writeUnlocked(v)
}

func (s *service) resume(req resumeRequest) (taskStatus, error) {
	var v taskStatus
	answer, extra := strings.TrimSpace(req.Answer) != "", strings.TrimSpace(req.Instruction) != ""
	if answer && extra {
		return v, errors.New("answer and instruction cannot both be supplied")
	}
	if err := validateEnvironment(req.Environment); err != nil {
		return v, err
	}
	st := s.store
	st.mu.Lock()
	defer st.mu.Unlock()
	v, err := st.readUnlocked(req.RequestID)
	if err != nil {
		return v, err
	}
	if st.stopping[v.RequestID] || v.Transferring || s.manager.active(v.RequestID) {
		return v, errConflict
	}
	switch v.Status {
	case "waiting_for_input":
		if !answer {
			return v, errors.New("answer is required while waiting for input")
		}
	case "interrupted", "failed", "terminated", "succeeded":
		if answer {
			return v, errors.New("answer is only valid while waiting for input")
		}
		if !extra && v.Status == "succeeded" {
			return v, errors.New("instruction is required for a completed request")
		}
	default:
		return v, errConflict
	}
	if v.SessionID == "" {
		return v, errSession
	}
	if v.HTTP && (answer || extra) {
		v.enqueue(req.Answer + req.Instruction)
	}
	v, err = st.continueUnlocked(v)
	if err != nil {
		return v, err
	}
	if !v.HTTP {
		go scheduleCleanup(s.c, v.RequestID)
	}
	go executeResume(st, s.manager, s.c, req, v)
	return v, nil
}

func (s *service) terminate(id string) (taskStatus, error) {
	st := s.store
	st.mu.Lock()
	if st.stopping[id] {
		st.mu.Unlock()
		return taskStatus{}, errConflict
	}
	v, err := st.terminateUnlocked(id)
	if err != nil || v.Status != "terminated" {
		st.mu.Unlock()
		return v, err
	}
	if st.stopping == nil {
		st.stopping = map[string]bool{}
	}
	st.stopping[id] = true
	s.manager.cancel(id)
	st.mu.Unlock()
	defer func() { st.mu.Lock(); delete(st.stopping, id); st.mu.Unlock() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return v, removeDockerContainer(ctx, s.c, id)
}

func (s *service) sweep() {
	interval := min(time.Hour, s.c.Retention)
	for {
		next := time.Now().Add(interval)
		entries, err := os.ReadDir(s.store.root)
		if err != nil {
			log.Print("event=cleanup_scan_failed")
		}
		for _, entry := range entries {
			if entry.IsDir() && validID(entry.Name()) && !s.manager.active(entry.Name()) {
				result := s.store.cleanupHTTP(s.c, entry.Name(), time.Now().UTC(), false)
				if !result.retryAt.IsZero() && result.retryAt.Before(next) {
					next = result.retryAt
				}
			}
		}
		time.Sleep(time.Until(next))
	}
}
