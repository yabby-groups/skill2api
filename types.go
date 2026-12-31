package main

import (
	"context"
	"sync"
	"time"
)

const (
	maxOutput         = 64 * 1024
	maxSkillName      = 128
	retentionAge      = 24 * time.Hour
	stdoutLogName     = "stdout.log"
	stderrLogName     = "stderr.log"
	maxInputTailBytes = 16 * 1024
	dockerSkillsDir   = "/skill2api/skills"
	dockerCodexConfig = `sandbox_mode = "danger-full-access"
model_provider = "huabot"
model = "gpt-6-luna"

[model_providers.huabot]
name = "Huabot API"
base_url = "https://api.huabot.com/v1"
wire_api = "responses"
env_key = "OPENAI_API_KEY"
supports_websockets = false

[projects."/workspace"]
trust_level = "trusted"
`
)

type generateRequest struct {
	createdAt   string
	RequestID   string            `json:"request_id"`
	SkillName   string            `json:"skill_name"`
	OutputDir   string            `json:"output_dir"`
	Prompt      string            `json:"prompt"`
	Environment map[string]string `json:"environment,omitempty"`
	Model       string            `json:"model,omitempty"`
}

type resumeRequest struct {
	RequestID   string            `json:"request_id"`
	Answer      string            `json:"answer"`
	Instruction string            `json:"instruction"`
	Environment map[string]string `json:"environment,omitempty"`
}

type cleanupResponse struct {
	RequestID string `json:"request_id"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	retryAt   time.Time
}

type taskStatus struct {
	KeyTag        string        `json:"key_tag,omitempty"`
	Prompt        string        `json:"prompt,omitempty"`
	Messages      []taskMessage `json:"messages,omitempty"`
	Transferring  bool          `json:"transferring,omitempty"`
	TransferError string        `json:"transfer_error,omitempty"`
	RequestID     string        `json:"request_id"`
	Status        string        `json:"status"`
	CreatedAt     string        `json:"created_at"`
	StartedAt     string        `json:"started_at"`
	FinishedAt    string        `json:"finished_at"`
	UpdatedAt     string        `json:"updated_at"`
	SkillName     string        `json:"skill_name"`
	Model         string        `json:"model,omitempty"`
	OutputDir     string        `json:"output_dir"`
	Files         []string      `json:"files"`
	Error         string        `json:"error"`
	Phase         string        `json:"phase,omitempty"`
	Question      string        `json:"question,omitempty"`
	Options       []string      `json:"options,omitempty"`
	SessionID     string        `json:"session_id,omitempty"`
}

type config struct {
	byok              *userKeyAuth
	HTTPAddr, APIKey  string
	FetchOrigins      map[string]bool
	stream            *codexStream
	logDir            string
	OutputRoot        string
	SkillsDir         string
	CodexBin          string
	CodexDocker       bool
	CodexDockerBin    string
	CodexDockerImage  string
	CodexDockerOptDir string
	CodexNoProxy      bool
	Timeout           time.Duration
	MaxOutput         int
}

type statusStore struct {
	httpTimers map[string]*time.Timer
	readers    map[string]int
	stopping   map[string]bool
	root       string
	eventsMu   sync.Mutex
	mu         sync.Mutex
}

type taskManager struct {
	mu        sync.Mutex
	transfers chan struct{}
	cancels   map[string]context.CancelFunc
}

func newTaskManager() *taskManager {
	return &taskManager{transfers: make(chan struct{}, 8), cancels: make(map[string]context.CancelFunc)}
}

func (m *taskManager) register(id string, cancel context.CancelFunc) {
	m.mu.Lock()
	m.cancels[id] = cancel
	m.mu.Unlock()
}

func (m *taskManager) unregister(id string) {
	m.mu.Lock()
	delete(m.cancels, id)
	m.mu.Unlock()
}

func (m *taskManager) cancel(id string) {
	m.mu.Lock()
	cancel := m.cancels[id]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
