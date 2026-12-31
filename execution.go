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

func execute(st *statusStore, m *taskManager, c config, req generateRequest) {
	v, err := st.claimQueued(req.RequestID, req.createdAt)
	if err != nil {
		return
	}
	runTurns(st, m, c, v, req, nil)
}

func executeResume(st *statusStore, m *taskManager, c config, req resumeRequest, v taskStatus) {
	runTurns(st, m, c, v, generateRequest{RequestID: v.RequestID, OutputDir: v.OutputDir, SkillName: v.SkillName, Model: v.Model, Environment: req.Environment}, &req)
}

func (v *taskStatus) setPending(state string) {
	for i := range v.Messages {
		if v.Messages[i].State == "pending" {
			v.Messages[i].State = state
			if state == "applied" {
				v.Messages[i].Text = ""
			}
		}
	}
}

// Merge messages received during the turn under the same lock that commits its result.
func runTurns(st *statusStore, m *taskManager, c config, v taskStatus, req generateRequest, resume *resumeRequest) {
	id := v.RequestID
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	st.mu.Lock()
	current, err := st.readUnlocked(id)
	if err != nil || current.Status != "running" || current.StartedAt != v.StartedAt {
		st.mu.Unlock()
		return
	}
	m.register(id, stop)
	st.mu.Unlock()
	for {
		result := v
		result.Messages = append([]taskMessage(nil), v.Messages...)
		if v.HTTP {
			c.logDir = filepath.Dir(v.OutputDir)
			var extra []string
			for _, msg := range v.Messages {
				if msg.State == "pending" {
					extra = append(extra, msg.Text)
				}
			}
			if resume == nil {
				req.Prompt = v.Prompt + "\n\nUse inputs/ for input files, outputs/ for deliverables and work/ for temporary files. Preserve existing files.\n" + strings.Join(extra, "\n")
			} else {
				if resume.Answer != "" && len(extra) > 0 {
					extra = extra[:len(extra)-1]
				}
				resume.Instruction = strings.Join(extra, "\n")
			}
			c.stream = newStream(st, v, c)
		}
		log.Printf("event=skill2api_state request_id=%s status=running", id)
		runTurn(ctx, st, c, &result, req, resume)
		st.mu.Lock()
		cur, err := st.readUnlocked(id)
		if err != nil || cur.Status != "running" || cur.StartedAt != v.StartedAt {
			m.unregister(id)
			st.mu.Unlock()
			return
		}
		if result.SessionID == "" {
			result.SessionID = cur.SessionID
		}
		if result.Status == "succeeded" || result.Status == "waiting_for_input" {
			result.setPending("applied")
		} else {
			result.setPending("failed")
		}
		result.Messages = append(result.Messages, cur.Messages[len(v.Messages):]...)
		again := len(cur.Messages) > len(v.Messages) && result.Status == "succeeded" && result.SessionID != ""
		if again {
			result.Status, result.FinishedAt, result.StartedAt = "running", "", nowUTC()
			resume = &resumeRequest{RequestID: id, Environment: req.Environment}
		} else {
			if result.Status != "waiting_for_input" {
				result.setPending("failed")
			}
			m.unregister(id)
		}
		err = st.writeUnlocked(result)
		if err != nil {
			m.unregister(id)
			log.Printf("event=status_write_failed request_id=%s", id)
		}
		st.mu.Unlock()
		log.Printf("event=skill2api_state request_id=%s status=%s", id, result.Status)
		if err != nil || !again {
			return
		}
		v = result
	}
}

func runTurn(parent context.Context, st *statusStore, c config, v *taskStatus, req generateRequest, resume *resumeRequest) {
	ctx, cancel := context.WithTimeout(parent, c.Timeout)
	defer cancel()
	dir := v.OutputDir
	if c.logDir != "" {
		dir = c.logDir
	}
	if v.HTTP {
		before := workspaceSnapshot(v.OutputDir)
		defer func() {
			after := workspaceSnapshot(v.OutputDir)
			for name, stamp := range after {
				if before[name] != stamp {
					c.stream.emit("file", fields{"path": c.stream.clean(name), "change": "written", "size": stamp.size})
				}
				delete(before, name)
			}
			for name := range before {
				c.stream.emit("file", fields{"path": c.stream.clean(name), "change": "removed"})
			}
		}()
	}
	err := os.MkdirAll(v.OutputDir, 0750)
	var stderr string
	var offset int64
	if err == nil && (resume != nil || v.HTTP) {
		offset, err = outputLogSize(filepath.Join(dir, stdoutLogName))
	}
	if err == nil && resume == nil {
		var skills [][]byte
		var names []string
		skills, names, err = readSkills(c, req.SkillName)
		if err == nil {
			_, stderr, v.SessionID, err = runCodexWithSessionCallbackSkills(ctx, c, req, skills, names, func(id string) {
				if e := st.updateSessionID(req.RequestID, v.StartedAt, id); e != nil {
					log.Printf("event=session_write_failed request_id=%s", req.RequestID)
				}
			})
		}
	} else if err == nil {
		_, stderr, err = runCodexResume(ctx, c, *v, resume.Answer, resume.Instruction, resume.Environment)
	}
	if c.CodexDocker && ctx.Err() != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = removeDockerContainer(cleanup, c, v.RequestID)
		cancel()
	}
	v.Question, v.Options, v.Phase, v.Error, v.FinishedAt = "", nil, "", "", ""
	if err == nil && c.stream != nil && c.stream.failed {
		err = errors.New("Codex turn failed")
	}
	if err != nil && resume == nil && interruptedDockerExecution(c, v.SessionID, stderr) {
		v.Status, v.Error = "interrupted", "Docker execution interrupted before token usage was recorded"
		captureExistingFiles(v)
		return
	}
	if err == nil {
		var input inputRequest
		var needed bool
		if c.stream != nil && c.stream.hasMessage {
			input, needed, err = c.stream.input, c.stream.needed, c.stream.parseErr
		} else {
			input, needed, err = inputRequestFromLogSince(dir, offset)
		}
		if err == nil && needed {
			if v.SessionID == "" {
				err = errors.New("Codex session ID was not found; cannot resume interactive task")
			} else {
				if c.stream != nil {
					input.Question = c.stream.clean(input.Question)
					for i, opt := range input.Options {
						input.Options[i] = c.stream.clean(opt)
					}
				}
				v.Status, v.Phase, v.Question, v.Options = "waiting_for_input", "clarification", input.Question, input.Options
				return
			}
		}
	}
	if err == nil && interruptedDockerExecution(c, v.SessionID, stderr) {
		v.Status, v.Error = "interrupted", "Docker execution ended without token usage summary"
		captureExistingFiles(v)
		return
	}
	if err == nil {
		v.Files, err = listFiles(workspaceFor(v.OutputDir).hostPath)
	}
	v.FinishedAt = nowUTC()
	if err != nil {
		v.Status, v.Error = "failed", err.Error()
		return
	}
	v.Status = "succeeded"
}
