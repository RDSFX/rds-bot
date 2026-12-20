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
		VisionPrompt:   "自定义识图提示词",
		ChatProviders:  map[string]ProviderConfig{"vp": {BaseURL: "https://example.invalid"}},
		NoVisionModels: []NoVisionModel{{Provider: "chat", Model: "text-only"}},
		Default:        DefaultChannels{Vision: DefaultImage{Provider: "vp", Model: "vision-model"}},
	}
	var gotVisionSys string
	model := fakeModel{fn: func(_ context.Context, p Preset, msgs []Message) (Message, error) {
		if p.Model == "vision-model" {
			if len(msgs) > 0 && msgs[0].Role == "system" {
				gotVisionSys = textContent(msgs[0].Content)
			}
			return Message{Role: "assistant", Content: "一只猫在敲键盘"}, nil
		}
		return Message{Role: "assistant", Content: `{"action":"silent"}`}, nil
	}}
	b := &Bot{
		cfg:   cfg,
		agent: &Agent{Config: cfg, Model: model},
	}
	inc := Incoming{SelfID: "bot", Kind: "group", ChatID: "1", ID: "m1", Text: "看这个", Images: []string{"data:image/png;base64,AA=="}}
	out, direct, keepImg := b.prepareSocialImages(t.Context(), cfg, "bot:group:1", Preset{Provider: "chat", Model: "text-only"}, inc)
	if !strings.Contains(out.Text, "[图片解读]\n一只猫在敲键盘") || len(direct) != 0 || keepImg {
		t.Fatalf("expected image description in text, got text=%q direct=%d keepImg=%v", out.Text, len(direct), keepImg)
	}
	if gotVisionSys != "自定义识图提示词" {
		t.Fatalf("expected vision_prompt.md to be sent as system prompt, got %q", gotVisionSys)
	}

	var sawImagePart bool
	directModel := fakeModel{fn: func(_ context.Context, _ Preset, msgs []Message) (Message, error) {
		if parts, ok := msgs[1].Content.([]Part); ok && len(parts) == 2 && parts[1].ImageURL != nil {
			sawImagePart = true
		}
		return Message{Role: "assistant", Content: `{"action":"silent"}`}, nil
	}}
	inc2 := Incoming{SelfID: "bot", Kind: "group", ChatID: "1", ID: "m2", Text: "看看", Images: []string{"data:image/png;base64,AA=="}}
	_, direct2, keepImg2 := b.prepareSocialImages(t.Context(), cfg, "bot:group:1", Preset{Provider: "chat", Model: "omni"}, inc2)
	if len(direct2) != 1 || !keepImg2 {
		t.Fatalf("expected direct image pass, got len=%d keepImg=%v", len(direct2), keepImg2)
	}
	batch2 := socialBatch{Lines: []socialLine{{Number: 1, id: "m2", New: true, Text: "看看"}}, batchImages: direct2}
	_, status := (InteractionConfig{Budget: 8192, MaxChars: 80}).decide(t.Context(), directModel, Preset{Provider: "chat", Model: "omni"}, batch2)
	if status != "ok" || !sawImagePart {
		t.Fatalf("expected direct vision part, status=%s sawImagePart=%v", status, sawImagePart)
	}
}
