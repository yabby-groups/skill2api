package main

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"sync"
)

var sensitiveLine = regexp.MustCompile(`(?i)(authorization|bearer\s|cookie|password|passwd|secret|api[ _-]?key|access[ _-]?token|token\s*[:=]|session[ _-]?id|thread[ _-]?id|sk-[a-z0-9_-]{8,}|-----BEGIN .*PRIVATE KEY|https?://\S*[?@]|[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)

type codexStream struct {
	threadID   string
	mu         sync.Mutex
	emit       func(string, fields)
	secrets    []string
	session    string
	failed     bool
	hasMessage bool
	hasUsage   bool
	input      inputRequest
	needed     bool
	parseErr   error
}

func newStream(s *statusStore, v taskStatus, c config) *codexStream {
	stream := &codexStream{session: v.SessionID, secrets: []string{c.APIKey}}
	for _, pair := range os.Environ() {
		k, val, _ := strings.Cut(pair, "=")
		if sensitiveLine.MatchString(k) || strings.Contains(k, "TOKEN") || strings.Contains(k, "AUTH") {
			stream.secrets = append(stream.secrets, val)
		}
	}
	stream.emit = func(kind string, data fields) {
		if v.HTTP {
			s.emit(v.RequestID, kind, data)
		}
	}
	return stream
}
func (s *codexStream) clean(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != "" {
		text = strings.ReplaceAll(text, s.session, "[redacted]")
	}
	for _, secret := range s.secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if sensitiveLine.MatchString(line) {
			lines[i] = "[redacted]"
		}
	}
	return strings.Join(lines, "\n")
}
func (s *codexStream) setSession(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.session = id
}

// Only explicitly public Codex items may enter the HTTP journal. Never forward
// a raw event, shell command, tool result, diagnostic or reasoning item.
func (s *codexStream) stdout(line []byte, session func(string)) (string, bool) {
	var e struct {
		Type   string `json:"type"`
		Thread string `json:"thread_id"`
		Usage  *struct {
			InputTokens  *int64 `json:"input_tokens"`
			OutputTokens *int64 `json:"output_tokens"`
		} `json:"usage"`
		Item struct {
			Type, Text, Status string
			Changes            []struct{ Path, Kind string }
		} `json:"item"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type == "" {
		return string(line), false
	}
	switch e.Type {
	case "thread.started":
		if e.Thread != "" {
			s.threadID = e.Thread
			session(e.Thread)
		}
	case "turn.started", "turn.completed":
		// JSON mode reports usage on the completed turn instead of a stderr footer.
		s.hasUsage = e.Type == "turn.completed" && e.Usage != nil &&
			e.Usage.InputTokens != nil && e.Usage.OutputTokens != nil
		s.emit("progress", fields{"phase": e.Type})
	case "turn.failed":
		s.failed = true
		s.emit("error", fields{"message": "Codex turn failed"})
	case "error", "warning":
		s.emit("warning", fields{"message": "Codex reported a diagnostic"})
	case "item.started", "item.updated", "item.completed":
		switch e.Item.Type {
		case "agent_message":
			if e.Type == "item.completed" {
				s.hasMessage = true
				s.input, s.needed, s.parseErr = parseInputRequest(e.Item.Text)
				text := s.clean(e.Item.Text)
				s.emit("output", fields{"text": text})
				return text + "\n", true
			}
		case "command_execution", "mcp_tool_call", "web_search", "dynamic_tool_call":
			s.emit("tool", fields{"tool": e.Item.Type, "phase": e.Type})
		case "file_change":
			for _, ch := range e.Item.Changes {
				s.emit("file", fields{"phase": e.Type, "path": s.clean(ch.Path), "change": s.clean(ch.Kind)})
			}
		case "todo_list":
			s.emit("progress", fields{"phase": e.Type, "item": "todo_list"})
		}
	}
	return "", true
}
