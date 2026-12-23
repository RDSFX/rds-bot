package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

type fakeModel struct {
	fn func(context.Context, Preset, []Message) (Message, error)
}

func (m fakeModel) Complete(ctx context.Context, p Preset, msgs []Message, _ []ToolDefinition) (Message, error) {
	return m.fn(ctx, p, msgs)
}

type sentMessage struct {
	Text   string
	Source Incoming
}
type fakeTransport struct {
	sent       chan sentMessage
	mu         sync.Mutex
	sendErr    error
	quote      QuotedMessage
	quoteErr   error
	quoteCalls int
}

func (f *fakeTransport) Send(ctx context.Context, m Incoming, text string, a *Attachment) (string, error) {
	f.mu.Lock()
	err := f.sendErr
	f.mu.Unlock()
	if err != nil {
		return "", err
	}
	select {
	case f.sent <- sentMessage{text, m}:
		return fmt.Sprintf("reply-%s-%s", m.ID, text), nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
func (f *fakeTransport) Quote(context.Context, Incoming) (QuotedMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.quoteCalls++
	return f.quote, f.quoteErr
}
func testConfig() Config {
	c := Config{DefaultModelID: "one", Presets: map[string]Preset{
		"one": {Model: "one"},
		"two": {Model: "two"},
	}}
	c.Models = map[string]ModelInfo{"one": {ID: "one", Provider: "test", Name: "one"}, "two": {ID: "two", Provider: "test", Name: "two"}}
	c.Access.Private = true
	c.Access.Groups = []string{"group"}
	c.Access.Admins = []string{"admin"}
	c.Limits.Concurrency = 2
	c.Limits.Queue = 4
	c.Limits.Pending = 20
	c.Limits.Sessions = 10
	c.Limits.TurnSeconds = 5
	c.Limits.RequestSeconds = 3
	c.Limits.Steps = 3
	c.Limits.InputBytes = 16000
	c.Limits.ToolBytes = 16000
	c.Limits.ContextBytes = 128 * 1024
	c.Agents = map[string]AgentSpec{
		"task": {
			Name:   "task",
			Prompt: "system",
			Capabilities: AgentCapabilities{
				Quote:            true,
				Audio:            true,
				Vision:           true,
				WebSearch:        true,
				WebFetch:         true,
				CurrentTime:      true,
				ShortURL:         true,
				RecallToolResult: true,
				ReadSkill:        true,
				FileTools:        true,
				AttachFile:       true,
				RunSkill:         true,
				Shell:            true,
			},
		},
	}
	c.Routing = AgentRouting{Private: "task", Mention: "task"}
	return c
}
func setupBot(t *testing.T, c Config, model fakeModel) (*Bot, *Store, *fakeTransport) {
	t.Helper()
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	transport := &fakeTransport{sent: make(chan sentMessage, 40)}
	tools := NewRegistry()
	if err = RegisterBuiltinTools(tools); err != nil {
		t.Fatal(err)
	}
	agent := &Agent{Config: c, Store: store, Tools: tools, Model: model, HTTP: http.DefaultClient}
	bot := NewBot(c, store, transport, agent, slog.New(slog.NewTextHandler(io.Discard, nil)))
	bot.Start(context.Background())
	t.Cleanup(func() { bot.Stop(); store.Close() })
	return bot, store, transport
}
func input(id, text string) Incoming {
	return Incoming{SelfID: "bot", ID: id, Kind: "private", ChatID: "user", UserID: "user", Name: "User", Text: text}
}
func receive(t *testing.T, b *Bot, m Incoming) {
	t.Helper()
	if err := b.Receive(m); err != nil {
		t.Fatal(err)
	}
}
func awaitSent(t *testing.T, f *fakeTransport) sentMessage {
	t.Helper()
	select {
	case s := <-f.sent:
		return s
	case <-time.After(3 * time.Second):
		t.Fatal("waiting for send")
		return sentMessage{}
	}
}
func waitFor(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if check() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition timeout")
}
func TestModelSwitchQueuedAndDedupe(t *testing.T) {
	started := make(chan string, 10)
	release := make(chan struct{})
	model := fakeModel{fn: func(ctx context.Context, p Preset, _ []Message) (Message, error) {
		started <- p.Model
		if p.Model == "one" {
			select {
			case <-release:
			case <-ctx.Done():
				return Message{}, ctx.Err()
			}
		}
		return Message{Role: "assistant", Content: p.Model}, nil
	}}
	bot, store, transport := setupBot(t, testConfig(), model)
	first := input("1", "first")
	receive(t, bot, first)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("model did not start")
	}
	receive(t, bot, first)
	receive(t, bot, input("2", "/provider two"))
	receive(t, bot, input("3", "second"))
	close(release)
	if got := awaitSent(t, transport).Text; got != "one" {
		t.Fatal(got)
	}
	if got := awaitSent(t, transport).Text; !strings.Contains(got, "two") {
		t.Fatal(got)
	}
	if got := awaitSent(t, transport).Text; got != "two" {
		t.Fatal(got)
	}
	var count int
	if err := store.db.QueryRow("SELECT count(*) FROM tasks").Scan(&count); err != nil || count != 3 {
		t.Fatalf("count=%d err=%v", count, err)
	}
}
func TestResetCancelsAndClearsQueue(t *testing.T) {
	started := make(chan struct{})
	var once sync.Once
	model := fakeModel{fn: func(ctx context.Context, _ Preset, msgs []Message) (Message, error) {
		if strings.Contains(textContent(msgs[len(msgs)-1].Content), "block") {
			once.Do(func() { close(started) })
			<-ctx.Done()
			return Message{}, ctx.Err()
		}
		if len(msgs) != 2 {
			t.Errorf("new session contains history: %d", len(msgs))
		}
		return Message{Role: "assistant", Content: "fresh"}, nil
	}}
	bot, store, f := setupBot(t, testConfig(), model)
	receive(t, bot, input("1", "block"))
	<-started
	receive(t, bot, input("2", "queued"))
	receive(t, bot, input("3", "/new"))
	receive(t, bot, input("4", "fresh"))
	if got := awaitSent(t, f).Text; !strings.Contains(got, "新会话") {
		t.Fatal(got)
	}
	if got := awaitSent(t, f).Text; got != "fresh" {
		t.Fatal(got)
	}
	var status string
	if err := store.db.QueryRow("SELECT status FROM tasks WHERE dedupe=$1", input("2", "").Dedupe()).Scan(&status); err != nil || status != "cancelled" {
		t.Fatalf("%s %v", status, err)
	}
	g, _, err := store.Session(input("1", "").Key(), "one")
	if err != nil || g != 2 {
		t.Fatalf("generation %d %v", g, err)
	}
}
func TestGroupIdentityPermissionsAndIsolation(t *testing.T) {
	var mu sync.Mutex
	var snapshots [][]Message
	model := fakeModel{fn: func(_ context.Context, _ Preset, msgs []Message) (Message, error) {
		mu.Lock()
		snapshots = append(snapshots, msgs)
		mu.Unlock()
		return Message{Role: "assistant", Content: "ok"}, nil
	}}
	bot, _, f := setupBot(t, testConfig(), model)
	group := Incoming{SelfID: "bot", ID: "1", Kind: "group", ChatID: "group", UserID: "alice", Name: "Alice", Text: "hello", Mention: true}
	receive(t, bot, group)
	awaitSent(t, f)
	group.ID = "2"
	group.UserID = "bob"
	group.Name = "Bob"
	group.Text = "/provider two"
	receive(t, bot, group)
	if got := awaitSent(t, f).Text; !strings.Contains(got, "管理员") {
		t.Fatal(got)
	}
	group.ID = "3"
	group.Text = "next"
	receive(t, bot, group)
	awaitSent(t, f)
	receive(t, bot, input("4", "private"))
	awaitSent(t, f)
	mu.Lock()
	defer mu.Unlock()
	if len(snapshots) != 3 || len(snapshots[1]) != 4 || len(snapshots[2]) != 2 {
		t.Fatalf("unexpected contexts %#v", snapshots)
	}
	if !strings.Contains(textContent(snapshots[1][1].Content), "alice") || !strings.Contains(textContent(snapshots[1][3].Content), "bob") {
		t.Fatal("speaker identity lost")
	}
}
func TestWholeRoundTrimmingAndImageNormalization(t *testing.T) {
	call := ToolCall{ID: "call", Type: "function", Function: FunctionCall{Name: "x", Arguments: "{}"}}
	old := []Message{{Role: "user", Content: strings.Repeat("a", 3000)}, {Role: "assistant", Content: "", ToolCalls: []ToolCall{call}}, {Role: "tool", ToolCallID: "call", Content: "result"}, {Role: "assistant", Content: "done"}}
	latest := []Message{{Role: "user", Content: "recent"}, {Role: "assistant", Content: "ok"}}
	p := 2500
	msgs, err := buildContext("sys", [][]Message{old, latest}, []Message{{Role: "user", Content: "now"}}, nil, p)
	if err != nil || len(msgs) != 4 {
		t.Fatalf("%d %v", len(msgs), err)
	}
	normalized := projectHistory([]storedRound{{id: 1, messages: old, recorded: map[string]bool{"call": true}}})
	if len(normalized) != 1 || len(normalized[0]) != 2 || !strings.Contains(textContent(normalized[0][1].Content), `x="call"`) || len(normalized[0][1].ToolCalls) != 0 {
		t.Fatal("invalid compact history")
	}
}
func TestToolResultSurvivesModelFailure(t *testing.T) {
	var requests int
	model := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		requests++
		if requests == 1 {
			return Message{Role: "assistant", Content: "", ToolCalls: []ToolCall{{ID: "t1", Type: "function", Function: FunctionCall{Name: "current_time", Arguments: `{"timezone":"Asia/Shanghai"}`}}}}, nil
		}
		return Message{}, errors.New("upstream failed")
	}}
	bot, store, f := setupBot(t, testConfig(), model)
	receive(t, bot, input("1", "time"))
	awaitSent(t, f)
	history, err := store.History(input("1", "").Key(), 1, 10)
	if err != nil || len(history) != 1 || len(history[0].messages) != 4 {
		t.Fatalf("history=%#v err=%v", history, err)
	}
	compact := projectHistory(history)
	if len(compact) != 1 || !strings.Contains(textContent(compact[0][1].Content), "本轮执行中断") || !strings.Contains(textContent(compact[0][1].Content), "current_time") {
		t.Fatal("missing interruption or recall handle")
	}
	next, ok, err := store.Receive(input("2", "follow-up"), 1)
	if err != nil || !ok {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), recallKey{}, recallScope{store, next, "", 16000})
	args := fmt.Sprintf("{\"task_id\":%d,\"call_id\":\"t1\"}", history[0].id)
	result, err := recallResult(ctx, []byte(args))
	if err != nil || result.Content != "status=completed next_offset=-1\n"+textContent(history[0].messages[2].Content) {
		t.Fatal(result, err)
	}
	var status string
	if err = store.db.QueryRow("SELECT status FROM tool_calls").Scan(&status); err != nil || status != "completed" {
		t.Fatalf("%s %v", status, err)
	}
}
func TestRecoveryAndDeliveryClassification(t *testing.T) {
	path := testDSN(t)
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	m := input("1", "x")
	_, _, _ = store.Session(m.Key(), "one")
	id, _, _ := store.Receive(m, 1)
	_ = store.Start(id, "one", testConfig().Presets["one"])
	delivery, _ := store.Delivery(id, "x", nil)
	_ = store.DeliveryStatus(delivery, "sending", "", nil)
	_ = store.CallStart(id, ToolCall{ID: "call", Function: FunctionCall{Name: "x", Arguments: "{}"}})
	store.Close()
	store, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for table, want := range map[string]string{"tasks": "interrupted", "deliveries": "unknown", "tool_calls": "unknown"} {
		var got string
		if err = store.db.QueryRow("SELECT status FROM " + table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s=%s %v", table, got, err)
		}
	}
}
func TestOneBotReceiptAndLiteralText(t *testing.T) {
	upgrader := websocket.Upgrader{}
	received := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var request map[string]any
		if conn.ReadJSON(&request) != nil {
			return
		}
		received <- request
		_ = conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": request["echo"], "data": map[string]any{"message_id": 123}})
		for {
			if _, _, err = conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	o := NewOneBot("ws"+strings.TrimPrefix(server.URL, "http"), "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _ = o.Start(ctx) }()
	waitFor(t, func() bool { o.mu.Lock(); defer o.mu.Unlock(); return o.conn != nil })
	id, err := o.Send(ctx, input("1", ""), "[CQ:at,qq=all]", nil)
	if err != nil || id != "123" {
		t.Fatalf("%s %v", id, err)
	}
	request := <-received
	body, _ := json.Marshal(request["params"])
	if !strings.Contains(string(body), `"type":"text"`) {
		t.Fatal(string(body))
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("transport failed to stop")
	}
}
func TestHTTPModelProtocol(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Error(r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer direct-secret" {
			t.Errorf("authorization header missing: %q", r.Header.Get("Authorization"))
		}
		var payload map[string]any
		if json.NewDecoder(r.Body).Decode(&payload) != nil {
			t.Error("invalid request")
		}
		if payload["model"] != "test" {
			t.Error(payload)
		}
		for _, unsupported := range []string{"max_tokens", "max_completion_tokens"} {
			if _, ok := payload[unsupported]; ok {
				t.Errorf("unexpected provider parameter %s", unsupported)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	client := HTTPModel{Client: server.Client()}
	reply, err := client.Complete(context.Background(), Preset{BaseURL: server.URL + "/v1", APIKey: "direct-secret", Model: "test"}, []Message{{Role: "user", Content: "hi"}}, nil)
	if err != nil || reply.Content != "hello" {
		t.Fatalf("%#v %v", reply, err)
	}
}

func TestQueueLimitAndStop(t *testing.T) {
	started := make(chan struct{})
	model := fakeModel{fn: func(ctx context.Context, _ Preset, _ []Message) (Message, error) {
		close(started)
		<-ctx.Done()
		return Message{}, ctx.Err()
	}}
	cfg := testConfig()
	cfg.Limits.Queue = 1
	bot, store, f := setupBot(t, cfg, model)
	receive(t, bot, input("1", "block"))
	<-started
	receive(t, bot, input("2", "queued"))
	receive(t, bot, input("3", "overflow"))
	var status string
	if err := store.db.QueryRow("SELECT status FROM tasks WHERE dedupe=$1", input("3", "").Dedupe()).Scan(&status); err != nil || status != "rejected" {
		t.Fatalf("%s %v", status, err)
	}
	receive(t, bot, input("4", "/stop"))
	if got := awaitSent(t, f).Text; !strings.Contains(got, "停止") {
		t.Fatal(got)
	}
	waitFor(t, func() bool { bot.mu.Lock(); defer bot.mu.Unlock(); return bot.pending == 0 })
}
func TestDeliveryFailuresAreRecorded(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprint(unknown), func(t *testing.T) {
			model := fakeModel{fn: func(context.Context, Preset, []Message) (Message, error) {
				return Message{Role: "assistant", Content: "ok"}, nil
			}}
			bot, store, f := setupBot(t, testConfig(), model)
			f.mu.Lock()
			f.sendErr = &DeliveryError{Unknown: unknown, Err: errors.New("delivery failure")}
			f.mu.Unlock()
			receive(t, bot, input("1", "hello"))
			want := "failed"
			if unknown {
				want = "unknown"
			}
			waitFor(t, func() bool {
				var status string
				return store.db.QueryRow("SELECT status FROM deliveries LIMIT 1").Scan(&status) == nil && status == want
			})
		})
	}
}
func TestEndToEndOneBotModelAndReceipt(t *testing.T) {
	requests := make(chan []Message, 1)
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			http.Error(w, "bad request", 400)
			return
		}
		requests <- req.Messages
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"端到端完成"},"finish_reason":"stop"}]}`)
	}))
	defer modelServer.Close()
	received := make(chan string, 1)
	upgrader := websocket.Upgrader{}
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteJSON(map[string]any{"post_type": "message", "message_type": "private", "self_id": 100, "user_id": 200, "message_id": 1, "message": []any{map[string]any{"type": "text", "data": map[string]string{"text": "你好"}}}, "sender": map[string]string{"nickname": "测试用户"}})
		var action struct {
			Echo   string `json:"echo"`
			Action string `json:"action"`
			Params struct {
				Message []segment `json:"message"`
			} `json:"params"`
		}
		if err = conn.ReadJSON(&action); err != nil {
			return
		}
		if action.Action != "send_private_msg" {
			t.Error(action.Action)
		}
		text, _ := action.Params.Message[0].Data["text"].(string)
		_ = conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": action.Echo, "data": map[string]int{"message_id": 999}})
		received <- text
		for {
			if _, _, err = conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer wsServer.Close()
	cfg := testConfig()
	p := cfg.Presets["one"]
	p.BaseURL = modelServer.URL
	cfg.Presets["one"] = p
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	transport := NewOneBot("ws"+strings.TrimPrefix(wsServer.URL, "http"), "")
	tools := NewRegistry()
	_ = RegisterBuiltinTools(tools)
	agent := &Agent{Config: cfg, Store: store, Tools: tools, Model: &HTTPModel{Client: modelServer.Client()}, HTTP: http.DefaultClient}
	bot := NewBot(cfg, store, transport, agent, slog.New(slog.NewTextHandler(io.Discard, nil)))
	transport.Attach(bot)
	ctx, cancel := context.WithCancel(context.Background())
	bot.Start(ctx)
	done := make(chan struct{})
	go func() { defer close(done); _ = transport.Start(ctx) }()
	defer func() { cancel(); bot.Stop(); <-done }()
	select {
	case text := <-received:
		if text != "端到端完成" {
			t.Fatal(text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("end-to-end timeout")
	}
	select {
	case messages := <-requests:
		if len(messages) != 2 || !strings.Contains(textContent(messages[1].Content), "测试用户") {
			t.Fatalf("%#v", messages)
		}
	case <-time.After(time.Second):
		t.Fatal("missing model request")
	}
	waitFor(t, func() bool {
		var id string
		return store.db.QueryRow("SELECT message_id FROM deliveries WHERE status='sent'").Scan(&id) == nil && id == "999"
	})
}

func TestConfigUTF8ValidationAndDefaults(t *testing.T) {
	dir := t.TempDir()
	providerDir := filepath.Join(dir, ".provider")
	chatDir := filepath.Join(providerDir, ".chat")
	imageDir := filepath.Join(providerDir, ".image")
	if err := os.MkdirAll(chatDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(imageDir, 0700); err != nil {
		t.Fatal(err)
	}
	provider := ProviderConfig{BaseURL: "http://127.0.0.1:8080/v1"}
	write := func(path string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(dir, "app.json"), map[string]any{"database": "postgres://test@localhost/test", "data_dir": "data"})
	write(filepath.Join(dir, "onebot.json"), map[string]any{"url": "ws://127.0.0.1:6700"})
	write(filepath.Join(dir, "access.json"), map[string]any{"private": true, "groups": []string{}, "users": []string{}, "admins": []string{}})
	write(filepath.Join(dir, "limits.json"), map[string]any{})
	provider.APIKeys = []string{"a", "b"}
	write(filepath.Join(chatDir, "test.json"), provider)
	write(filepath.Join(imageDir, "test.json"), map[string]any{"model": "vision", "base_url": provider.BaseURL, "api_keys": []string{"x", "y"}})
	write(filepath.Join(providerDir, "default.json"), map[string]any{"chat": "test", "vision": map[string]string{"provider": "test", "model": "vision"}})
	agentDir := filepath.Join(dir, ".agent")
	taskDir := filepath.Join(agentDir, "task")
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(agentDir, "routing.json"), map[string]any{"private": "task", "mention": "task", "ambient": ""})
	write(filepath.Join(taskDir, "config.json"), map[string]any{"provider": "test", "model": "demo-model"})
	write(filepath.Join(taskDir, "capabilities.json"), map[string]any{"quote": true, "audio": true, "vision": true})
	if err := os.WriteFile(filepath.Join(taskDir, "prompt.md"), []byte("system prompt"), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Default.Vision.Provider != "test" || loaded.Default.Vision.Model != "vision" {
		t.Fatalf("unexpected default vision: %+v", loaded.Default.Vision)
	}
	write(filepath.Join(providerDir, "default.json"), map[string]any{"chat": "test", "vision": map[string]string{"provider": "test", "model": ""}})
	if _, err = LoadConfig(dir); err == nil {
		t.Fatal("missing vision model accepted")
	}
	write(filepath.Join(providerDir, "default.json"), map[string]any{"chat": "test", "vision": map[string]string{"provider": "", "model": ""}})
	loaded, err = LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Limits.ContextBytes != 128*1024 {
		t.Fatalf("unexpected default context_bytes: %d", loaded.Limits.ContextBytes)
	}
	img := loaded.ImageProviders["test"]
	if img.pool.next("") != "x" || img.pool.next("") != "y" || loaded.ChatProviders["test"].pool.next("") != "a" {
		t.Fatal("independent pools")
	}
	if !filepath.IsAbs(loaded.DataDir) {
		t.Fatal("database path should be config-relative")
	}
	path := filepath.Join(dir, "app.json")
	valid, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(valid, []byte(" {}")...), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadConfig(dir); err == nil {
		t.Fatal("trailing JSON accepted")
	}
	if err = os.WriteFile(path, []byte{0xff}, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = LoadConfig(dir); err == nil {
		t.Fatal("invalid UTF-8 accepted")
	}
}
func TestProviderRefreshCachesStableIDs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Error(r.URL.Path)
		}
		fmt.Fprint(w, `{"data":[{"id":"model-z","owned_by":"vendor"},{"id":"model-a"},{"id":"model-a"}]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	providerDir := filepath.Join(dir, ".provider")
	chatDir := filepath.Join(providerDir, ".chat")
	if err := os.MkdirAll(chatDir, 0700); err != nil {
		t.Fatal(err)
	}
	provider := ProviderConfig{BaseURL: server.URL + "/v1"}
	data, _ := json.Marshal(provider)
	if err := os.WriteFile(filepath.Join(chatDir, "demo.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ProvidersDir: providerDir}
	n, err := cfg.RefreshProvider(context.Background(), "demo", server.Client())
	if err != nil || n != 2 {
		t.Fatalf("%d %v", n, err)
	}
	// Replacing an existing UTF-8 cache must also work on Windows.
	if n, err = cfg.RefreshProvider(context.Background(), "demo", server.Client()); err != nil || n != 2 {
		t.Fatalf("second refresh %d %v", n, err)
	}
	models, presets, err := cfg.LoadCachedProvider("demo")
	if err != nil || len(models) != 2 {
		t.Fatalf("%d %v", len(models), err)
	}
	id := stableModelID("demo", "model-a")
	if models[id].ID != id || presets[id].Model != "model-a" {
		t.Fatalf("%#v %#v", models[id], presets[id])
	}
	cachePath := filepath.Join(providerDir, ".cache", "chat-demo.json")
	cache, err := os.ReadFile(cachePath)
	if err != nil || !utf8.Valid(cache) {
		t.Fatalf("%v", err)
	}
}
func TestFirstProviderRefreshSelectsDefaultWithoutDefaultModelField(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"z-model"},{"id":"a-model"}]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	providerDir := filepath.Join(dir, ".provider")
	chatDir := filepath.Join(providerDir, ".chat")
	if err := os.MkdirAll(chatDir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ProviderConfig{BaseURL: server.URL})
	if err := os.WriteFile(filepath.Join(chatDir, "demo.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.DefaultModelID = ""
	cfg.Presets = map[string]Preset{}
	cfg.Models = map[string]ModelInfo{}
	cfg.ProvidersDir = providerDir
	bot, store, transport := setupBot(t, cfg, fakeModel{fn: func(_ context.Context, p Preset, _ []Message) (Message, error) {
		if p.Model != "a-model" {
			t.Errorf("selected model %s", p.Model)
		}
		return Message{Role: "assistant", Content: "ready"}, nil
	}})
	bot.agent.HTTP = server.Client()
	receive(t, bot, input("1", "/provider refresh"))
	if text := awaitSent(t, transport).Text; !strings.Contains(text, "2 个模型") {
		t.Fatal(text)
	}
	chosen := stableModelID("demo", "a-model")
	if bot.cfg.DefaultModelID != chosen {
		t.Fatalf("default id %s", bot.cfg.DefaultModelID)
	}
	receive(t, bot, input("2", "hello"))
	if text := awaitSent(t, transport).Text; text != "ready" {
		t.Fatal(text)
	}
	_, stored, err := store.Session(input("1", "").Key(), "")
	if err != nil || stored != chosen {
		t.Fatalf("stored=%s err=%v", stored, err)
	}
}

func TestProviderRefreshFailurePreservesCache(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			fmt.Fprint(w, `{"data":[{"id":"first"}]}`)
			return
		}
		http.Error(w, "unavailable", 503)
	}))
	defer server.Close()
	dir := t.TempDir()
	providerDir := filepath.Join(dir, ".provider")
	chatDir := filepath.Join(providerDir, ".chat")
	if err := os.MkdirAll(chatDir, 0700); err != nil {
		t.Fatal(err)
	}
	provider := ProviderConfig{BaseURL: server.URL}
	raw, _ := json.Marshal(provider)
	if err := os.WriteFile(filepath.Join(chatDir, "demo.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ProvidersDir: providerDir}
	if _, err := cfg.RefreshProvider(context.Background(), "demo", server.Client()); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(providerDir, ".cache", "chat-demo.json")
	old, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = cfg.RefreshProvider(context.Background(), "demo", server.Client()); err == nil {
		t.Fatal("expected provider failure")
	}
	current, err := os.ReadFile(cachePath)
	if err != nil || string(old) != string(current) {
		t.Fatal("failed refresh replaced the valid cache")
	}
}

func TestProviderCommandListsRefreshesAndSwitchesID(t *testing.T) {
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"data":[{"id":"fresh-model"}]}`) }))
	defer modelServer.Close()
	dir := t.TempDir()
	providerDir := filepath.Join(dir, ".provider")
	chatDir := filepath.Join(providerDir, ".chat")
	if err := os.MkdirAll(chatDir, 0700); err != nil {
		t.Fatal(err)
	}
	provider := ProviderConfig{BaseURL: modelServer.URL}
	providerBytes, _ := json.Marshal(provider)
	if err := os.WriteFile(filepath.Join(chatDir, "demo.json"), providerBytes, 0600); err != nil {
		t.Fatal(err)
	}
	c := testConfig()
	c.Directory = dir
	c.ProvidersDir = providerDir
	c.Models["one"] = ModelInfo{ID: "one", Provider: "test", Name: "one"}
	bot, store, transport := setupBot(t, c, fakeModel{fn: func(context.Context, Preset, []Message) (Message, error) {
		return Message{Role: "assistant", Content: "ok"}, nil
	}})
	bot.agent.HTTP = modelServer.Client()
	receive(t, bot, input("1", "/provider refresh"))
	if got := awaitSent(t, transport).Text; !strings.Contains(got, "1 个模型") {
		t.Fatal(got)
	}
	id := stableModelID("demo", "fresh-model")
	msg := input("2", "/provider")
	msg.Mention = false
	receive(t, bot, msg)
	if got := awaitSent(t, transport).Text; !strings.Contains(got, "[demo]") || !strings.Contains(got, "fresh-model") || !strings.Contains(got, "1  fresh-model") {
		t.Fatal(got)
	}
	receive(t, bot, input("3", "/provider 1"))
	if got := awaitSent(t, transport).Text; !strings.Contains(got, id) {
		t.Fatal(got)
	}
	receive(t, bot, input("4", "/provider "+id))
	if got := awaitSent(t, transport).Text; !strings.Contains(got, id) {
		t.Fatal(got)
	}
	_, preset, err := store.Session(input("1", "").Key(), "one")
	if err != nil || preset != id {
		t.Fatalf("%s %v", preset, err)
	}
}

func TestLateResultAfterResetNeverSent(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	model := fakeModel{fn: func(_ context.Context, _ Preset, _ []Message) (Message, error) {
		close(started)
		<-release
		return Message{Role: "assistant", Content: "obsolete"}, nil
	}}
	bot, store, f := setupBot(t, testConfig(), model)
	receive(t, bot, input("1", "old"))
	<-started
	receive(t, bot, input("2", "/new"))
	close(release)
	if got := awaitSent(t, f).Text; strings.Contains(got, "obsolete") || !strings.Contains(got, "新会话") {
		t.Fatal(got)
	}
	waitFor(t, func() bool { bot.mu.Lock(); defer bot.mu.Unlock(); return bot.pending == 0 })
	select {
	case msg := <-f.sent:
		t.Fatalf("late output sent: %s", msg.Text)
	default:
	}
	history, err := store.History(input("1", "").Key(), 2, 10)
	if err != nil || len(history) != 0 {
		t.Fatalf("%v %v", history, err)
	}
}

func TestQuotedImagesArePassedToAgent(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	imageServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(png)
	}))
	defer imageServer.Close()
	model := fakeModel{fn: func(_ context.Context, _ Preset, messages []Message) (Message, error) {
		raw, _ := json.Marshal(messages[len(messages)-1].Content)
		var parts []Part
		if err := json.Unmarshal(raw, &parts); err != nil {
			return Message{}, err
		}
		images := 0
		for _, part := range parts {
			if part.ImageURL != nil && strings.HasPrefix(part.ImageURL.URL, "data:image/png;base64,") {
				images++
			}
		}
		if images != 2 {
			return Message{}, fmt.Errorf("Agent received %d images, want quoted and current image", images)
		}
		if !strings.Contains(textContent(messages[len(messages)-1].Content), "引用内容") {
			return Message{}, fmt.Errorf("quoted text missing")
		}
		return Message{Role: "assistant", Content: "看到了两张图"}, nil
	}}
	bot, _, transport := setupBot(t, testConfig(), model)
	transport.quote = QuotedMessage{Text: "引用图片说明", Images: []string{imageServer.URL + "/quoted.png"}, IsBot: true}
	message := Incoming{SelfID: "bot", ID: "q1", Kind: "group", ChatID: "group", UserID: "admin", Name: "Admin", Mention: true, ReplyID: "bot-message-id", Text: "请比较", Images: []string{imageServer.URL + "/current.png"}}
	receive(t, bot, message)
	if text := awaitSent(t, transport).Text; text != "看到了两张图" {
		t.Fatal(text)
	}
	transport.mu.Lock()
	calls := transport.quoteCalls
	transport.mu.Unlock()
	if calls != 1 {
		t.Fatalf("quoted message fetched %d times", calls)
	}
}

func TestQuoteReadFailureIsReported(t *testing.T) {
	bot, _, transport := setupBot(t, testConfig(), fakeModel{fn: func(context.Context, Preset, []Message) (Message, error) {
		t.Fatal("model should not run when the quote cannot be read")
		return Message{}, nil
	}})
	transport.quoteErr = errors.New("get_msg unavailable")
	message := Incoming{SelfID: "bot", ID: "quote-error", Kind: "group", ChatID: "group", UserID: "admin", Name: "Admin", Mention: true, ReplyID: "quoted-id", Text: "分析一下"}
	receive(t, bot, message)
	if sent := awaitSent(t, transport); !strings.Contains(sent.Text, "无法读取引用消息或图片") {
		t.Fatal(sent.Text)
	}
}

func TestOneBotQuoteResolvesImageFileID(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 0}
	imagePath := filepath.Join(t.TempDir(), "quoted.png")
	if err := os.WriteFile(imagePath, png, 0600); err != nil {
		t.Fatal(err)
	}
	upgrader := websocket.Upgrader{}
	actions := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for i := 0; i < 2; i++ {
			var request struct {
				Action string         `json:"action"`
				Echo   string         `json:"echo"`
				Params map[string]any `json:"params"`
			}
			if conn.ReadJSON(&request) != nil {
				return
			}
			actions <- request.Action
			var data any
			if request.Action == "get_msg" {
				data = map[string]any{"message_type": "group", "group_id": 300, "sender": map[string]any{"user_id": 100, "card": "群名片", "nickname": "昵称"}, "message": []any{map[string]any{"type": "text", "data": map[string]string{"text": "图注"}}, map[string]any{"type": "image", "data": map[string]string{"file": "napcat-image-file"}}, map[string]any{"type": "record", "data": map[string]string{"file": "quoted.wav"}}}}
			} else if request.Action == "get_image" {
				data = map[string]string{"file": imagePath}
			} else {
				t.Errorf("unexpected action %s", request.Action)
				return
			}
			_ = conn.WriteJSON(map[string]any{"status": "ok", "retcode": 0, "echo": request.Echo, "data": data})
		}
	}))
	defer server.Close()
	onebot := NewOneBot("ws"+strings.TrimPrefix(server.URL, "http"), "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); _ = onebot.Start(ctx) }()
	waitFor(t, func() bool { onebot.mu.Lock(); defer onebot.mu.Unlock(); return onebot.conn != nil })
	quoted, err := onebot.Quote(ctx, Incoming{SelfID: "100", Kind: "group", ChatID: "300", ReplyID: "55"})
	if err != nil {
		t.Fatal(err)
	}
	if quoted.Name != "群名片" || quoted.UserID != "100" || quoted.Audio != "quoted.wav" || quoted.Text != "图注" || !quoted.IsBot || len(quoted.Images) != 1 || quoted.Images[0] != "napcat-image-file" {
		t.Fatalf("%#v", quoted)
	}
	images, err := onebot.ResolveImages(ctx, quoted.Images)
	if err != nil || len(images) != 1 || !strings.HasPrefix(images[0], "data:image/png;base64,") {
		t.Fatalf("%#v %v", images, err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("OneBot did not stop")
	}
	if <-actions != "get_msg" || <-actions != "get_image" {
		t.Fatal("unexpected OneBot action order")
	}
}

func TestProviderRotation(t *testing.T) {
	var headers []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers = append(headers, r.Header.Get("Authorization"))
		if r.URL.Path == "/models" {
			fmt.Fprint(w, `{"data":[{"id":"a"},{"id":"b"}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".chat"), 0700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(ProviderConfig{BaseURL: server.URL, APIKeys: []string{"first", "second"}})
	if err := os.WriteFile(filepath.Join(dir, ".chat", "demo.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{ProvidersDir: dir, chatCursors: new(sync.Map)}
	client := HTTPModel{Client: server.Client()}
	for range 2 {
		if _, err := cfg.RefreshProvider(t.Context(), "demo", server.Client()); err != nil {
			t.Fatal(err)
		}
		_, presets, err := cfg.LoadCachedProvider("demo")
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range presets {
			if p.Provider != "demo" {
				t.Fatal("provider must match filename")
			}
			if _, err := client.Complete(t.Context(), p, nil, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	if strings.Join(headers, ",") != strings.Repeat("Bearer first,Bearer second,", 2)+"Bearer first,Bearer second" {
		t.Fatal(headers)
	}
}
func TestInvalidProviderKeys(t *testing.T) {
	for _, p := range []ProviderConfig{{APIKeys: []string{}}, {APIKeys: []string{" "}}, {APIKeys: []string{"a", " a"}}, {APIKey: "a", APIKeys: []string{"b"}}} {
		p.BaseURL = "https://example.com"
		if p.prepare("demo", nil) == nil {
			t.Fatal("accepted invalid keys")
		}
	}
}

func TestParseOneBotCardSegmentsAndQuote(t *testing.T) {
	// 1. QQ mini-program (detail_1, e.g. Bilibili)
	// 1. QQ mini-program (detail_1, e.g. Bilibili): host.nick is the QQ sharer, NOT the video author.
	biliJSON := `{"app":"com.tencent.miniapp_01","prompt":"[QQ小程序]深度解析DeepSeek","meta":{"detail_1":{"title":"哔哩哔哩","desc":"深度解析DeepSeek新架构","qqdocurl":"https://b23.tv/BV1xx411c7mD?p=1&amp;t=10","host":{"uin":752272215,"nick":"Rudaosong"}}}}`
	rawSegs, _ := json.Marshal([]segment{{Type: "json", Data: map[string]any{"data": biliJSON}}})
	msg, err := parseOneBot(oneBotEvent{PostType: "message", MessageType: "group", SelfID: 1, MessageID: 100, UserID: 2, GroupID: 3, Message: rawSegs})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[卡片分享]", "来源: 哔哩哔哩", "标题: 深度解析DeepSeek新架构", "分享者: Rudaosong", "链接: https://b23.tv/BV1xx411c7mD?p=1&t=10"} {
		if !strings.Contains(msg.Text, want) {
			t.Fatalf("miniapp card missing %q in:\n%s", want, msg.Text)
		}
	}
	if strings.Contains(msg.Text, "作者: Rudaosong") {
		t.Fatalf("miniapp host.nick must not be labeled as author:\n%s", msg.Text)
	}

	// 1b. JSON card with explicit author field keeps 作者 separately from 分享者
	explicitAuthorJSON := `{"app":"com.tencent.structmsg","meta":{"news":{"tag":"专栏","title":"测试文章","author":"真实作者","host":{"nick":"转发群友"},"jumpUrl":"https://example.com/post"}}}`
	rawAuthorSegs, _ := json.Marshal([]segment{{Type: "json", Data: map[string]any{"data": explicitAuthorJSON}}})
	msgAuthor, err := parseOneBot(oneBotEvent{PostType: "message", MessageType: "group", SelfID: 1, MessageID: 1001, UserID: 2, GroupID: 3, Message: rawAuthorSegs})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"来源: 专栏", "标题: 测试文章", "作者: 真实作者", "分享者: 转发群友", "链接: https://example.com/post"} {
		if !strings.Contains(msgAuthor.Text, want) {
			t.Fatalf("explicit author card missing %q in:\n%s", want, msgAuthor.Text)
		}
	}

	// 2. HTML-escaped JSON card (news template, e.g. WeChat / Zhihu article)
	escapedNews := `{&quot;app&quot;:&quot;com.tencent.structmsg&quot;,&quot;prompt&quot;:&quot;[分享]文章标题&quot;,&quot;meta&quot;:{&quot;news&quot;:{&quot;tag&quot;:&quot;知乎&quot;,&quot;title&quot;:&quot;如何看待RSI&quot;,&quot;desc&quot;:&quot;高赞回答摘要&quot;,&quot;jumpUrl&quot;:&quot;https://www.zhihu.com/question/123&quot;}}}`
	rawNews, _ := json.Marshal([]segment{{Type: "json", Data: map[string]any{"data": escapedNews}}})
	msg2, err := parseOneBot(oneBotEvent{PostType: "message", MessageType: "group", SelfID: 1, MessageID: 101, UserID: 2, GroupID: 3, Message: rawNews})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"来源: 知乎", "标题: 如何看待RSI", "简介: 高赞回答摘要", "链接: https://www.zhihu.com/question/123"} {
		if !strings.Contains(msg2.Text, want) {
			t.Fatalf("escaped news card missing %q in:\n%s", want, msg2.Text)
		}
	}

	// 3. share, music, xml, mface, and invalid json fallback
	mixedSegs, _ := json.Marshal([]segment{
		{Type: "share", Data: map[string]any{"title": "示例网页", "content": "网页简介", "url": "https://example.com/a"}},
		{Type: "music", Data: map[string]any{"type": "163", "title": "夜曲", "content": "周杰伦", "url": "https://music.163.com/song?id=1"}},
		{Type: "xml", Data: map[string]any{"data": `<msg brief="[分享]旧卡片" url="https://example.com/xml"><item><title>XML标题</title><summary>XML摘要</summary></item></msg>`}},
		{Type: "mface", Data: map[string]any{"summary": "[偷笑]"}},
		{Type: "json", Data: map[string]any{"data": "not-json"}},
	})
	msg3, err := parseOneBot(oneBotEvent{PostType: "message", MessageType: "private", SelfID: 1, MessageID: 102, UserID: 2, Message: mixedSegs})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[链接分享]", "示例网页", "https://example.com/a", "[音乐分享]", "夜曲", "XML标题", "https://example.com/xml", "[表情 [偷笑]]", "[附件类型 json]"} {
		if !strings.Contains(msg3.Text, want) {
			t.Fatalf("mixed segments missing %q in:\n%s", want, msg3.Text)
		}
	}

	// 4. OneBot.Quote also parses quoted json mini-program card
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var req struct {
			Action string `json:"action"`
			Echo   string `json:"echo"`
		}
		if err := conn.ReadJSON(&req); err != nil {
			return
		}
		_ = conn.WriteJSON(map[string]any{
			"status":  "ok",
			"retcode": 0,
			"echo":    req.Echo,
			"data": map[string]any{
				"group_id":     3,
				"message_type": "group",
				"user_id":      99,
				"sender":       map[string]any{"user_id": 99, "nickname": "群友A"},
				"message":      []segment{{Type: "json", Data: map[string]any{"data": biliJSON}}},
			},
		})
		time.Sleep(100 * time.Millisecond)
	}))
	defer srv.Close()

	ob := NewOneBot("ws"+strings.TrimPrefix(srv.URL, "http"), "")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = ob.Start(ctx) }()
	waitFor(t, func() bool {
		ob.mu.Lock()
		defer ob.mu.Unlock()
		return ob.conn != nil
	})
	q, err := ob.Quote(ctx, Incoming{SelfID: "1", Kind: "group", ChatID: "3", ReplyID: "100"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q.Text, "来源: 哔哩哔哩") || !strings.Contains(q.Text, "深度解析DeepSeek新架构") || !strings.Contains(q.Text, "https://b23.tv/BV1xx411c7mD?p=1&t=10") {
		t.Fatalf("quoted card text incomplete:\n%s", q.Text)
	}
}
