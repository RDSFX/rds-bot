package app

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func TestShortURLBatchAndSearchEnrich(t *testing.T) {
	r := NewRegistry()
	if err := RegisterBuiltinTools(r); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	res, err := invoke(ctx, r, shortURLToolName, `{"action":"encode","urls":["https://a.example.com/1","https://b.example.com/2"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Content, "https://a.example.com/1") || !strings.Contains(res.Content, "https://b.example.com/2") {
		t.Fatalf("unexpected batch output: %s", res.Content)
	}
	enriched := enrichSearchWithShortCodes(ctx, `{"results":[{"url":"https://c.example.com/x?p=1"}]}`)
	if !strings.Contains(enriched, "[可用短码]") || !strings.Contains(enriched, "https://c.example.com/x?p=1") {
		t.Fatalf("unexpected enriched output: %s", enriched)
	}
}

func TestVisionCacheHit(t *testing.T) {
	var calls atomic.Int32
	model := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		n := calls.Add(1)
		return Message{Role: "assistant", Content: strings.Repeat("描述", int(n))}, nil
	}}
	vp := Preset{Provider: "vp", Model: "vision-cache-test"}
	imgs := []string{"data:image/png;base64,UNIQUE_TEST_IMAGE_123"}
	d1, hit1, err := cachedVisionComplete(t.Context(), nil, model, vp, "sys", "这是什么", imgs)
	if err != nil || hit1 || d1 == "" {
		t.Fatalf("first call failed: d1=%q hit=%v err=%v", d1, hit1, err)
	}
	d2, hit2, err := cachedVisionComplete(t.Context(), nil, model, vp, "sys", "这是什么", imgs)
	if err != nil || !hit2 || d2 != d1 {
		t.Fatalf("expected cache hit, got d2=%q hit=%v err=%v", d2, hit2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 model call, got %d", calls.Load())
	}
	_, hit3, err := cachedVisionComplete(t.Context(), nil, model, vp, "sys", "什么颜色", imgs)
	if err != nil || hit3 || calls.Load() != 2 {
		t.Fatalf("expected cache miss for different question, hit=%v calls=%d err=%v", hit3, calls.Load(), err)
	}
}

func TestMemeDeleteAndCommand(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, _, _, err := store.MergeMemes("social", []memeOp{
		{Action: "ADD", Keyword: "老梗", Meaning: "测试含义", ReplyStyle: "测试接话"},
		{Action: "ADD", Keyword: "新梗", Meaning: "新含义", ReplyStyle: "新接话"},
	}, maxMemeEntries); err != nil {
		t.Fatal(err)
	}
	b := &Bot{
		store: store,
		cfg: Config{Agents: map[string]AgentSpec{
			"social": {Name: "social", Capabilities: AgentCapabilities{Memes: true}},
		}},
	}
	out, err := b.memeCommand("group", "g1", "list")
	if err != nil || !strings.Contains(out, "老梗") || !strings.Contains(out, "新梗") {
		t.Fatalf("unexpected list output: %q err=%v", out, err)
	}
	out, err = b.memeCommand("group", "g1", "del 老梗")
	if err != nil || !strings.Contains(out, "已删除梗: 老梗") {
		t.Fatalf("unexpected del output: %q err=%v", out, err)
	}
	text, err := store.ListMemesJSON("social")
	if err != nil || strings.Contains(text, "老梗") || !strings.Contains(text, "新梗") {
		t.Fatalf("unexpected memes table after delete: %s (err=%v)", text, err)
	}
}

func TestShortURLTool(t *testing.T) {
	r := NewRegistry()
	if err := RegisterBuiltinTools(r); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rawURL := "https://example.com/articles/2026/12/deep-dive?utm_source=test"

	res1, err := invoke(ctx, r, shortURLToolName, `{"action":"encode","url":"`+rawURL+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	res2, err := invoke(ctx, r, shortURLToolName, `{"action":"encode","url":"`+rawURL+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if res1.Content != res2.Content {
		t.Fatalf("expected deterministic short code, got %q vs %q", res1.Content, res2.Content)
	}

	var code string
	for _, line := range strings.Split(res1.Content, "\n") {
		if strings.HasPrefix(line, "短码: ") {
			code = strings.TrimSpace(strings.TrimPrefix(line, "短码: "))
			break
		}
	}
	if !strings.HasPrefix(code, "u") || len(code) != 7 {
		t.Fatalf("unexpected short code %q", code)
	}

	decoded, err := invoke(ctx, r, shortURLToolName, `{"action":"decode","code":"#`+code+`"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(decoded.Content, rawURL) {
		t.Fatalf("expected %q in %q", rawURL, decoded.Content)
	}

	if _, err := invoke(ctx, r, shortURLToolName, `{"action":"encode","url":"ftp://example.com"}`); err == nil {
		t.Fatal("expected invalid scheme error")
	}
	if _, err := invoke(ctx, r, shortURLToolName, `{"action":"decode","code":"u000000"}`); err == nil {
		t.Fatal("expected not found error")
	}
}

func TestSplitTextParagraphBoundary(t *testing.T) {
	text := "第一段内容比较长需要被保留完整\n\n第二段内容紧随其后同样需要完整"
	chunks := splitText(text, 20)
	if len(chunks) != 2 {
		t.Fatalf("got %d chunks: %#v", len(chunks), chunks)
	}
	if chunks[0] != "第一段内容比较长需要被保留完整" || chunks[1] != "第二段内容紧随其后同样需要完整" {
		t.Fatalf("unexpected chunks: %#v", chunks)
	}
}
