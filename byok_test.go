package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var testPrivateKey = sync.OnceValues(func() (*rsa.PrivateKey, error) {
	return rsa.GenerateKey(rand.Reader, 3072)
})

func configureWorker(t *testing.T) {
	t.Helper()
	private, err := testPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "worker.pem")
	encoded := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(private)})
	if err := os.WriteFile(path, encoded, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SKILL2API_BYOK_PRIVATE_KEY_FILE", path)
	t.Setenv("SKILL2API_HTTP_API_KEY", strings.Repeat("a", 32))
	t.Setenv("SKILL2API_OUTPUT_ROOT", t.TempDir())
	t.Setenv("SKILL2API_DEBUG", "false")
	t.Setenv("OPENAI_BASE_URL", "https://example.com/v1")
}

func testAuthorization(t *testing.T, s *service, method, path, key string, ts int64) string {
	t.Helper()
	stamp := strconv.FormatInt(ts, 10)
	label := []byte("skill2api-v1\n" + stamp + "\n" + method + "\n" + path)
	ciphertext, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, &s.c.byok.private.PublicKey, []byte(key), label)
	if err != nil {
		t.Fatal(err)
	}
	return "Skill2API-Key " + stamp + "." + base64.RawURLEncoding.EncodeToString(ciphertext)
}

func TestEncryptedUserKey(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer user-test-key" {
			w.WriteHeader(401)
			return
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"demo"}]}`))
	}))
	defer provider.Close()
	s := testService(t)
	configureWorker(t)
	t.Setenv("SKILL2API_OUTPUT_ROOT", s.store.root)
	var err error
	t.Setenv("SKILL2API_SKILLS_DIR", s.c.SkillsDir)
	t.Setenv("SKILL2API_DEBUG", "true")
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	if _, err := newConfig(); err == nil {
		t.Fatal("unsafe debug logging accepted")
	}
	t.Setenv("SKILL2API_DEBUG", "false")
	s.c, err = newConfig()
	if err != nil {
		t.Fatal(err)
	}
	s.c.CodexBin = filepath.Join(s.store.root, "test-codex")
	script := `#!/bin/sh
test "$OPENAI_API_KEY" = "user-test-key" || exit 1
test -z "$SKILL2API_HTTP_API_KEY$SKILL2API_BYOK_PRIVATE_KEY_FILE" || exit 2
echo "$OPENAI_API_KEY" >&2
echo '{"type":"thread.started","thread_id":"private-thread"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}'
echo '{"type":"turn.completed"}'
`
	if err = os.WriteFile(s.c.CodexBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	seal := func(method, path, key string, ts int64) string {
		return testAuthorization(t, s, method, path, key, ts)
	}
	do := func(method, path, credential, body string, code int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", credential)
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, code)
		}
		if strings.Contains(w.Body.String(), "user-test-key") || strings.Contains(w.Body.String(), "key_tag") {
			t.Fatal("credential leaked in response")
		}
		return w.Body.String()
	}
	post := func(path, body string) string {
		return do("POST", path, seal("POST", path, "user-test-key", time.Now().Unix()), body, 202)
	}
	const tasks = "/v1/tasks"
	const body = `{"skill_name":"demo","prompt":"test"}`
	now := time.Now().Unix()
	do("POST", tasks, "Bearer user-test-key", body, 401)
	do("POST", tasks, "Bearer "+s.c.APIKey, body, 403)
	do("POST", tasks, seal("POST", tasks, "user-test-key", now), `{"request_id":"custom","skill_name":"demo","prompt":"test"}`, 400)
	do("POST", tasks, seal("POST", tasks, "bad-key", now), body, 401)
	do("POST", tasks, seal("POST", tasks, "user-test-key", now-100), body, 401)
	do("POST", tasks, seal("GET", tasks, "user-test-key", now), body, 401)
	do("POST", tasks, seal("POST", tasks+"/other", "user-test-key", now), body, 401)
	header := seal("POST", tasks, "user-test-key", now)
	created := do("POST", tasks, header, body, 202)
	do("POST", tasks, header, body, 401)
	var resp struct{ Data taskStatus }
	if err = json.Unmarshal([]byte(created), &resp); err != nil || resp.Data.RequestID == "" {
		t.Fatal("missing assigned task")
	}
	id := resp.Data.RequestID
	task := tasks + "/" + id
	for _, method := range []string{"GET", "DELETE"} {
		do(method, task, seal(method, task, "other-user", now), "", 404)
	}
	do("GET", task+"/logs", seal("GET", task+"/logs", "other-user", now), "", 404)
	post(task+"/start", "{}")
	waitFor(t, s, id, "succeeded")
	post(task+"/resume", `{"instruction":"continue"}`)
	waitFor(t, s, id, "succeeded")
	for _, file := range []string{s.store.path(id), s.store.eventsPath(id), filepath.Join(s.store.root, id, stderrLogName)} {
		b, e := os.ReadFile(file)
		if e != nil || bytes.Contains(b, []byte("user-test-key")) {
			t.Fatalf("unexpected credential or missing file: %s", filepath.Base(file))
		}
	}
	provider.Close()
	do("DELETE", task, seal("DELETE", task, "user-test-key", now), "", 200)
	do("GET", task, seal("GET", task, "user-test-key", now), "", 404)
	for _, dir := range []string{filepath.Join(s.store.root, id), filepath.Dir(codexHomeDir(s.c, id))} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("deleted task data retained")
		}
	}
}

func TestHTTPRetentionAndBusyDeletion(t *testing.T) {
	s := testService(t)
	finished := time.Now().UTC().Add(-time.Hour)
	deadline := finished.Add(24 * time.Hour)
	for _, status := range []string{"created", "interrupted", "waiting_for_input", "succeeded", "terminated", "failed", "queued", "running"} {
		id := "test-" + status
		v := taskStatus{RequestID: id, KeyTag: s.c.keyTag(id, "user-test-key"), CreatedAt: nowUTC(), Status: status, OutputDir: filepath.Join(s.store.root, id, "workspace")}
		if terminalStatus(status) {
			v.FinishedAt = finished.Format(time.RFC3339Nano)
		}
		if err := s.store.create(v); err != nil {
			t.Fatal(err)
		}
		if !terminalStatus(status) {
			now := finished.Add(30 * 24 * time.Hour)
			got := s.store.cleanup(s.c, id, now)
			if delay, retry := cleanupRescheduleDelay(got, now); got.Status != "deferred" || !retry || delay != 86400 {
				t.Fatal(status, got, delay)
			}
			if status == "queued" || status == "running" {
				request(t, s, "DELETE", "/v1/tasks/"+id, "", 409)
			} else {
				request(t, s, "DELETE", "/v1/tasks/"+id, "", 200)
			}
			continue
		}
		if _, err := s.beginTransfer(id); err != nil {
			t.Fatal(err)
		}
		if got := s.store.cleanup(s.c, id, deadline); got.Status != "deferred" {
			t.Fatal(status, got)
		}
		s.endTransfer(id, nil, false, nil)
		if got := s.store.cleanup(s.c, id, deadline.Add(-time.Nanosecond)); got.Status != "not_due" || !got.retryAt.Equal(deadline) {
			t.Fatal(status, got)
		}
		release, err := s.store.pinFiles(v)
		if err != nil {
			t.Fatal(err)
		}
		request(t, s, "DELETE", "/v1/tasks/"+id, "", 409)
		if got := s.store.cleanup(s.c, id, deadline); got.Status != "deferred" {
			t.Fatal(status, got)
		}
		release()
		if got := s.store.cleanup(s.c, id, deadline); got.Status != "deleted" {
			t.Fatal(status, got)
		}
	}
}
