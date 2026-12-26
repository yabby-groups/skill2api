package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type fields = map[string]any
type taskEvent struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
	At   string `json:"at"`
	Data fields `json:"data"`
}

func (s *statusStore) eventsPath(id string) string { return filepath.Join(s.root, id, "events.jsonl") }

// Byte offsets give each record a durable increasing cursor across restarts.
// Readers follow their own descriptor and never hold the append lock.
func (s *statusStore) emit(id, kind string, data fields) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	f, err := os.OpenFile(s.eventsPath(id), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err == nil {
		defer f.Close()
		var off int64
		off, err = f.Seek(0, io.SeekEnd)
		if err == nil {
			err = json.NewEncoder(f).Encode(taskEvent{off + 1, kind, nowUTC(), data})
		}
	}
	if err != nil {
		log.Printf("event=event_write_failed request_id=%s", id)
	}
}

func (s *statusStore) transitions(prev, v taskStatus) {
	emit := func(kind string, data fields) { s.emit(v.RequestID, kind, data) }
	if prev.Status == "" {
		emit("created", fields{"request_id": v.RequestID})
	}
	for i, m := range v.Messages {
		if i >= len(prev.Messages) {
			emit("message_received", fields{"id": m.ID})
		} else if prev.Messages[i].State == m.State {
			continue
		}
		emit("message_"+m.State, fields{"id": m.ID})
	}
	if prev.Status == v.Status && prev.StartedAt != v.StartedAt && v.Status == "running" {
		emit("resumed", fields{"status": v.Status})
	}
	if prev.Status == v.Status || v.Status == "created" {
		return
	}
	data := fields{"status": v.Status}
	switch v.Status {
	case "waiting_for_input":
		data["question"] = v.Question
		data["options"] = v.Options
	case "running":
		if v.SessionID != "" {
			emit("resumed", data)
		}
	case "failed":
		emit("error", fields{"message": publicError(v)})
	}
	emit(v.Status, data)
}

func publicError(v taskStatus) string {
	if v.Error == "" {
		return ""
	}
	switch v.Error {
	case "terminated by user", "worker interrupted", "codex timed out":
		return v.Error
	}
	if v.SessionID == "" || v.Error == errSession.Error() {
		return errSession.Error()
	}
	return "execution failed; retry resume or use start with restart=true"
}

func (s *service) history(w http.ResponseWriter, r *http.Request, v taskStatus, live bool) {
	var last int64
	if val := r.Header.Get("Last-Event-ID"); val != "" {
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil || n < 0 {
			problem(w, 400, "invalid Last-Event-ID")
			return
		}
		last = n
	}
	f, err := os.Open(s.store.eventsPath(v.RequestID))
	if err != nil {
		problem(w, 404, "events unavailable")
		return
	}
	defer f.Close()
	if !live {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.Copy(w, f)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ctl := http.NewResponseController(w)
	flush := func() bool { _ = ctl.SetWriteDeadline(time.Now().Add(30 * time.Second)); return ctl.Flush() == nil }
	if !flush() {
		return
	}
	reader := bufio.NewReader(f)
	poll := time.NewTicker(120 * time.Millisecond)
	defer poll.Stop()
	beat := time.NewTicker(15 * time.Second)
	defer beat.Stop()
	var partial []byte
	for {
		line, e := reader.ReadBytes('\n')
		if e == nil {
			line = append(partial, line...)
			partial = nil
			var meta struct {
				ID   int64
				Type string
			}
			if json.Unmarshal(line, &meta) != nil || meta.ID <= last {
				continue
			}
			if _, err = fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n", meta.ID, meta.Type, line); err != nil || !flush() {
				return
			}
			continue
		}
		if e != io.EOF {
			return
		}
		partial = append(partial, line...)
		select {
		case <-r.Context().Done():
			return
		case <-beat.C:
			if _, err = io.WriteString(w, ": heartbeat\n\n"); err != nil || !flush() {
				return
			}
		case <-poll.C:
			info, err := f.Stat()
			current, statErr := os.Stat(f.Name())
			if err != nil || statErr != nil || !os.SameFile(info, current) {
				return
			}
		}
	}
}
