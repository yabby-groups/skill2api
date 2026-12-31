package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestManagedWorker(t *testing.T) {
	s := testService(t)
	secret := strings.Repeat("x", 40)
	id := "http-" + strings.Repeat("1", 32)
	var calls atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var data fields
		if r.Header.Get("Authorization") != "Bearer "+secret || json.NewDecoder(r.Body).Decode(&data) != nil || data["node_id"] != "node-a" {
			t.Error("worker identity missing")
			w.WriteHeader(403)
			return
		}
		if data["prompt"] != nil || data["files"] != nil {
			t.Error("business data sent to Myna")
		}
		switch r.URL.Path {
		case "/internal/skill2api/register/", "/internal/skill2api/heartbeat/":
			if data["endpoint"] != "https://node.test" || data["capacity"] != float64(2) || data["skills"].([]any)[0] != "demo" {
				t.Error("invalid heartbeat")
			}
			_ = json.NewEncoder(w).Encode(fields{"ok": true})
		case "/internal/skill2api/environment/":
			if data["request_id"] != id || data["uid"] != float64(17) {
				t.Error("wrong execution identity")
			}
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(fields{"OPENAI_API_KEY": "model-test-value"})
		default:
			t.Error("unexpected control request")
		}
	}))
	defer api.Close()
	t.Setenv("SKILL2API_MYNA_URL", api.URL)
	t.Setenv("SKILL2API_PUBLIC_URL", "https://node.test")
	t.Setenv("SKILL2API_NODE_SECRET", secret)
	t.Setenv("SKILL2API_CAPACITY", "2")
	t.Setenv("SKILL2API_NODE_ID", "node-a")
	t.Setenv("SKILL2API_MODE", "http")
	t.Setenv("SKILL2API_OUTPUT_ROOT", s.store.root)
	t.Setenv("SKILL2API_HTTP_API_KEY", s.c.APIKey)
	t.Setenv("PERIODIC_PORT", "")
	t.Setenv("PERIODIC_RSA_MODE", "disabled")
	c, err := newConfig()
	if err != nil {
		t.Fatal(err)
	}
	s.c.control = c.control
	s.c.control.client = api.Client()
	for _, action := range []string{"register", "heartbeat"} {
		if err := s.report(context.Background(), action); err != nil {
			t.Fatal(err)
		}
	}

	token := func(node string, uid int, expiry int64) string {
		grant := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"node_id": node, "uid": uid, "request_id": id, "skill_name": "demo", "model": "small", "exp": expiry,
		})
		text, err := grant.SignedString([]byte(secret))
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	post := func(method, path, grant, body string, code int) {
		t.Helper()
		r := httptest.NewRequest(method, "/v1/tasks"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+grant)
		w := httptest.NewRecorder()
		s.routes().ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, code)
		}
	}
	exp := time.Now().Unix() + 900
	grant := token("node-a", 17, exp)
	create := `{"request_id":"` + id + `","skill_name":"demo","prompt":"private input","model":"small"}`
	post("POST", "", token("node-b", 17, exp), create, 401)
	post("POST", "", token("node-a", 17, 1), create, 401)
	post("POST", "", grant, strings.Replace(create, "small", "large", 1), 403)
	post("POST", "", grant, strings.Replace(create, "demo", "other", 1), 403)
	post("GET", "", grant, "", 403)
	post("GET", "/other/files/a", grant, "", 403)
	post("POST", "", grant, create, 202)
	post("GET", "/"+id, token("node-a", 19, exp), "", 403)
	post("GET", "/"+id, grant, "", 200)
	s.c.CodexBin = filepath.Join(s.store.root, "test-codex")
	script := `#!/bin/sh
test "$OPENAI_API_KEY" = model-test-value || exit 5
test -z "$SKILL2API_NODE_SECRET$SKILL2API_HTTP_API_KEY" || exit 6
echo '{"type":"thread.started","thread_id":"private-thread"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"done"}}'
echo '{"type":"turn.completed"}'
`
	if err := os.WriteFile(s.c.CodexBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	post("POST", "/"+id+"/start", grant, "{}", 202)
	waitFor(t, s, id, "succeeded")
	post("POST", "/"+id+"/resume", grant, `{"instruction":"again"}`, 202)
	waitFor(t, s, id, "succeeded")
	if calls.Load() != 2 {
		t.Fatal("model credential not resolved for each attempt")
	}
	if _, ok := s.c.control.started.Load(id); !ok {
		t.Fatal("short task missing from next report")
	}
	if err := s.report(context.Background(), "heartbeat"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.c.control.started.Load(id); ok {
		t.Fatal("acknowledged task retained")
	}
	content, err := os.ReadFile(s.store.path(id))
	if err != nil || strings.Contains(string(content), "model-test-value") {
		t.Fatal("invalid task metadata")
	}
}
