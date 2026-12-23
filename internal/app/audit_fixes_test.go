package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestParseOneBotNumericIDs(t *testing.T) {
	raw := json.RawMessage(`[
		{"type":"at","data":{"qq":1234567890}},
		{"type":"reply","data":{"id":9876543210}},
		{"type":"text","data":{"text":"你好"}}
	]`)
	msg, err := parseOneBot(oneBotEvent{
		PostType:    "message",
		MessageType: "group",
		SelfID:      1234567890,
		MessageID:   42,
		UserID:      111111,
		GroupID:     222222,
		Message:     raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !msg.Mention {
		t.Fatalf("expected Mention=true for numeric qq matching SelfID, got %+v", msg)
	}
	if msg.ReplyID != "9876543210" {
		t.Fatalf("expected ReplyID=9876543210, got %q", msg.ReplyID)
	}
}

func TestSocialUnmatchedMemeNoContradictorySubmitNudge(t *testing.T) {
	memesPath := filepath.Join(t.TempDir(), "memes.json")
	if err := os.WriteFile(memesPath, []byte(`[]`), 0644); err != nil {
		t.Fatal(err)
	}
	spec := AgentSpec{
		Name:   "social",
		Prompt: "测试人格",
		Config: AgentBasicConfig{MaxReplyChars: 80, ContextBytes: 16384, RequestSeconds: 5, MaxSteps: 4},
		Capabilities: AgentCapabilities{
			DecisionMode:   true,
			MoegirlSearch:  true,
			Memes:          true,
			MemeLookupGate: true,
		},
		MemesPath: memesPath,
	}
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "陌生新梗"}}}

	var prompts []string
	var calls int
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, msgs []Message, _ []ToolDefinition) (Message, error) {
		calls++
		prompts = append(prompts, textContent(msgs[len(msgs)-1].Content))
		return Message{Role: "assistant", Content: "我直接纯文本回复"}, nil
	}}
	reg := NewRegistry()
	_ = addTool(reg, socialMoegirlToolName, "moegirl", `{"type":"object","properties":{"query":{"type":"string"}}}`, func(context.Context, *toolTask, json.RawMessage) (ToolResult, error) {
		return ToolResult{Content: "未收录"}, nil
	})
	_, status := spec.Decide(t.Context(), model, Preset{Model: "social"}, batch, reg, Config{}, nil, nil)
	if status != "invalid" || calls != 2 {
		t.Fatalf("expected single lookup nudge then invalid (2 calls), got status=%s calls=%d prompts=%q", status, calls, prompts)
	}
	for _, p := range prompts {
		if strings.Contains(p, "立即调用 submit_decision") {
			t.Fatalf("unexpected contradictory submit_decision nudge when !lookedUp: %q", p)
		}
	}
}

func TestLogServerShutsDownImmediatelyWithActiveSSE(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	hub := NewLogHub(16)
	addr, err := StartLogServer(ctx, "127.0.0.1:0", hub)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		resp, reqErr := http.Get("http://" + addr + "/api/logs/stream")
		if reqErr != nil {
			done <- reqErr
			return
		}
		defer resp.Body.Close()
		buf := make([]byte, 128)
		for {
			_, rErr := resp.Body.Read(buf)
			if rErr != nil {
				done <- rErr
				return
			}
		}
	}()
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatal("SSE connection did not terminate promptly after context cancel")
	}
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("shutdown took too long: %v", elapsed)
	}
}

func TestSkillArgPathValidation(t *testing.T) {
	// Single-dash and double-dash path flags pointing outside workspace must be rejected.
	for _, args := range [][]string{
		{"-o=/etc/passwd"},
		{"--output=/tmp/out.png"},
		{"../secret.png"},
		{`C:\Windows\System32\cmd.exe`},
	} {
		if err := validateSkillArgs(args); err == nil {
			t.Fatalf("expected args %v to be rejected", args)
		}
	}
	// Free-text prompt values containing leading '/' or 'A:' must be allowed.
	for _, args := range [][]string{
		{"generate", "--prompt", "/help"},
		{"generate", "-p", "A: hello world"},
		{"generate", "--prompt=/start"},
		{"generate", "--output", "out.png"},
	} {
		if err := validateSkillArgs(args); err != nil {
			t.Fatalf("expected args %v to be allowed, got: %v", args, err)
		}
	}
}

func TestDisplayModelsEmptyManualFallsBack(t *testing.T) {
	dir := t.TempDir()
	idA := stableModelID("p1", "m-a")
	cfg := Config{
		Directory: dir,
		Models:    map[string]ModelInfo{idA: {ID: idA, Provider: "p1", Name: "m-a"}},
	}
	if err := writeListedModelsYAML(filepath.Join(dir, "listed_models.yaml"), cfg.Models); err != nil {
		t.Fatal(err)
	}
	// Empty manual file should fall back to listed_models.yaml.
	if err := os.WriteFile(filepath.Join(dir, "listed_models_manual.yaml"), []byte("# empty\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err := displayModelsFromConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != idA {
		t.Fatalf("expected fallback to listed_models.yaml, got %+v", got)
	}
}

func TestClipBounds(t *testing.T) {
	if got := clip("abc", 0); got != "" {
		t.Fatalf("clip(maxBytes=0) = %q", got)
	}
	if got := clip("abc", -5); got != "" {
		t.Fatalf("clip(maxBytes=-5) = %q", got)
	}
	long := strings.Repeat("你", 100)
	for _, limit := range []int{5, 10, 17, 50, 100} {
		got := clip(long, limit)
		if len(got) > limit {
			t.Fatalf("clip(limit=%d) len=%d > limit: %q", limit, len(got), got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("clip(limit=%d) produced invalid UTF-8: %q", limit, got)
		}
	}
}

func TestNightlyReviewRetainsLogsOnFailure(t *testing.T) {
	dir := t.TempDir()
	reviewPath := filepath.Join(dir, "02_nightly_review_prompt.md")
	memesPath := filepath.Join(dir, "memes.json")
	if err := os.WriteFile(reviewPath, []byte("review {{EXISTING_MEMES_JSON}} {{TODAY_CHAT_LOGS}}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(memesPath, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Agents: map[string]AgentSpec{
			"social": {
				Name:             "social",
				Capabilities:     AgentCapabilities{DecisionMode: true, Memes: true},
				ReviewPromptPath: reviewPath,
				MemesPath:        memesPath,
				Preset:           Preset{Provider: "p", Model: "m"},
			},
		},
	}
	key := dailyLogKey{agent: "social", session: "s1"}
	// Nil agent must not panic.
	nilBot := &Bot{cfg: cfg, logger: slog.Default(), dailySocialLogs: map[dailyLogKey][]string{key: {"line1"}}}
	nilBot.runNightlyReviewOnce(t.Context())
	if len(nilBot.dailySocialLogs[key]) != 1 {
		t.Fatalf("expected logs retained when agent is nil")
	}

	// Model error must restore logs.
	b := &Bot{
		cfg:             cfg,
		logger:          slog.Default(),
		agent:           &Agent{Model: fakeModel{fn: func(context.Context, Preset, []Message) (Message, error) { return Message{}, errors.New("boom") }}},
		dailySocialLogs: map[dailyLogKey][]string{key: {"line1", "line2"}},
	}
	b.runNightlyReviewOnce(t.Context())
	if got := b.dailySocialLogs[key]; len(got) != 2 || got[0] != "line1" || got[1] != "line2" {
		t.Fatalf("expected logs restored after failure, got %+v", got)
	}
}

func TestFinishSocialPartialDeliveryClassification(t *testing.T) {
	if got := deliveryErrStatus(&DeliveryError{Unknown: false, Err: errors.New("rejected")}); got != "failed" {
		t.Fatalf("expected failed, got %q", got)
	}
	if got := deliveryErrStatus(&DeliveryError{Unknown: true, Err: errors.New("timeout")}); got != "unknown" {
		t.Fatalf("expected unknown, got %q", got)
	}
	if got := deliveryErrStatus(errors.New("plain")); got != "unknown" {
		t.Fatalf("expected unknown for non-DeliveryError, got %q", got)
	}
}
