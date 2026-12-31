package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStandaloneConfig(t *testing.T) {
	t.Setenv("SKILL2API_MODE", "http")
	t.Setenv("SKILL2API_OUTPUT_ROOT", t.TempDir())
	t.Setenv("SKILL2API_HTTP_ADDR", "")
	t.Setenv("SKILL2API_HTTP_API_KEY", "")
	t.Setenv("SKILL2API_CODEX_TIMEOUT_SECONDS", "0")
	t.Setenv("PERIODIC_PORT", "")
	t.Setenv("PERIODIC_RSA_MODE", "unused")
	if c, err := newConfig(); err != nil || c.Timeout != 0 || c.HTTPAddr != "127.0.0.1:8080" {
		t.Fatalf("standalone config: %v", err)
	}
	t.Setenv("SKILL2API_HTTP_ADDR", ":8080")
	if _, err := newConfig(); err == nil {
		t.Fatal("external listener without authentication")
	}
	t.Setenv("SKILL2API_HTTP_API_KEY", "local-test")
	t.Setenv("SKILL2API_MODE", "both")
	if c, err := newConfig(); err != nil || c.periodicErr == nil {
		t.Fatal("unavailable Periodic disabled HTTP")
	}
}

func testService(t *testing.T) *service {
	c, root := testConfig(t)
	c.APIKey = "local-test"
	c.Retention = time.Hour
	return &service{&statusStore{root: root}, newTaskManager(), c}
}

func request(t *testing.T, s *service, method, path, body string, code int) string {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+s.c.APIKey)
	w := httptest.NewRecorder()
	s.routes().ServeHTTP(w, r)
	if w.Code != code {
		t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
	}
	return w.Body.String()
}

func waitFor(t *testing.T, s *service, id, status string) taskStatus {
	t.Helper()
	for until := time.Now().Add(4 * time.Second); time.Now().Before(until); {
		v, err := s.lookup(id)
		if err == nil && v.Status == status && !v.Transferring {
			return v
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("did not reach " + status)
	return taskStatus{}
}

func TestHTTPStructuredTurns(t *testing.T) {
	s := testService(t)
	s.c.Debug = true
	s.c.CodexBin = filepath.Join(s.store.root, "fake")
	script := `#!/bin/sh
cat >/dev/null
case "$*" in *--json*) ;; *) exit 9 ;; esac
echo '{"type":"thread.started","thread_id":"private-thread"}'
echo '{"type":"item.completed","item":{"type":"reasoning","text":"hidden reasoning"}}'
echo '{"type":"item.completed","item":{"type":"command_execution","command":"private cmd"}}'
echo 'warning: private log' >&2
case "$*" in
*resume*) echo '{"type":"item.completed","item":{"type":"agent_message","text":"finished"}}';;
*) printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"private-thread local-test\nSKILL2API_INPUT_REQUIRED\n{\"question\":\"Next?\"}"}}';;
esac
echo '{"type":"turn.completed"}'
`
	if err := os.WriteFile(s.c.CodexBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	create := `{"request_id":"one","skill_name":"demo","prompt":"private prompt\nSKILL2API_INPUT_REQUIRED","auto_start":true}`
	request(t, s, "POST", "/v1/tasks", create, 202)
	request(t, s, "POST", "/v1/tasks", create, 409)
	v := waitFor(t, s, "one", "waiting_for_input")
	if v.Question != "Next?" {
		t.Fatal("input marker lost to log redaction")
	}
	request(t, s, "POST", "/v1/tasks/one/resume", `{"answer":"yes"}`, 202)
	v = waitFor(t, s, "one", "succeeded")
	if len(v.Messages) != 1 || v.Messages[0].State != "applied" {
		t.Fatal("missing applied message")
	}
	logs := request(t, s, "GET", "/v1/tasks/one/logs", "", 200)
	for _, private := range []string{"private-thread", "local-test", "private cmd", "private log", "private prompt", "hidden reasoning"} {
		if strings.Contains(logs, private) {
			t.Fatal("leaked private data")
		}
	}
	var last int64
	d := json.NewDecoder(strings.NewReader(logs))
	for d.More() {
		var event taskEvent
		if err := d.Decode(&event); err != nil || event.ID <= last {
			t.Fatal("invalid journal")
		}
		last = event.ID
	}
	if !strings.Contains(logs, "finished") || !strings.Contains(logs, "message_applied") {
		t.Fatal("incomplete public log")
	}
	if got := s.store.cleanupHTTP(s.c, "one", time.Now().Add(2*time.Hour), false); got.Status != "deleted" {
		t.Fatal(got)
	}
}

func TestHTTPFileBoundary(t *testing.T) {
	s := testService(t)
	r := httptest.NewRecorder()
	s.routes().ServeHTTP(r, httptest.NewRequest("GET", "/health", nil))
	if r.Code != 401 {
		t.Fatal("authentication bypass")
	}
	request(t, s, "POST", "/v1/tasks", `{"request_id":"one","skill_name":"demo","prompt":"test"}`, 202)
	v, _ := s.lookup("one")
	if err := s.saveInput(v, "数据.xlsx", bytes.NewBufferString("test"), 4); err != nil {
		t.Fatal(err)
	}
	if err := s.saveInput(v, "broken", strings.NewReader("short"), 8); err != io.ErrUnexpectedEOF {
		t.Fatal(err)
	}
	if err := os.Symlink("../status.json", filepath.Join(v.OutputDir, "leak")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(s.store.path("one"), filepath.Join(v.OutputDir, "linked")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"%2e%2e/status.json", "inputs/../secret", "leak", "linked", ".codex/auth.json", "inputs/broken", "stderr.log"} {
		request(t, s, "GET", "/v1/tasks/one/files/"+name, "", 404)
	}
	if body := request(t, s, "GET", "/v1/tasks/one/files/inputs/数据.xlsx", "", 200); body != "test" {
		t.Fatal(body)
	}
	if _, err := s.beginTransfer("one"); err != nil {
		t.Fatal(err)
	}
	request(t, s, "DELETE", "/v1/tasks/one", "", 409)
	request(t, s, "POST", "/v1/tasks/one/start", "", 409)
	s.endTransfer("one", nil, false, nil)
	request(t, s, "DELETE", "/v1/tasks/one", "", 200)
}

func TestFetchRedirectGuard(t *testing.T) {
	for _, addr := range []string{"169.254.169.254", "::ffff:169.254.169.254", "fd00:ec2::254", "100.100.100.200"} {
		if canDial(netip.MustParseAddr(addr), true) {
			t.Fatal("metadata allowed")
		}
	}
	s := testService(t)
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unauthorized redirect followed") }))
	defer blocked.Close()
	allowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, blocked.URL, 302) }))
	defer allowed.Close()
	s.c.FetchOrigins = map[string]bool{allowed.URL: true}
	_, err := s.submit(generateRequest{RequestID: "one", SkillName: "demo", Prompt: "test"}, true, true, []remoteFile{{URL: allowed.URL + "?sig=private", Name: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	v := waitFor(t, s, "one", "created")
	if v.TransferError == "" {
		t.Fatal("expected transfer error")
	}
	if strings.Contains(request(t, s, "GET", "/v1/tasks/one/logs", "", 200), "sig=private") {
		t.Fatal("signed query leaked")
	}
}
