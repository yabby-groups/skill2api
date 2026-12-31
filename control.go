package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type controlPlane struct {
	// Include tasks that start and finish between heartbeats so their
	// reservations do not consume capacity until the reservation TTL.
	started                      sync.Map
	base, endpoint, node, secret string
	capacity                     int
	client                       *http.Client
}

var directID = regexp.MustCompile("^http-[0-9a-f]{32}$")

func secureOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

func newControlPlane(mode, node, adminKey string) (*controlPlane, error) {
	base := strings.TrimRight(os.Getenv("SKILL2API_MYNA_URL"), "/")
	endpoint := strings.TrimRight(os.Getenv("SKILL2API_PUBLIC_URL"), "/")
	secret := os.Getenv("SKILL2API_NODE_SECRET")
	if base == "" && endpoint == "" && secret == "" {
		return nil, nil
	}
	capacity, err := strconv.Atoi(firstEnvDefault("SKILL2API_CAPACITY", "8"))
	if mode != "http" || !secureOrigin(base) || !secureOrigin(endpoint) || !validID(node) ||
		len(secret) < 32 || secret == adminKey || adminKey == "" || err != nil || capacity < 1 || capacity > 1024 {
		return nil, errors.New("invalid managed HTTP configuration: check mode, node ID, HTTPS origins, distinct credentials and capacity")
	}
	return &controlPlane{base: base, endpoint: endpoint, node: node, secret: secret, capacity: capacity, client: &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

type taskGrant struct {
	jwt.RegisteredClaims
	UID   int64  `json:"uid"`
	ID    string `json:"request_id"`
	Node  string `json:"node_id"`
	Skill string `json:"skill_name"`
	Model string `json:"model"`
}

func (p *controlPlane) verify(header string) *taskGrant {
	raw, ok := strings.CutPrefix(header, "Bearer ")
	if p == nil || !ok || len(raw) > 8192 {
		return nil
	}
	grant := new(taskGrant)
	_, err := jwt.ParseWithClaims(raw, grant, func(*jwt.Token) (any, error) {
		return []byte(p.secret), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil || grant.UID <= 0 || grant.Node != p.node || !directID.MatchString(grant.ID) || grant.Skill == "" {
		return nil
	}
	return grant
}

func (p *controlPlane) post(ctx context.Context, action string, data fields, result any) error {
	data["node_id"] = p.node
	body, err := json.Marshal(data)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.base+"/internal/skill2api/"+action+"/", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.secret)
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("control request rejected")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(result)
}

func (s *service) availableSkills() ([]string, error) {
	list, err := os.ReadDir(s.c.SkillsDir)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, d := range list {
		if _, err := skillDir(s.c, d.Name()); err == nil {
			names = append(names, d.Name())
		}
	}
	return names, nil
}

func (s *service) report(ctx context.Context, action string) error {
	p := s.c.control
	names, err := s.availableSkills()
	if err != nil {
		return err
	}
	observed := []string{}
	p.started.Range(func(id, _ any) bool {
		observed = append(observed, id.(string))
		return true
	})
	s.manager.mu.Lock()
	running := len(s.manager.cancels)
	s.manager.mu.Unlock()
	var ack struct {
		OK bool `json:"ok"`
	}
	err = p.post(ctx, action, fields{"endpoint": p.endpoint, "skills": names, "version": "http-v1",
		"capacity": p.capacity, "running": running, "observed": observed}, &ack)
	if err != nil || !ack.OK {
		return errors.New("worker registration failed")
	}
	for _, id := range observed {
		p.started.Delete(id)
	}
	return nil
}

func (s *service) heartbeat(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	action := "register"
	for {
		if err := s.report(ctx, action); err != nil {
			log.Print("event=skill2api_heartbeat_failed")
		} else {
			action = "heartbeat"
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Resolve once per execution attempt, outside the store lock. Follow-up
// messages in the same attempt can finish even if Myna goes offline.
func (p *controlPlane) environment(ctx context.Context, v taskStatus) (map[string]string, error) {
	var env struct {
		Key string `json:"OPENAI_API_KEY"`
	}
	if p == nil {
		return nil, errors.New("worker authorization unavailable")
	}
	p.started.Store(v.RequestID, struct{}{})
	if p.post(ctx, "environment", fields{"request_id": v.RequestID, "uid": v.Owner}, &env) != nil || strings.TrimSpace(env.Key) == "" || strings.ContainsRune(env.Key, 0) {
		return nil, errors.New("worker authorization unavailable")
	}
	return map[string]string{"OPENAI_API_KEY": env.Key}, nil
}
