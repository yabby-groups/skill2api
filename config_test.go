package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfigCodexTimeoutOverride(t *testing.T) {
	configureWorker(t)
	t.Setenv("SKILL2API_CODEX_TIMEOUT_SECONDS", "28800")
	c, err := newConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.Timeout != 8*time.Hour {
		t.Fatalf("Codex timeout override = %s, want %s", c.Timeout, 8*time.Hour)
	}
}

func TestConfigCodexDocker(t *testing.T) {
	configureWorker(t)
	t.Setenv("SKILL2API_CODEX_DOCKER", "true")
	t.Setenv("SKILL2API_CODEX_DOCKER_BIN", "podman")
	t.Setenv("SKILL2API_CODEX_DOCKER_IMAGE", "registry.example/sandbox:1")
	c, err := newConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !c.CodexDocker || c.CodexDockerBin != "podman" || c.CodexDockerImage != "registry.example/sandbox:1" {
		t.Fatalf("unexpected Docker config: %#v", c)
	}
	t.Setenv("SKILL2API_CODEX_DOCKER", "invalid")
	if _, err := newConfig(); err == nil || !strings.Contains(err.Error(), "SKILL2API_CODEX_DOCKER") {
		t.Fatalf("invalid Docker setting error = %v", err)
	}
}

func TestConfigCodexDockerOptDir(t *testing.T) {
	configureWorker(t)
	t.Setenv("SKILL2API_CODEX_DOCKER", "true")
	optDir := t.TempDir()
	t.Setenv("SKILL2API_CODEX_DOCKER_OPT_DIR", optDir)
	c, err := newConfig()
	if err != nil {
		t.Fatal(err)
	}
	if c.CodexDockerOptDir != optDir {
		t.Fatalf("Docker opt directory = %q, want %q", c.CodexDockerOptDir, optDir)
	}
	t.Setenv("SKILL2API_CODEX_DOCKER_OPT_DIR", filepath.Join(optDir, "missing"))
	if _, err := newConfig(); err == nil || !strings.Contains(err.Error(), "SKILL2API_CODEX_DOCKER_OPT_DIR") {
		t.Fatalf("invalid Docker opt directory error = %v", err)
	}
}
