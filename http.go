package main

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func respond(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(fields{"data": data})
}
func problem(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(fields{"error": fields{"code": code, "message": msg}})
}
func serviceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errSession), errors.Is(err, errDuplicate), errors.Is(err, errConflict):
		problem(w, 409, err.Error())
	case errors.Is(err, os.ErrNotExist):
		problem(w, 404, "task not found")
	default:
		var pe *os.PathError
		if errors.As(err, &pe) {
			code, msg := fileError(err)
			problem(w, code, msg)
			return
		}
		problem(w, 400, err.Error())
	}
}

func decode(w http.ResponseWriter, r *http.Request, to any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20))
	d.DisallowUnknownFields()
	if d.Decode(to) != nil || d.Decode(new(any)) != io.EOF {
		problem(w, 400, "invalid JSON request")
		return false
	}
	return true
}

func view(v taskStatus) fields {
	messages := make([]fields, len(v.Messages))
	for i, m := range v.Messages {
		messages[i] = fields{"id": m.ID, "state": m.State}
	}
	return fields{"request_id": v.RequestID, "skill_name": v.SkillName, "model": v.Model, "status": v.Status, "created_at": v.CreatedAt, "updated_at": v.UpdatedAt,
		"started_at": v.StartedAt, "finished_at": v.FinishedAt, "question": v.Question, "options": v.Options, "messages": messages,
		"error": publicError(v), "transferring": v.Transferring, "transfer_error": v.TransferError, "has_session": v.SessionID != ""}
}

func (s *service) lookup(id string) (taskStatus, error) {
	if !validID(id) {
		return taskStatus{}, os.ErrNotExist
	}
	v, err := s.store.read(id)
	if err != nil || !v.HTTP || v.RequestID != id || v.OutputDir != filepath.Join(s.store.root, id, "workspace") {
		return taskStatus{}, os.ErrNotExist
	}
	for _, dir := range []string{filepath.Dir(v.OutputDir), v.OutputDir} {
		info, e := os.Lstat(dir)
		if e != nil || !info.IsDir() {
			return taskStatus{}, os.ErrNotExist
		}
	}
	return v, nil
}

func (s *service) routes() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		var userKey string
		if s.c.byok != nil {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.c.APIKey)) == 1 {
				if r.Method != "GET" || (r.URL.Path != "/health" && r.URL.Path != "/v1/skills") {
					problem(w, 403, "use a model API key for tasks")
					return
				}
			} else {
				userKey = s.c.byok.open(r)
				if userKey == "" || subtle.ConstantTimeCompare([]byte(userKey), []byte(s.c.APIKey)) == 1 {
					problem(w, 401, "encrypted model API key required")
					return
				}
				if r.Method == "GET" && (r.URL.Path == "/health" || r.URL.Path == "/v1/skills" || r.URL.Path == "/v1/tasks") {
					if code := checkProviderKey(r.Context(), userKey); code != 0 {
						problem(w, code, "model API key validation failed")
						return
					}
				}
			}
		} else if s.c.APIKey != "" {
			if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.c.APIKey)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				problem(w, 401, "authentication required")
				return
			}
		} else {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if !net.ParseIP(host).IsLoopback() || r.Header.Get("Origin") != "" {
				problem(w, 403, "local clients only")
				return
			}
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /health":
			respond(w, 200, fields{"status": "ok"})
			return
		case "GET /v1/skills":
			list, err := os.ReadDir(s.c.SkillsDir)
			if err != nil {
				problem(w, 500, "skills unavailable")
				return
			}
			names := []string{}
			for _, d := range list {
				if _, err := skillDir(s.c, d.Name()); err == nil {
					names = append(names, d.Name())
				}
			}
			respond(w, 200, names)
			return
		case "POST /v1/tasks":
			s.createHTTP(w, r, userKey)
			return
		case "GET /v1/tasks":
			entries, err := os.ReadDir(s.store.root)
			if err != nil {
				problem(w, 500, "tasks unavailable")
				return
			}
			tasks := []fields{}
			for _, entry := range entries {
				if entry.IsDir() {
					if v, e := s.lookup(entry.Name()); e == nil && s.c.ownsTask(v, userKey) {
						tasks = append(tasks, view(v))
					}
				}
			}
			respond(w, 200, tasks)
			return
		}
		rest, ok := strings.CutPrefix(r.URL.Path, "/v1/tasks/")
		id, action, _ := strings.Cut(rest, "/")
		if !ok || strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
			problem(w, 404, "unknown route")
			return
		}
		v, err := s.lookup(id)
		if err != nil {
			serviceError(w, err)
			return
		}
		if !s.c.ownsTask(v, userKey) {
			problem(w, 404, "task not found")
			return
		}
		if name, ok := strings.CutPrefix(action, "files/"); ok && name != "" && (r.Method == "GET" || r.Method == "HEAD") {
			s.files(w, r, v, name)
			return
		}
		switch r.Method + " " + action {
		case "GET ":
			respond(w, 200, view(v))
			return
		case "GET events", "GET logs":
			s.history(w, r, v, action == "events")
			return
		case "POST files":
			s.upload(w, r, v)
			return
		case "GET files":
			s.files(w, r, v, "")
			return
		case "POST files/fetch":
			var req struct {
				Files []remoteFile `json:"files"`
			}
			if !decode(w, r, &req) {
				return
			}
			if len(req.Files) == 0 || !validFiles(req.Files) {
				problem(w, 400, "invalid files")
				return
			}
			v, err = s.beginTransfer(id)
			if err == nil {
				s.fetch(v, req.Files, false, nil)
			}
		case "POST start":
			var req struct {
				Restart     bool
				Instruction string
			}
			if r.ContentLength != 0 && !decode(w, r, &req) {
				return
			}
			v, err = s.start(id, req.Restart, req.Instruction, modelEnvironment(userKey))
		case "POST messages", "POST resume":
			var req struct{ Answer, Instruction string }
			if !decode(w, r, &req) {
				return
			}
			if action == "messages" && (v.Status == "created" || v.Status == "queued" || v.Status == "running") {
				if req.Answer != "" {
					problem(w, 400, "answer requires waiting_for_input")
					return
				}
				v, err = s.message(id, req.Instruction)
			} else {
				v, err = s.resume(resumeRequest{RequestID: id, Environment: modelEnvironment(userKey), Answer: req.Answer, Instruction: req.Instruction})
			}
		case "POST terminate":
			v, err = s.terminate(id)
			if err != nil && !errors.Is(err, errConflict) {
				problem(w, 500, "termination failed")
				return
			}
		case "DELETE ":
			if s.manager.active(id) {
				serviceError(w, errConflict)
				return
			}
			result := s.store.cleanupHTTP(s.c, id, time.Now(), true)
			if result.Status != "deleted" {
				problem(w, 409, "cannot remove task")
				return
			}
			respond(w, 200, fields{"status": "deleted"})
			return
		default:
			problem(w, 404, "unknown route")
			return
		}
		if err != nil {
			serviceError(w, err)
			return
		}
		respond(w, 202, view(v))
	})
}

func (s *service) createHTTP(w http.ResponseWriter, r *http.Request, userKey string) {
	var input struct {
		ID     string       `json:"request_id"`
		Skill  string       `json:"skill_name"`
		Prompt string       `json:"prompt"`
		Model  string       `json:"model"`
		Auto   bool         `json:"auto_start"`
		Files  []remoteFile `json:"files"`
	}
	if !decode(w, r, &input) {
		return
	}
	if !validFiles(input.Files) {
		problem(w, 400, "invalid files")
		return
	}
	if userKey != "" {
		if input.ID != "" {
			problem(w, 400, "omit request_id for user-key tasks")
			return
		}
		if code := checkProviderKey(r.Context(), userKey); code != 0 {
			problem(w, code, "model API key validation failed")
			return
		}
		input.ID = newUserTaskID()
	}
	v, err := s.submit(generateRequest{Environment: modelEnvironment(userKey), RequestID: input.ID, SkillName: input.Skill, Prompt: input.Prompt, Model: input.Model}, true, input.Auto, input.Files)
	if err != nil {
		serviceError(w, err)
		return
	}
	respond(w, 202, view(v))
}
