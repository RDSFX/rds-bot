package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	spec := AgentSpec{
		Name:         "social",
		Config:       AgentBasicConfig{ContextBytes: 4096, MaxReplyChars: 10},
		Capabilities: AgentCapabilities{DecisionMode: true},
	}
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "hi"}}}

	fenced := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		return Message{Role: "assistant", Content: "```json\n{\"action\":\"say\",\"target\":1,\"text\":\"hello\"}\n```"}, nil
	}}
	d, status := spec.Decide(t.Context(), fenced, Preset{Model: "m"}, batch, nil, Config{}, nil, nil)
	if status != "ok" || d.Text != "hello" {
		t.Fatalf("expected ok for fenced json, got %s %+v", status, d)
	}

	badTarget := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		return Message{Role: "assistant", Content: `{"action":"say","target":99,"text":"hello"}`}, nil
	}}
	d, status = spec.Decide(t.Context(), badTarget, Preset{Model: "m"}, batch, nil, Config{}, nil, nil)
	if status != "invalid" || !strings.Contains(d.errDetail, "target=99") {
		t.Fatalf("expected invalid target reason, got %s %q", status, d.errDetail)
	}
}

func TestSocialKitMemesAndMerge(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, _, _, err := store.MergeMemes("social", []memeOp{{Action: "ADD", Keyword: "old", Meaning: "m0", ReplyStyle: "r0"}}, maxMemeEntries); err != nil {
		t.Fatal(err)
	}
	spec := AgentSpec{Name: "social", Prompt: "静态人格", Config: AgentBasicConfig{MaxReplyChars: 80}, Capabilities: AgentCapabilities{DecisionMode: true, Memes: true}}
	if sys := spec.DecisionSystemPrompt(nil); strings.Contains(sys, `"keyword":"old"`) {
		t.Fatalf("system prompt should stay static without memes: %s", sys)
	}
	entries, err := store.ListMemes("social")
	if err != nil {
		t.Fatal(err)
	}
	matched, hitNew := matchMemesInLines(entries, []socialLine{{Number: 1, New: true, Text: "old joke"}})
	if !hitNew || len(matched) != 1 || matched[0].Keyword != "old" {
		t.Fatalf("expected matched meme old, got matched=%+v hitNew=%v", matched, hitNew)
	}
	added, updated, _, err := store.MergeMemes("social", []memeOp{
		{Action: "UPDATE", Keyword: "old", Meaning: "m1", ReplyStyle: "r1"},
		{Action: "ADD", Keyword: "new1", Meaning: "m2", ReplyStyle: "r2"},
		{Action: "ADD", Keyword: "new2", Meaning: "m3", ReplyStyle: "r3"},
	}, 2)
	if err != nil || added != 2 || updated != 1 {
		t.Fatalf("unexpected merge result: added=%d updated=%d err=%v", added, updated, err)
	}
	text, err := store.ListMemesJSON("social")
	if err != nil {
		t.Fatal(err)
	}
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
	spec := AgentSpec{Name: "social", Capabilities: AgentCapabilities{DecisionMode: true, Vision: true}, Config: AgentBasicConfig{ContextBytes: 8192, MaxReplyChars: 80}}
	inc := Incoming{SelfID: "bot", Kind: "group", ChatID: "1", ID: "m1", Text: "看这个", Images: []string{"data:image/png;base64,AA=="}}
	prep, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: spec, Preset: Preset{Provider: "chat", Model: "text-only"}, Incoming: inc, Strict: false, Model: model, LogSource: "social",
	})
	if err != nil || !strings.Contains(prep.Incoming.Text, "[图片解读]\n一只猫在敲键盘") || len(prep.DirectImages) != 0 || prep.KeepHasImage {
		t.Fatalf("expected image description in text, got text=%q direct=%d keepImg=%v err=%v", prep.Incoming.Text, len(prep.DirectImages), prep.KeepHasImage, err)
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
	prep2, _ := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: spec, Preset: Preset{Provider: "chat", Model: "omni"}, Incoming: inc2, Strict: false, Model: directModel, LogSource: "social",
	})
	if len(prep2.DirectImages) != 1 || !prep2.KeepHasImage {
		t.Fatalf("expected direct image pass, got len=%d keepImg=%v", len(prep2.DirectImages), prep2.KeepHasImage)
	}
	batch2 := socialBatch{Lines: []socialLine{{Number: 1, id: "m2", New: true, Text: "看看"}}, batchImages: prep2.DirectImages}
	_, status := spec.Decide(t.Context(), directModel, Preset{Provider: "chat", Model: "omni"}, batch2, nil, cfg, nil, nil)
	if status != "ok" || !sawImagePart {
		t.Fatalf("expected direct vision part, status=%s sawImagePart=%v", status, sawImagePart)
	}
}
