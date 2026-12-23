package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeTestGIFBytes(size int) []byte {
	header := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	if size <= len(header) {
		return header
	}
	buf := make([]byte, size)
	copy(buf, header[:len(header)-1])
	buf[len(buf)-1] = ';'
	return buf
}

func makeTestPNGBytes(size int) []byte {
	header := []byte("\x89PNG\r\n\x1a\n")
	if size <= len(header) {
		return header
	}
	buf := make([]byte, size)
	copy(buf, header)
	return buf
}

func TestGIFDirectPassthroughAndSizeLimits(t *testing.T) {
	sixMiB := 6 * 1024 * 1024
	gifBytes := makeTestGIFBytes(sixMiB)
	pngBytes := makeTestPNGBytes(sixMiB)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big.gif":
			_, _ = w.Write(gifBytes)
		case "/big.png":
			_, _ = w.Write(pngBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	agent := &Agent{HTTP: srv.Client()}

	// 1. HTTP download: 6 MiB GIF passes directly without transcoding.
	got, err := agent.prepareImages(t.Context(), Incoming{Images: []string{srv.URL + "/big.gif"}})
	if err != nil {
		t.Fatalf("expected 6 MiB GIF to succeed, got %v", err)
	}
	wantPrefix := "data:image/gif;base64,"
	if len(got.Images) != 1 || !strings.HasPrefix(got.Images[0], wantPrefix) {
		t.Fatalf("expected direct GIF data URI, got prefix %q", got.Images[0][:min(40, len(got.Images[0]))])
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got.Images[0], wantPrefix))
	if err != nil || !bytes.Equal(decoded, gifBytes) {
		t.Fatalf("expected exact GIF bytes preserved without transcoding, err=%v len=%d", err, len(decoded))
	}

	// 2. Existing GIF Data URI >7 MiB (6 MiB raw -> ~8 MiB base64) passes directly.
	got2, err := agent.prepareImages(t.Context(), Incoming{Images: []string{got.Images[0]}})
	if err != nil || len(got2.Images) != 1 || got2.Images[0] != got.Images[0] {
		t.Fatalf("expected existing 6 MiB GIF data URI to pass, err=%v", err)
	}

	// 3. HTTP download: 6 MiB PNG still rejected (>5 MiB).
	if _, err := agent.prepareImages(t.Context(), Incoming{Images: []string{srv.URL + "/big.png"}}); err == nil {
		t.Fatal("expected 6 MiB PNG to be rejected")
	}

	// 4. Local file: 6 MiB GIF succeeds, 6 MiB PNG rejected.
	dir := t.TempDir()
	gifPath := filepath.Join(dir, "anim.gif")
	pngPath := filepath.Join(dir, "big.png")
	if err := os.WriteFile(gifPath, gifBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pngPath, pngBytes, 0600); err != nil {
		t.Fatal(err)
	}
	uri, err := readLocalImage(gifPath)
	if err != nil || !strings.HasPrefix(uri, wantPrefix) {
		t.Fatalf("expected local 6 MiB GIF to succeed, err=%v", err)
	}
	if _, err := readLocalImage(pngPath); err == nil {
		t.Fatal("expected local 6 MiB PNG to be rejected")
	}

	// 5. Base64 imageDataURI: 6 MiB GIF succeeds, 6 MiB PNG rejected, >20 MiB GIF rejected.
	gifB64 := base64.StdEncoding.EncodeToString(gifBytes)
	uri, err = imageDataURI(gifB64)
	if err != nil || !strings.HasPrefix(uri, wantPrefix) {
		t.Fatalf("expected base64 6 MiB GIF to succeed, err=%v", err)
	}
	pngB64 := base64.StdEncoding.EncodeToString(pngBytes)
	if _, err := imageDataURI(pngB64); err == nil {
		t.Fatal("expected base64 6 MiB PNG to be rejected")
	}
	oversizeGIF := makeTestGIFBytes(maxGIFImageBytes + 1)
	if _, _, err := readImageBytes(bytes.NewReader(oversizeGIF)); err == nil {
		t.Fatal("expected >20 MiB GIF to be rejected by readImageBytes")
	}
	oversizeB64 := base64.StdEncoding.EncodeToString(oversizeGIF)
	if _, err := imageDataURI(oversizeB64); err == nil {
		t.Fatal("expected >20 MiB GIF to be rejected by imageDataURI")
	}
}

func TestVisionTriggerLogs(t *testing.T) {
	gifURI := "data:image/gif;base64," + base64.StdEncoding.EncodeToString(makeTestGIFBytes(64))
	hub := NewLogHub(64)

	var seenBeforeComplete bool
	model := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		// Verify trigger log was already emitted BEFORE the model call returns.
		for _, ev := range hub.Snapshot(0) {
			if strings.HasPrefix(ev.Title, "触发识图") || ev.Title == "触发社交识图" {
				seenBeforeComplete = true
			}
		}
		return Message{Role: "assistant", Content: "一只跳舞的猫 GIF"}, nil
	}}

	cfg := Config{
		ChatProviders:  map[string]ProviderConfig{"p": {BaseURL: "https://example.com"}},
		Default:        DefaultChannels{Vision: DefaultImage{Provider: "p", Model: "v-model"}},
		NoVisionModels: []NoVisionModel{{Provider: "p", Model: "text-only"}},
	}
	taskSpec := AgentSpec{Name: "task", Capabilities: AgentCapabilities{Vision: true}}
	// 1. Task auto-vision logs trigger before completion.
	prep, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: taskSpec, Preset: Preset{Provider: "p", Model: "text-only"},
		Incoming: Incoming{SelfID: "bot", Kind: "group", ChatID: "g1", Text: "看看这图", Images: []string{gifURI}},
		Strict:   true, Model: model, EmitLog: hub.Emit, TaskID: 42, LogSource: "task",
	})
	if err != nil {
		t.Fatalf("PrepareInputMedia auto-vision failed: %v", err)
	}
	if !seenBeforeComplete {
		t.Fatal("expected trigger log to be emitted before vision model call completed")
	}
	if !strings.Contains(prep.Incoming.Text, "一只跳舞的猫 GIF") {
		t.Fatalf("unexpected auto-vision output: %s", prep.Incoming.Text)
	}
	events := hub.Snapshot(0)
	if len(events) < 2 || events[0].Title != "触发识图（auto）" || events[1].Title != "识图完成" {
		t.Fatalf("unexpected auto-vision events: %+v", events)
	}
	if events[0].TaskID != 42 || events[0].Meta["mimes"] != "image/gif" {
		t.Fatalf("unexpected auto-vision meta: %+v", events[0])
	}

	// 2. understand_image tool logs trigger and completion.
	if _, err := prep.VisionFn(t.Context(), "什么动物"); err != nil {
		t.Fatalf("understand_image failed: %v", err)
	}
	events = hub.Snapshot(events[len(events)-1].ID)
	if len(events) != 2 || events[0].Title != "触发识图（understand_image）" || events[1].Title != "识图完成" {
		t.Fatalf("unexpected tool vision events: %+v", events)
	}

	// 3. Native vision model logs direct pass.
	lastID := events[len(events)-1].ID
	if _, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: taskSpec, Preset: Preset{Provider: "p", Model: "native-vl"},
		Incoming: Incoming{SelfID: "bot", Kind: "group", ChatID: "g1", Text: "直传", Images: []string{gifURI}},
		Strict:   true, Model: model, EmitLog: hub.Emit, TaskID: 42, LogSource: "task",
	}); err != nil {
		t.Fatalf("PrepareInputMedia native failed: %v", err)
	}
	events = hub.Snapshot(lastID)
	if len(events) != 1 || events[0].Title != "触发图片直传" || events[0].Meta["mimes"] != "image/gif" {
		t.Fatalf("unexpected direct-pass events: %+v", events)
	}

	// 4. Social vision logs trigger before completion.
	seenBeforeComplete = false
	socialHub := NewLogHub(64)
	socialModel := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		for _, ev := range socialHub.Snapshot(0) {
			if ev.Title == "触发社交识图" {
				seenBeforeComplete = true
			}
		}
		return Message{Role: "assistant", Content: "群友发了跳舞猫动图"}, nil
	}}
	socialSpec := AgentSpec{Name: "social", Capabilities: AgentCapabilities{DecisionMode: true, Vision: true}}
	_, _ = PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: socialSpec, Preset: Preset{Provider: "p", Model: "text-only"},
		Incoming: Incoming{SelfID: "bot", Kind: "group", ChatID: "g1", ID: "m1", Text: "哈哈", Images: []string{gifURI}},
		Strict:   false, Model: socialModel, EmitLog: socialHub.Emit, LogSource: "social",
	})
	if !seenBeforeComplete {
		t.Fatal("expected social vision trigger log before model call completed")
	}
	sEvents := socialHub.Snapshot(0)
	if len(sEvents) != 2 || sEvents[0].Title != "触发社交识图" || sEvents[1].Title != "社交识图" {
		t.Fatalf("unexpected social vision events: %+v", sEvents)
	}
	if sEvents[0].Meta["mimes"] != "image/gif" {
		t.Fatalf("unexpected social trigger meta: %+v", sEvents[0])
	}
}

func TestVisionSecondsIndependentTimeout(t *testing.T) {
	// Default fallback is 90s when VisionSeconds is unset.
	var empty Config
	if got := empty.visionTimeout(); got != 90*time.Second {
		t.Fatalf("default visionTimeout = %v, want 90s", got)
	}

	cfg := Config{
		ChatProviders:  map[string]ProviderConfig{"p": {BaseURL: "https://example.com"}},
		Default:        DefaultChannels{Vision: DefaultImage{Provider: "p", Model: "v-model"}},
		NoVisionModels: []NoVisionModel{{Provider: "p", Model: "text-only"}},
	}
	cfg.Limits.RequestSeconds = 1
	cfg.Limits.VisionSeconds = 2

	// Verify understand_image tool registration uses vision_seconds.
	spec := AgentSpec{Name: "task", Capabilities: AgentCapabilities{Vision: true}}
	reg, err := BuildAgentRegistry(cfg, spec, nil, CapabilityDeps{})
	if err != nil {
		t.Fatal(err)
	}
	if tool, ok := reg.tools["understand_image"]; !ok || tool.Timeout != 2*time.Second {
		t.Fatalf("understand_image timeout = %v, want 2s", tool.Timeout)
	}

	// Verify runVision enforces vision_seconds (1s) independently of parent context.
	cfg.Limits.VisionSeconds = 1
	var deadlineRemaining time.Duration
	model := fakeModel{fn: func(ctx context.Context, _ Preset, _ []Message) (Message, error) {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Error("expected vision context to have a deadline")
		} else {
			deadlineRemaining = time.Until(dl)
		}
		return Message{Role: "assistant", Content: "ok"}, nil
	}}
	gifURI := "data:image/gif;base64," + base64.StdEncoding.EncodeToString(makeTestGIFBytes(48))
	if _, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: spec, Preset: Preset{Provider: "p", Model: "text-only"},
		Incoming: Incoming{SelfID: "bot", Kind: "group", ChatID: "g1", Text: "hi", Images: []string{gifURI}},
		Strict:   true, Model: model,
	}); err != nil {
		t.Fatalf("prepareTask failed: %v", err)
	}
	if deadlineRemaining <= 0 || deadlineRemaining > 1500*time.Millisecond {
		t.Fatalf("unexpected task vision deadline remaining: %v", deadlineRemaining)
	}

	// Verify social vision enforces vision_seconds independently of social request_seconds.
	deadlineRemaining = 0
	socialSpec := AgentSpec{Name: "social", Capabilities: AgentCapabilities{DecisionMode: true, Vision: true}}
	_, _ = PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: socialSpec, Preset: Preset{Provider: "p", Model: "text-only"},
		Incoming: Incoming{SelfID: "bot", Kind: "group", ChatID: "g1", ID: "m1", Images: []string{gifURI}},
		Strict:   false, Model: model, LogSource: "social",
	})
	if deadlineRemaining <= 0 || deadlineRemaining > 1500*time.Millisecond {
		t.Fatalf("unexpected social vision deadline remaining: %v", deadlineRemaining)
	}
}
