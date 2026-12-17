package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLogHubAndHTTPHandlers(t *testing.T) {
	hub := NewLogHub(3)
	hub.Emit(LogEvent{Source: "task", Title: "one"})
	hub.Emit(LogEvent{Source: "tool", Title: "two"})
	hub.Emit(LogEvent{Source: "social", Title: "three"})
	hub.Emit(LogEvent{Source: "command", Title: "four"})

	snaps := hub.Snapshot(0)
	if len(snaps) != 3 || snaps[0].Title != "two" || snaps[2].Title != "four" {
		t.Fatalf("unexpected ring snapshot: %+v", snaps)
	}

	h := hub.Handler()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "rds-bot 日志") {
		t.Fatalf("unexpected HTML response: %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/logs?after=2", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("unexpected API status: %d", rec.Code)
	}
	var got []LogEvent
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].ID != 3 || got[1].ID != 4 {
		t.Fatalf("unexpected filtered API logs: %+v", got)
	}
}

func TestSocialDecideFenceAndReason(t *testing.T) {
	v := InteractionConfig{Budget: 4096, MaxChars: 10}
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "hi"}}}

	fenced := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		return Message{Role: "assistant", Content: "```json\n{\"action\":\"say\",\"target\":1,\"text\":\"hello\"}\n```"}, nil
	}}
	d, status := v.decide(t.Context(), fenced, Preset{Model: "m"}, batch)
	if status != "ok" || d.Text != "hello" {
		t.Fatalf("expected ok for fenced json, got %s %+v", status, d)
	}

	badTarget := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		return Message{Role: "assistant", Content: `{"action":"say","target":99,"text":"hello"}`}, nil
	}}
	d, status = v.decide(t.Context(), badTarget, Preset{Model: "m"}, batch)
	if status != "invalid" || !strings.Contains(d.errDetail, "target=99") {
		t.Fatalf("expected invalid target reason, got %s %q", status, d.errDetail)
	}
}

func TestSocialKitMemesAndMerge(t *testing.T) {
	dir := t.TempDir()
	memesPath := filepath.Join(dir, "memes.json")
	if err := os.WriteFile(memesPath, []byte(`[{"keyword":"old","meaning":"m0","reply_style":"r0"}]`), 0644); err != nil {
		t.Fatal(err)
	}
	v := InteractionConfig{prompt: "静态人格", memesPath: memesPath, MaxChars: 80}
	if sys := v.system(); strings.Contains(sys, `"keyword":"old"`) {
		t.Fatalf("system prompt should stay static without memes: %s", sys)
	}
	matched, hitNew := matchedMemesForBatch(memesPath, socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "old joke"}}})
	if !hitNew || len(matched) != 1 || matched[0].Keyword != "old" {
		t.Fatalf("expected matched meme old, got matched=%+v hitNew=%v", matched, hitNew)
	}
	added, updated, _, err := mergeMemes(memesPath, []memeOp{
		{Action: "UPDATE", Keyword: "old", Meaning: "m1", ReplyStyle: "r1"},
		{Action: "ADD", Keyword: "new1", Meaning: "m2", ReplyStyle: "r2"},
		{Action: "ADD", Keyword: "new2", Meaning: "m3", ReplyStyle: "r3"},
	}, 2)
	if err != nil || added != 2 || updated != 1 {
		t.Fatalf("unexpected merge result: added=%d updated=%d err=%v", added, updated, err)
	}
	text := loadMemesText(memesPath)
	if strings.Contains(text, `"old"`) || !strings.Contains(text, `"new1"`) || !strings.Contains(text, `"new2"`) {
		t.Fatalf("expected cap=2 to keep newest 2 entries: %s", text)
	}
}

func TestSocialImageEnrichment(t *testing.T) {
	cfg := Config{
		ChatProviders:  map[string]ProviderConfig{"vp": {BaseURL: "https://example.invalid"}},
		NoVisionModels: []NoVisionModel{{Provider: "chat", Model: "text-only"}},
		Default:        DefaultChannels{Vision: DefaultImage{Provider: "vp", Model: "vision-model"}},
	}
	model := fakeModel{fn: func(_ context.Context, p Preset, msgs []Message) (Message, error) {
		if p.Model == "vision-model" {
			return Message{Role: "assistant", Content: "一只猫在敲键盘"}, nil
		}
		return Message{Role: "assistant", Content: `{"action":"silent"}`}, nil
	}}
	b := &Bot{
		cfg:   cfg,
		agent: &Agent{Config: cfg, Model: model},
	}
	room := &socialRoom{key: "bot:group:1", lines: []socialLine{{id: "m1"}}}
	batch := socialBatch{Lines: []socialLine{{Number: 1, id: "m1", New: true, Text: "看这个 [图片]", images: []string{"data:image/png;base64,AA=="}}}}
	b.enrichSocialImages(t.Context(), room, Preset{Provider: "chat", Model: "text-only"}, &batch)
	if !strings.Contains(batch.Lines[0].Text, "[图片内容: 一只猫在敲键盘]") {
		t.Fatalf("expected image description in text, got %q", batch.Lines[0].Text)
	}

	var sawImagePart bool
	directModel := fakeModel{fn: func(_ context.Context, _ Preset, msgs []Message) (Message, error) {
		if parts, ok := msgs[1].Content.([]Part); ok && len(parts) == 2 && parts[1].ImageURL != nil {
			sawImagePart = true
		}
		return Message{Role: "assistant", Content: `{"action":"silent"}`}, nil
	}}
	batch2 := socialBatch{Lines: []socialLine{{Number: 1, id: "m2", New: true, Text: " [图片]", images: []string{"data:image/png;base64,AA=="}}}}
	b.enrichSocialImages(t.Context(), room, Preset{Provider: "chat", Model: "omni"}, &batch2)
	_, status := (InteractionConfig{Budget: 8192, MaxChars: 80}).decide(t.Context(), directModel, Preset{Provider: "chat", Model: "omni"}, batch2)
	if status != "ok" || !sawImagePart {
		t.Fatalf("expected direct vision part, status=%s sawImagePart=%v", status, sawImagePart)
	}
}
