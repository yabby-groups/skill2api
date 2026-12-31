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
	"testing/synctest"
	"time"
)

func TestHTTPCleanupConfig(t *testing.T) {
	t.Setenv("SKILL2API_MODE", "http")
	t.Setenv("SKILL2API_OUTPUT_ROOT", t.TempDir())
	t.Setenv("SKILL2API_HTTP_ADDR", "")
	t.Setenv("SKILL2API_HTTP_API_KEY", "")
	t.Setenv("SKILL2API_CODEX_TIMEOUT_SECONDS", "")
	t.Setenv("PERIODIC_PORT", "")
	t.Setenv("SKILL2API_NODE_ID", "")
	t.Setenv("PERIODIC_RSA_MODE", "unused")
	if c, err := newConfig(); err != nil || c.Timeout != 6*time.Hour || c.HTTPAddr != "127.0.0.1:8080" {
		t.Fatalf("http config: %v", err)
	}
	t.Setenv("SKILL2API_CODEX_TIMEOUT_SECONDS", "0")
	if _, err := newConfig(); err == nil || !strings.Contains(err.Error(), "SKILL2API_CODEX_TIMEOUT_SECONDS") {
		t.Fatalf("zero timeout accepted: %v", err)
	}
	t.Setenv("SKILL2API_CODEX_TIMEOUT_SECONDS", "21600")
	t.Setenv("SKILL2API_HTTP_ADDR", ":8080")
	if _, err := newConfig(); err == nil {
		t.Fatal("external listener without authentication")
	}
	t.Setenv("SKILL2API_HTTP_API_KEY", "local-test")
	t.Setenv("SKILL2API_MODE", "both")
	t.Setenv("PERIODIC_PORT", "unix://"+filepath.Join(t.TempDir(), "periodic.sock"))
	t.Setenv("SKILL2API_NODE_ID", "node-a")
	t.Setenv("PERIODIC_RSA_MODE", "0")
	if _, err := newConfig(); err != nil {
		t.Fatal("unavailable Periodic disabled HTTP")
	}
}

func testService(t *testing.T) *service {
	c, _ := testConfig(t)
	c.APIKey = "local-test"
	c.Mode = "http"
	st := newStatusStore(c)
	t.Cleanup(func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		for id, timer := range st.httpTimers {
			timer.Stop()
			delete(st.httpTimers, id)
		}
	})
	return &service{st, newTaskManager(), c}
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
	if got := s.store.cleanup(s.c, "one", time.Now().Add(24*time.Hour)); got.Status != "deleted" {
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

func TestHTTPDockerInterruptionAndResume(t *testing.T) {
	s := testService(t)
	s.c.CodexDocker = true
	s.c.CodexDockerBin = filepath.Join(s.store.root, "fake-docker")
	script := `#!/bin/sh
cat >/dev/null
echo '{"type":"thread.started","thread_id":"thread-1"}'
case "$*" in
*resume*) echo '{"type":"turn.completed","usage":{"input_tokens":17,"output_tokens":4}}';;
*) echo '{"type":"turn.completed"}';;
esac
`
	if err := os.WriteFile(s.c.CodexDockerBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	request(t, s, "POST", "/v1/tasks", `{"request_id":"job","skill_name":"demo","prompt":"Run","auto_start":true}`, 202)
	v := waitFor(t, s, "job", "interrupted")
	if v.FinishedAt != "" || v.SessionID != "thread-1" {
		t.Fatalf("unexpected interrupted task: %+v", v)
	}
	if got := s.store.cleanup(s.c, "job", time.Now().Add(48*time.Hour)); got.Status != "deferred" {
		t.Fatal(got)
	}
	request(t, s, "POST", "/v1/tasks/job/resume", `{}`, 202)
	if v = waitFor(t, s, "job", "succeeded"); v.FinishedAt == "" {
		t.Fatal("missing completion time")
	}
}

func TestWaitingWithoutSessionFailsOnAnswer(t *testing.T) {
	s := testService(t)
	v := taskStatus{RequestID: "job", Status: "waiting_for_input", Question: "Next?", HTTP: true,
		OutputDir: filepath.Join(s.store.root, "job", "workspace")}
	if err := s.store.create(v, false); err != nil {
		t.Fatal(err)
	}
	request(t, s, "POST", "/v1/tasks/job/resume", `{"answer":"yes"}`, 202)
	got, err := s.lookup("job")
	if err != nil || got.Status != "failed" || got.Error != "Codex session ID is missing" || got.FinishedAt == "" || got.Question != "" {
		t.Fatalf("unexpected task: %+v, %v", got, err)
	}
}

func TestFileListingFailureFailsTask(t *testing.T) {
	s := testService(t)
	s.c.CodexBin = filepath.Join(s.store.root, "fake-codex")
	workspace := filepath.Join(s.store.root, "job", "workspace")
	t.Setenv("TEST_WORKSPACE", workspace)
	if err := os.WriteFile(s.c.CodexBin, []byte("#!/bin/sh\ncat >/dev/null\nmv \"$TEST_WORKSPACE\" \"$TEST_WORKSPACE.moved\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	v := taskStatus{RequestID: "job", HTTP: true, OutputDir: workspace, Status: "queued", SkillName: "demo"}
	if err := s.store.create(v, false); err != nil {
		t.Fatal(err)
	}
	execute(s.store, s.manager, s.c, generateRequest{RequestID: "job", SkillName: "demo", OutputDir: workspace})
	got, err := s.store.read("job")
	if err != nil || got.Status != "failed" || got.FinishedAt == "" || !strings.Contains(got.Error, workspace) {
		t.Fatalf("unexpected task: %+v, %v", got, err)
	}
}

func cleanupTimer(st *statusStore, id string) *time.Timer {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.httpTimers[id]
}

func TestHTTPLocalCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testService(t)
		request(t, s, "POST", "/v1/tasks", `{"request_id":"job","skill_name":"demo","prompt":"Run"}`, 202)
		timer := cleanupTimer(s.store, "job")
		if timer == nil {
			t.Fatal("missing local timer")
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if next := cleanupTimer(s.store, "job"); next == nil || next == timer {
			t.Fatal("draft was not deferred")
		}
		time.Sleep(2 * time.Hour)
		v, err := s.lookup("job")
		if err != nil {
			t.Fatal(err)
		}
		v.Status, v.FinishedAt, v.SessionID = "succeeded", nowUTC(), "thread"
		if err := s.store.write(v); err != nil {
			t.Fatal(err)
		}
		time.Sleep(24*time.Hour - time.Second)
		synctest.Wait()
		if _, err := s.lookup("job"); err != nil {
			t.Fatal("task removed before completion plus 24 hours")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if _, err := os.Stat(filepath.Dir(v.OutputDir)); !os.IsNotExist(err) || cleanupTimer(s.store, "job") != nil {
			t.Fatal("expired task or timer remains")
		}
	})
}

func TestHTTPCleanupAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := testService(t)
		for id, age := range map[string]time.Duration{"expired": 25, "recent": 23, "resume": 23} {
			v := taskStatus{RequestID: id, HTTP: true, Status: "succeeded", SessionID: "thread",
				FinishedAt: time.Now().Add(-age * time.Hour).Format(time.RFC3339Nano),
				OutputDir:  filepath.Join(s.store.root, id, "workspace")}
			if err := os.MkdirAll(v.OutputDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := s.store.write(v); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.store.recoverRunning(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if _, err := s.lookup("expired"); !os.IsNotExist(err) {
			t.Fatal("overdue task survived restart")
		}
		before := cleanupTimer(s.store, "resume")
		if _, err := s.store.claimSucceeded("resume"); err != nil || before == nil || cleanupTimer(s.store, "resume") == before {
			t.Fatal("resume did not replace the timer", err)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if _, err := s.lookup("recent"); !os.IsNotExist(err) {
			t.Fatal("restart extended retention")
		}
		if _, err := s.lookup("resume"); err != nil {
			t.Fatal(err)
		}
		request(t, s, "POST", "/v1/tasks", `{"request_id":"draft","skill_name":"demo","prompt":"Run"}`, 202)
		request(t, s, "DELETE", "/v1/tasks/draft", "", 200)
		if cleanupTimer(s.store, "draft") != nil {
			t.Fatal("manual deletion left a timer")
		}
	})
}
