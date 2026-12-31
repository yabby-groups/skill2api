package main

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func newConfig() (config, error) {
	httpAddr := firstEnvDefault("SKILL2API_HTTP_ADDR", "127.0.0.1:8080")
	key := strings.TrimSpace(os.Getenv("SKILL2API_HTTP_API_KEY"))
	origins := map[string]bool{}
	if _, _, err := net.SplitHostPort(httpAddr); err != nil {
		return config{}, err
	}
	for _, raw := range strings.Split(os.Getenv("SKILL2API_FETCH_ALLOWED_ORIGINS"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		u, e := url.Parse(raw)
		if e != nil || !validFetchURL(u) || u.Path != "" || u.RawQuery != "" {
			return config{}, errors.New("invalid SKILL2API_FETCH_ALLOWED_ORIGINS")
		}
		origins[origin(u)] = true
	}
	root, err := filepath.Abs(strings.TrimSpace(os.Getenv("SKILL2API_OUTPUT_ROOT")))
	if err != nil || root == "." || strings.TrimSpace(os.Getenv("SKILL2API_OUTPUT_ROOT")) == "" {
		return config{}, errors.New("SKILL2API_OUTPUT_ROOT is required")
	}
	skills := strings.TrimSpace(os.Getenv("SKILL2API_SKILLS_DIR"))
	if skills == "" {
		skills = "skills"
	}
	// Video-generation skills can legitimately spend hours waiting on remote providers.
	timeout := envDuration("SKILL2API_CODEX_TIMEOUT_SECONDS", 6*time.Hour)
	if timeout <= 0 {
		return config{}, errors.New("SKILL2API_CODEX_TIMEOUT_SECONDS must be positive")
	}
	limit := envInt("SKILL2API_MAX_OUTPUT_BYTES", maxOutput)
	if limit < 1024 {
		limit = 1024
	}
	noProxy, err := strconv.ParseBool(firstEnvDefault("SKILL2API_CODEX_NO_PROXY", "false"))
	if err != nil {
		return config{}, errors.New("SKILL2API_CODEX_NO_PROXY must be true or false")
	}
	dockerEnabled, err := strconv.ParseBool(firstEnvDefault("SKILL2API_CODEX_DOCKER", "false"))
	if err != nil {
		return config{}, errors.New("SKILL2API_CODEX_DOCKER must be true or false")
	}
	debug, err := strconv.ParseBool(firstEnvDefault("SKILL2API_DEBUG", "false"))
	if err != nil || debug {
		return config{}, errors.New("SKILL2API_DEBUG must be false")
	}
	optDir := strings.TrimSpace(os.Getenv("SKILL2API_CODEX_DOCKER_OPT_DIR"))
	if dockerEnabled && optDir != "" {
		optDir, err = filepath.Abs(optDir)
		if err != nil {
			return config{}, fmt.Errorf("resolve SKILL2API_CODEX_DOCKER_OPT_DIR: %w", err)
		}
		info, statErr := os.Stat(optDir)
		if statErr != nil || !info.IsDir() {
			if statErr != nil {
				return config{}, fmt.Errorf("SKILL2API_CODEX_DOCKER_OPT_DIR must be an existing directory: %w", statErr)
			}
			return config{}, errors.New("SKILL2API_CODEX_DOCKER_OPT_DIR must be an existing directory")
		}
	}
	c := config{
		HTTPAddr:          httpAddr,
		APIKey:            key,
		FetchOrigins:      origins,
		OutputRoot:        root,
		SkillsDir:         skills,
		CodexBin:          firstEnvDefault("SKILL2API_CODEX_BIN", "codex"),
		CodexDocker:       dockerEnabled,
		CodexDockerBin:    firstEnvDefault("SKILL2API_CODEX_DOCKER_BIN", "docker"),
		CodexDockerImage:  firstEnvDefault("SKILL2API_CODEX_DOCKER_IMAGE", "lupino/sandbox-runner:latest"),
		CodexDockerOptDir: optDir,
		CodexNoProxy:      noProxy,
		Timeout:           timeout,
		MaxOutput:         limit,
	}
	if err := validateBYOK(c); err != nil {
		return config{}, err
	}
	c.byok, err = loadUserKeyAuth(os.Getenv("SKILL2API_BYOK_PRIVATE_KEY_FILE"))
	if err != nil {
		return config{}, err
	}
	return c, nil
}
func firstEnvDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
func envInt(key string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil {
		return fallback
	}
	return n
}
func envDuration(key string, fallback time.Duration) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil {
		return fallback
	}
	return time.Duration(n) * time.Second
}
