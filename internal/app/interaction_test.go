package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func socialConfig() Config {
	c := testConfig()
	amb := "social"
	c.Agents["social"] = AgentSpec{
		Name:   "social",
		Prompt: "测试人格",
		Config: AgentBasicConfig{
			ShadowMode:          true,
			WindowMessages:      10,
			ContextBytes:        4096,
			RequestSeconds:      2,
			MaxReplyChars:       20,
			MaxRepliesPerMinute: 1,
		},
		Capabilities: AgentCapabilities{
			DecisionMode: true,
			Quote:        true,
			Audio:        true,
			Vision:       true,
		},
		Preset: Preset{Model: "social"},
	}
	c.Routing.Groups = map[string]GroupRouteOverride{
		"group": {Ambient: &amb},
	}
	return c
}
func setSocialShadow(c *Config, shadow bool) {
	s := c.Agents["social"]
	s.Config.ShadowMode = shadow
	c.Agents["social"] = s
}
func testDecisionSpec(prompt string, withMemes bool, maxChars, budget, maxSteps int) AgentSpec {
	return AgentSpec{
		Name:   "social",
		Prompt: prompt,
		Config: AgentBasicConfig{
			ContextBytes:   budget,
			RequestSeconds: 5,
			MaxSteps:       maxSteps,
			MaxReplyChars:  maxChars,
		},
		Capabilities: AgentCapabilities{
			DecisionMode:   true,
			Memes:          withMemes,
			MemeLookupGate: withMemes,
		},
	}
}
func registerTestTool(t *testing.T, r *Registry, name string, fn func(context.Context, json.RawMessage) (ToolResult, error)) {
	t.Helper()
	if err := r.Register(Tool{
		Definition: ToolFunction{Name: name, Description: name, Parameters: json.RawMessage(`{"type":"object"}`)},
		Timeout:    5 * time.Second,
		Execute:    fn,
	}); err != nil {
		t.Fatal(err)
	}
}
func groupLine(id, text string) Incoming {
	m := input(id, text)
	m.Kind = "group"
	m.ChatID = "group"
	return m
}
func checkDecision(t *testing.T, s *Store, n int, status string) {
	t.Helper()
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		var got string
		if err := s.db.QueryRow("SELECT status FROM decisions WHERE id=$1", n).Scan(&got); err == nil && got == status {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	var got string
	err := s.db.QueryRow("SELECT status FROM decisions WHERE id=$1", n).Scan(&got)
	t.Fatalf("decision %d got %s %v want %s", n, got, err, status)
}
func TestInteractionShadow(t *testing.T) {
	seen := make(chan socialBatch, 5)
	model := fakeModel{fn: func(ctx context.Context, p Preset, msg []Message) (Message, error) {
		var batch socialBatch
		if p.Model != "social" || len(msg) != 2 || !strings.Contains(textContent(msg[0].Content), "测试人格") || json.Unmarshal([]byte(textContent(msg[1].Content)), &batch) != nil {
			return Message{}, fmt.Errorf("bad request")
		}
		seen <- batch
		out := `{"action":"wait"}`
		if batch.Waiting {
			last := batch.Lines[len(batch.Lines)-1]
			out = fmt.Sprintf(`{"action":"say","target":%d,"text":"zdjd"}`, last.Number)
		}
		return Message{Role: "assistant", Content: out}, nil
	}}
	b, s, f := setupBot(t, socialConfig(), model)
	m := groupLine("a", "兄弟们")
	receive(t, b, m)
	receive(t, b, m)
	checkDecision(t, s, 1, "ok")
	batch := <-seen
	if len(batch.Lines) != 1 || !batch.Lines[0].New {
		t.Fatal(batch)
	}
	reply := groupLine("b", "怎么了")
	reply.ReplyID = "a"
	receive(t, b, reply)
	checkDecision(t, s, 2, "shadow")
	batch = <-seen
	if !batch.Waiting || len(batch.Lines) != 2 || batch.Lines[0].New || !batch.Lines[1].New || batch.Lines[1].Reply != 1 {
		t.Fatal(batch)
	}
	var count int
	var candidate, target, agent, route string
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM tasks),candidate,target_id,agent,route FROM decisions WHERE id=2").Scan(&count, &candidate, &target, &agent, &route); err != nil || count != 0 || candidate != "zdjd" || target != "b" || agent != "social" || route != RouteAmbient || len(f.sent) != 0 {
		t.Fatal(count, candidate, target, agent, route, err)
	}
}
func TestInteractionLiveAndReply(t *testing.T) {
	c := socialConfig()
	setSocialShadow(&c, false)
	model := fakeModel{fn: func(ctx context.Context, p Preset, msg []Message) (Message, error) {
		if p.Model != "social" {
			return Message{Role: "assistant", Content: "任务回复"}, nil
		}
		var batch socialBatch
		if err := json.Unmarshal([]byte(textContent(msg[1].Content)), &batch); err != nil {
			return Message{}, err
		}
		last := batch.Lines[len(batch.Lines)-1]
		return Message{Role: "assistant", Content: fmt.Sprintf(`{"action":"say","target":%d,"text":"回复%d"}`, last.Number, last.Number)}, nil
	}}
	b, s, f := setupBot(t, c, model)
	receive(t, b, groupLine("a", "hi"))
	checkDecision(t, s, 1, "sent")
	awaitSent(t, f)
	receive(t, b, groupLine("b", "hey"))
	checkDecision(t, s, 2, "limited")
	m := groupLine("c", "继续")
	m.ReplyID = "reply--回复1"
	receive(t, b, m)
	select {
	case got := <-f.sent:
		if got.Text != "任务回复" {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reply not routed to main agent")
	}
}
func TestInteractionResetCancels(t *testing.T) {
	started := make(chan struct{}, 1)
	model := fakeModel{fn: func(ctx context.Context, p Preset, msg []Message) (Message, error) {
		started <- struct{}{}
		<-ctx.Done()
		return Message{Role: "assistant", Content: `{"action":"say","target":1,"text":"late"}`}, nil
	}}
	c := socialConfig()
	setSocialShadow(&c, false)
	b, s, f := setupBot(t, c, model)
	receive(t, b, groupLine("a", "old"))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("not started")
	}
	m := groupLine("b", "/new")
	m.Mention = true
	m.UserID = "admin"
	receive(t, b, m)
	awaitSent(t, f)
	checkDecision(t, s, 1, "cancelled")
	gen, _, err := s.Session(m.Key(), c.DefaultModelID)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := s.TimelineHistory(m.Key(), gen, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("old scene survived into new generation: %+v", rows)
	}
	if len(f.sent) > 0 {
		t.Fatal("late reply")
	}
}
func TestInteractionConfigAndValidation(t *testing.T) {
	c := testConfig()
	c.ChatProviders = map[string]ProviderConfig{"demo": {BaseURL: "https://example.com"}}
	c.Directory = t.TempDir()
	agentDir := filepath.Join(c.Directory, ".agent")
	socialDir := filepath.Join(agentDir, "social")
	if err := os.MkdirAll(socialDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(socialDir, "prompt.md"), []byte("群聊"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(socialDir, "config.json"), []byte(`{"provider":"demo","model":"flash","shadow_mode":true,"max_reply_chars":80,"context_bytes":4096}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(socialDir, "capabilities.json"), []byte(`{"decision_mode":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"other", "group"} {
		if err := os.WriteFile(filepath.Join(agentDir, "routing.json"), []byte(fmt.Sprintf(`{"private":"","mention":"","ambient":"","groups":{"%s":{"ambient":"social"}}}`, g)), 0600); err != nil {
			t.Fatal(err)
		}
		err := c.loadAgents()
		if (err == nil) != (g == "group") {
			t.Fatal(g, err)
		}
	}
	spec := c.Agents["social"]
	if !spec.Config.ShadowMode {
		t.Fatal("expected shadow_mode=true")
	}
	for out, want := range map[string]string{`{"action":"silent"}`: "ok", `{"action":"search"}`: "invalid", `{"action":"say","target":1,"text":"hey"}`: "duplicate", `{"action":"say","target":2,"text":"what"}`: "invalid", `{"action":"say","target":1,"text":"ok"} extra`: "invalid"} {
		model := fakeModel{fn: func(context.Context, Preset, []Message) (Message, error) {
			return Message{Role: "assistant", Content: out}, nil
		}}
		_, got := spec.Decide(context.Background(), model, c.Presets["one"], socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "hey"}}}, nil, c, nil, nil)
		if got != want {
			t.Fatal(out, got)
		}
	}
}

func TestInteractionSerialQueueAndAccess(t *testing.T) {
	c := socialConfig()
	c.Access.Groups = append(c.Access.Groups, "not-enabled")
	c.Access.Users = []string{"user"}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	seenBatches := make(chan socialBatch, 4)
	model := fakeModel{fn: func(ctx context.Context, p Preset, msg []Message) (Message, error) {
		var batch socialBatch
		if err := json.Unmarshal([]byte(textContent(msg[1].Content)), &batch); err != nil {
			return Message{}, err
		}
		seenBatches <- batch
		if len(batch.Lines) == 1 {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return Message{}, ctx.Err()
			}
			return Message{Role: "assistant", Content: `{"action":"say","target":1,"text":"第一条回复"}`}, nil
		}
		return Message{Role: "assistant", Content: `{"action":"silent"}`}, nil
	}}
	b, s, f := setupBot(t, c, model)
	ignored := groupLine("1", "ignored")
	ignored.ChatID = "not-enabled"
	receive(t, b, ignored)
	ignored.ChatID = "group"
	ignored.UserID = "denied"
	receive(t, b, ignored)
	var rowCount int
	if err := s.db.QueryRow("SELECT count(*) FROM messages").Scan(&rowCount); err != nil || rowCount != 0 {
		t.Fatalf("unexpected messages rows: count=%d err=%v", rowCount, err)
	}
	receive(t, b, groupLine("2", "话题一"))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("not started")
	}
	receive(t, b, groupLine("3", "话题二"))
	close(release)
	checkDecision(t, s, 1, "shadow")
	checkDecision(t, s, 2, "ok")
	b1 := <-seenBatches
	b2 := <-seenBatches
	if len(b1.Lines) != 1 || len(b2.Lines) != 2 || b2.Lines[0].Text != "话题一" || b2.Lines[1].Text != "话题二" {
		t.Fatalf("unexpected serial batches: b1=%+v b2=%+v", b1, b2)
	}
	if len(f.sent) > 0 {
		t.Fatal("unexpected message")
	}
}

type toolCaptureModel struct {
	fn func(context.Context, Preset, []Message, []ToolDefinition) (Message, error)
}

func (m toolCaptureModel) Complete(ctx context.Context, p Preset, msgs []Message, tools []ToolDefinition) (Message, error) {
	return m.fn(ctx, p, msgs, tools)
}

func TestInteractionDecisionTool(t *testing.T) {
	spec := testDecisionSpec("测试人格", false, 20, 4096, 4)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "兄弟们"}}}

	cases := []struct {
		name       string
		calls      []ToolCall
		wantStatus string
		wantAction string
		wantText   string
	}{
		{
			name: "silent",
			calls: []ToolCall{{
				ID:       "call_1",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent"}`},
			}},
			wantStatus: "ok",
			wantAction: "silent",
		},
		{
			name: "wait",
			calls: []ToolCall{{
				ID:       "call_2",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"wait"}`},
			}},
			wantStatus: "ok",
			wantAction: "wait",
		},
		{
			name: "say",
			calls: []ToolCall{{
				ID:       "call_3",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"来了"}`},
			}},
			wantStatus: "ok",
			wantAction: "say",
			wantText:   "来了",
		},
		{
			name: "say with string target",
			calls: []ToolCall{{
				ID:       "call_3b",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":"1","text":"瞎猜的"}`},
			}},
			wantStatus: "ok",
			wantAction: "say",
			wantText:   "瞎猜的",
		},
		{
			name: "say with padded string target",
			calls: []ToolCall{{
				ID:       "call_3c",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":" 1 ","text":"也行"}`},
			}},
			wantStatus: "ok",
			wantAction: "say",
			wantText:   "也行",
		},
		{
			name: "silent with empty string target",
			calls: []ToolCall{{
				ID:       "call_1b",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent","target":""}`},
			}},
			wantStatus: "ok",
			wantAction: "silent",
		},
		{
			name: "silent with null target",
			calls: []ToolCall{{
				ID:       "call_1c",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent","target":null}`},
			}},
			wantStatus: "ok",
			wantAction: "silent",
		},
		{
			name: "say with non-numeric string target",
			calls: []ToolCall{{
				ID:       "call_3d",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":"abc","text":"不对"}`},
			}},
			wantStatus: "invalid",
		},
		{
			name: "say with float target",
			calls: []ToolCall{{
				ID:       "call_3e",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1.5,"text":"不对"}`},
			}},
			wantStatus: "invalid",
		},
		{
			name: "unknown tool",
			calls: []ToolCall{{
				ID:       "call_4",
				Type:     "function",
				Function: FunctionCall{Name: "other_tool", Arguments: `{"action":"silent"}`},
			}},
			wantStatus: "invalid",
		},
		{
			name: "multiple tool calls",
			calls: []ToolCall{
				{ID: "c1", Type: "function", Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent"}`}},
				{ID: "c2", Type: "function", Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"wait"}`}},
			},
			wantStatus: "invalid",
		},
		{
			name: "unknown field in arguments",
			calls: []ToolCall{{
				ID:       "call_5",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent","extra":1}`},
			}},
			wantStatus: "invalid",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotTools []ToolDefinition
			model := toolCaptureModel{fn: func(_ context.Context, _ Preset, _ []Message, tools []ToolDefinition) (Message, error) {
				gotTools = tools
				return Message{Role: "assistant", Content: "", ToolCalls: tc.calls}, nil
			}}
			d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, nil, Config{}, nil, nil)
			if len(gotTools) != 1 || gotTools[0].Function.Name != socialDecisionToolName {
				t.Fatalf("unexpected tools passed: %+v", gotTools)
			}
			if status != tc.wantStatus {
				t.Fatalf("got status %q (%s), want %q", status, d.errDetail, tc.wantStatus)
			}
			if tc.wantAction != "" && d.Action != tc.wantAction {
				t.Fatalf("got action %q, want %q", d.Action, tc.wantAction)
			}
			if tc.wantText != "" && d.Text != tc.wantText {
				t.Fatalf("got text %q, want %q", d.Text, tc.wantText)
			}
		})
	}
}

func TestNightlyReviewTool(t *testing.T) {
	tool := nightlyReviewTool()
	if tool.Function.Name != nightlyReviewToolName || !json.Valid(tool.Function.Parameters) {
		t.Fatalf("invalid nightly review tool: %+v", tool)
	}

	cases := []struct {
		name    string
		resp    Message
		wantLen int
		wantErr bool
	}{
		{
			name: "tool call add",
			resp: Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:   "call_1",
					Type: "function",
					Function: FunctionCall{
						Name:      nightlyReviewToolName,
						Arguments: `{"ops":[{"action":"ADD","keyword":"老王反向指标","meaning":"【群梗】买啥跌啥","reply_style":"快说你今天买了啥"}]}`,
					},
				}},
			},
			wantLen: 1,
		},
		{
			name: "tool call empty ops",
			resp: Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "call_2",
					Type:     "function",
					Function: FunctionCall{Name: nightlyReviewToolName, Arguments: `{"ops":[]}`},
				}},
			},
			wantLen: 0,
		},
		{
			name: "unknown tool",
			resp: Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "call_3",
					Type:     "function",
					Function: FunctionCall{Name: "wrong_tool", Arguments: `{"ops":[]}`},
				}},
			},
			wantErr: true,
		},
		{
			name: "unknown field",
			resp: Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "call_4",
					Type:     "function",
					Function: FunctionCall{Name: nightlyReviewToolName, Arguments: `{"ops":[],"extra":1}`},
				}},
			},
			wantErr: true,
		},
		{
			name:    "fallback json array",
			resp:    Message{Role: "assistant", Content: `[{"action":"UPDATE","keyword":"典","meaning":"经典","reply_style":"太典了"}]`},
			wantLen: 1,
		},
		{
			name:    "invalid plain text",
			resp:    Message{Role: "assistant", Content: "今天没有新梗"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ops, _, err := parseNightlyReviewOps(tc.resp)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, tc.wantErr)
			}
			if !tc.wantErr && len(ops) != tc.wantLen {
				t.Fatalf("len(ops)=%d want=%d", len(ops), tc.wantLen)
			}
		})
	}
}

func TestSocialWebSearchLoop(t *testing.T) {
	spec := testDecisionSpec("测试人格", false, 40, 8192, 4)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "kskbl 啥意思"}}}
	var step int
	var searchedQuery string
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, msgs []Message, tools []ToolDefinition) (Message, error) {
		step++
		if step == 1 {
			if len(tools) != 2 {
				t.Fatalf("expected 2 tools on step 1, got %d", len(tools))
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "search_1",
					Type:     "function",
					Function: FunctionCall{Name: socialWebSearchToolName, Arguments: `{"query":"kskbl 是什么梗"}`},
				}},
			}, nil
		}
		if len(msgs) != 4 || msgs[3].Role != "tool" || !strings.Contains(textContent(msgs[3].Content), "口算卡比例") {
			t.Fatalf("unexpected tool message history: %+v", msgs)
		}
		return Message{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID:       "dec_1",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"这串我念了三遍才顺"}`},
			}},
		}, nil
	}}
	reg := NewRegistry()
	registerTestTool(t, reg, socialWebSearchToolName, func(_ context.Context, args json.RawMessage) (ToolResult, error) {
		var q struct{ Query string }
		_ = json.Unmarshal(args, &q)
		searchedQuery = q.Query
		return ToolResult{Content: "kskbl 常指口算卡比例等谐音梗"}, nil
	})
	d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, reg, Config{}, nil, nil)
	if status != "ok" || d.Action != "say" || searchedQuery != "kskbl 是什么梗" {
		t.Fatalf("unexpected result: status=%s d=%+v query=%q", status, d, searchedQuery)
	}
}

func TestSocialSearchAndSaveMeme(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	spec := testDecisionSpec("测试人格", true, 40, 8192, 4)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "曼波啥意思"}}}
	var step int
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, _ []Message, tools []ToolDefinition) (Message, error) {
		step++
		switch step {
		case 1:
			if len(tools) != 1 || tools[0].Function.Name != socialWebSearchToolName {
				t.Fatalf("expected only web_search on step 1 when meme missed, got %+v", tools)
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "s1",
					Type:     "function",
					Function: FunctionCall{Name: socialWebSearchToolName, Arguments: `{"query":"曼波 是什么梗"}`},
				}},
			}, nil
		case 2:
			if len(tools) != 3 {
				t.Fatalf("expected 3 tools after lookup, got %d", len(tools))
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{
						ID:       "m1",
						Type:     "function",
						Function: FunctionCall{Name: socialSaveMemeToolName, Arguments: `{"keyword":"曼波","meaning":"赛马娘诗歌剧魔性语音梗","reply_style":"曼波~ / 哦骂自力"}`},
					},
					{
						ID:       "d1",
						Type:     "function",
						Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"曼波~"}`},
					},
				},
			}, nil
		default:
			t.Fatalf("unexpected step %d", step)
			return Message{}, nil
		}
	}}
	reg := NewRegistry()
	registerTestTool(t, reg, socialWebSearchToolName, func(context.Context, json.RawMessage) (ToolResult, error) {
		return ToolResult{Content: "赛马娘待兼诗歌剧的魔性口癖"}, nil
	})
	registerTestTool(t, reg, socialSaveMemeToolName, func(_ context.Context, args json.RawMessage) (ToolResult, error) {
		var op memeOp
		_ = json.Unmarshal(args, &op)
		op.Action = "ADD"
		added, updated, _, err := store.MergeMemes("social", []memeOp{op}, maxMemeEntries)
		if err != nil {
			return ToolResult{}, err
		}
		return ToolResult{Content: fmt.Sprintf("saved %d/%d", added, updated)}, nil
	})
	d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, reg, Config{}, &toolTask{store: store, agentName: "social"}, nil)
	if status != "ok" || d.Action != "say" || d.Text != "曼波~" {
		t.Fatalf("unexpected result: status=%s d=%+v", status, d)
	}
	if got, err := store.ListMemesJSON("social"); err != nil || !strings.Contains(got, "曼波") || !strings.Contains(got, "诗歌剧") {
		t.Fatalf("expected meme saved to memes table, got: %s (err=%v)", got, err)
	}
}

func TestSearchMoegirl(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch q.Get("action") {
		case "query":
			switch q.Get("titles") {
			case "MJ宇宙":
				_, _ = w.Write([]byte(`{"query":{"pages":{"670555":{"pageid":670555,"title":"MJ宇宙","extract":"MJ宇宙指的是以二创角色“MJ蜘蛛侠”为核心的AI作品系列。"}}}}`))
			case "曼波(赛马娘)":
				_, _ = w.Write([]byte(`{"query":{"pages":{"12345":{"pageid":12345,"title":"曼波(赛马娘)","extract":"待兼诗歌剧的口癖。"}}}}`))
			default:
				_, _ = w.Write([]byte(`{"query":{"pages":{"-1":{"ns":0,"title":"` + q.Get("titles") + `","missing":""}}}}`))
			}
		case "opensearch":
			switch q.Get("search") {
			case "曼波":
				_, _ = w.Write([]byte(`["曼波",["曼波(赛马娘)","曼波舞"],["",""],["https://zh.moegirl.org.cn/a","https://zh.moegirl.org.cn/b"]]`))
			default:
				_, _ = w.Write([]byte(`["unknown",[],[],[]]`))
			}
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	got, err := searchMoegirl(context.Background(), srv.Client(), srv.URL, "MJ宇宙")
	if err != nil || !strings.Contains(got, "词条: MJ宇宙") || !strings.Contains(got, "MJ蜘蛛侠") {
		t.Fatalf("direct lookup failed: err=%v got=%q", err, got)
	}

	got, err = searchMoegirl(context.Background(), srv.Client(), srv.URL, "曼波")
	if err != nil || !strings.Contains(got, "词条: 曼波(赛马娘)") || !strings.Contains(got, "其他候选: 曼波舞") {
		t.Fatalf("opensearch fallback failed: err=%v got=%q", err, got)
	}

	got, err = searchMoegirl(context.Background(), srv.Client(), srv.URL, "不存在的词条")
	if err != nil || !strings.Contains(got, "未收录") {
		t.Fatalf("missing lookup failed: err=%v got=%q", err, got)
	}
}

func TestSocialMoegirlAndSaveMeme(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	spec := testDecisionSpec("测试人格", true, 40, 8192, 4)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "MJ宇宙是什么"}}}
	var step int
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, _ []Message, tools []ToolDefinition) (Message, error) {
		step++
		switch step {
		case 1:
			if len(tools) != 1 || tools[0].Function.Name != socialMoegirlToolName {
				t.Fatalf("expected only moegirl_search on step 1 when meme missed, got %+v", tools)
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "mg1",
					Type:     "function",
					Function: FunctionCall{Name: socialMoegirlToolName, Arguments: `{"query":"MJ宇宙"}`},
				}},
			}, nil
		case 2:
			if len(tools) != 3 {
				t.Fatalf("expected 3 tools after lookup, got %d", len(tools))
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{
						ID:       "m1",
						Type:     "function",
						Function: FunctionCall{Name: socialSaveMemeToolName, Arguments: `{"keyword":"MJ宇宙","meaning":"以二创角色MJ蜘蛛侠为核心的AI作品系列","reply_style":"工地盒饭78一份 / 67餐厅欢迎你"}`},
					},
					{
						ID:       "d1",
						Type:     "function",
						Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"78元不烧心盒饭警告"}`},
					},
				},
			}, nil
		default:
			t.Fatalf("unexpected step %d", step)
			return Message{}, nil
		}
	}}
	reg := NewRegistry()
	registerTestTool(t, reg, socialMoegirlToolName, func(_ context.Context, args json.RawMessage) (ToolResult, error) {
		var q struct{ Query string }
		_ = json.Unmarshal(args, &q)
		return ToolResult{Content: "词条: " + q.Query + "\n内容:\nMJ宇宙指的是以二创角色“MJ蜘蛛侠”为核心的AI作品系列。"}, nil
	})
	registerTestTool(t, reg, socialSaveMemeToolName, func(_ context.Context, args json.RawMessage) (ToolResult, error) {
		var op memeOp
		_ = json.Unmarshal(args, &op)
		op.Action = "ADD"
		added, updated, _, err := store.MergeMemes("social", []memeOp{op}, maxMemeEntries)
		if err != nil {
			return ToolResult{}, err
		}
		return ToolResult{Content: fmt.Sprintf("saved %d/%d", added, updated)}, nil
	})
	d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, reg, Config{}, &toolTask{store: store, agentName: "social"}, nil)
	if status != "ok" || d.Action != "say" || d.Text != "78元不烧心盒饭警告" {
		t.Fatalf("unexpected result: status=%s d=%+v", status, d)
	}
	if got, err := store.ListMemesJSON("social"); err != nil || !strings.Contains(got, "MJ宇宙") || !strings.Contains(got, "MJ蜘蛛侠") {
		t.Fatalf("expected meme saved to memes table, got: %s (err=%v)", got, err)
	}
}

func TestSocialMemeHitSkipsMandatoryLookup(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, _, _, err := store.MergeMemes("social", []memeOp{{Action: "ADD", Keyword: "MJ宇宙", Meaning: "MJ蜘蛛侠二创", ReplyStyle: "工地盒饭"}}, maxMemeEntries); err != nil {
		t.Fatal(err)
	}
	spec := testDecisionSpec("测试人格", true, 40, 8192, 4)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "又刷到MJ宇宙了"}}}
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, msgs []Message, tools []ToolDefinition) (Message, error) {
		if len(tools) != 3 {
			t.Fatalf("expected submit_decision unlocked immediately on meme hit, got %d tools", len(tools))
		}
		if strings.Contains(textContent(msgs[0].Content), "MJ宇宙") {
			t.Fatalf("system prompt should stay static and not embed memes, got: %s", textContent(msgs[0].Content))
		}
		var gotBatch socialBatch
		if err := json.Unmarshal([]byte(textContent(msgs[1].Content)), &gotBatch); err != nil {
			t.Fatal(err)
		}
		if len(gotBatch.MatchedMemes) != 1 || gotBatch.MatchedMemes[0].Keyword != "MJ宇宙" {
			t.Fatalf("expected matched meme supplemented in user JSON, got %+v", gotBatch.MatchedMemes)
		}
		return Message{
			Role: "assistant",
			ToolCalls: []ToolCall{{
				ID:       "d1",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"工地盒饭78一份"}`},
			}},
		}, nil
	}}
	reg := NewRegistry()
	registerTestTool(t, reg, socialMoegirlToolName, func(context.Context, json.RawMessage) (ToolResult, error) {
		t.Fatal("moegirl should not be forced when meme matched")
		return ToolResult{}, nil
	})
	registerTestTool(t, reg, socialSaveMemeToolName, func(context.Context, json.RawMessage) (ToolResult, error) { return ToolResult{}, nil })
	d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, reg, Config{}, &toolTask{store: store, agentName: "social"}, nil)
	if status != "ok" || d.Action != "say" || d.Text != "工地盒饭78一份" {
		t.Fatalf("unexpected result: status=%s d=%+v", status, d)
	}
}

func TestSocialMustLookupNudgesPlainText(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	spec := testDecisionSpec("测试人格", true, 40, 8192, 4)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "这是什么新梗"}}}
	var step int
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, _ []Message, tools []ToolDefinition) (Message, error) {
		step++
		switch step {
		case 1:
			return Message{Role: "assistant", Content: `{"action":"silent"}`}, nil
		case 2:
			if len(tools) != 1 || tools[0].Function.Name != socialMoegirlToolName {
				t.Fatalf("expected moegirl_search still required on step 2, got %+v", tools)
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "mg1",
					Type:     "function",
					Function: FunctionCall{Name: socialMoegirlToolName, Arguments: `{"query":"新梗"}`},
				}},
			}, nil
		case 3:
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "d1",
					Type:     "function",
					Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent"}`},
				}},
			}, nil
		default:
			t.Fatalf("unexpected step %d", step)
			return Message{}, nil
		}
	}}
	reg := NewRegistry()
	registerTestTool(t, reg, socialMoegirlToolName, func(context.Context, json.RawMessage) (ToolResult, error) { return ToolResult{Content: "未收录"}, nil })
	registerTestTool(t, reg, socialSaveMemeToolName, func(context.Context, json.RawMessage) (ToolResult, error) { return ToolResult{}, nil })
	d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, reg, Config{}, &toolTask{store: store, agentName: "social"}, nil)
	if status != "ok" || d.Action != "silent" || step != 3 {
		t.Fatalf("unexpected result: status=%s d=%+v step=%d", status, d, step)
	}
}

func TestSocialMustLookupRejectsEarlyDecision(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	spec := testDecisionSpec("测试人格", true, 40, 8192, 4)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "这个梗没听过"}}}
	var step int
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, msgs []Message, _ []ToolDefinition) (Message, error) {
		step++
		switch step {
		case 1:
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "early_dec",
					Type:     "function",
					Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent"}`},
				}},
			}, nil
		case 2:
			last := msgs[len(msgs)-1]
			if last.Role != "tool" || last.ToolCallID != "early_dec" || !strings.Contains(textContent(last.Content), "必须先调用") {
				t.Fatalf("expected tool rejection for early submit_decision, got %+v", last)
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "mg1",
					Type:     "function",
					Function: FunctionCall{Name: socialMoegirlToolName, Arguments: `{"query":"新梗"}`},
				}},
			}, nil
		case 3:
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "d1",
					Type:     "function",
					Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent"}`},
				}},
			}, nil
		default:
			t.Fatalf("unexpected step %d", step)
			return Message{}, nil
		}
	}}
	reg := NewRegistry()
	registerTestTool(t, reg, socialMoegirlToolName, func(context.Context, json.RawMessage) (ToolResult, error) { return ToolResult{Content: "未收录"}, nil })
	registerTestTool(t, reg, socialSaveMemeToolName, func(context.Context, json.RawMessage) (ToolResult, error) { return ToolResult{}, nil })
	d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, reg, Config{}, &toolTask{store: store, agentName: "social"}, nil)
	if status != "ok" || d.Action != "silent" || step != 3 {
		t.Fatalf("unexpected result: status=%s d=%+v step=%d", status, d, step)
	}
}

func TestSocialConfiguredMaxToolSteps(t *testing.T) {
	spec := testDecisionSpec("测试人格", false, 40, 8192, 1)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "查一下"}}}
	var step int
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, _ []Message, tools []ToolDefinition) (Message, error) {
		step++
		switch step {
		case 1:
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "mg1",
					Type:     "function",
					Function: FunctionCall{Name: socialMoegirlToolName, Arguments: `{"query":"MJ宇宙"}`},
				}},
			}, nil
		case 2:
			if len(tools) != 1 || tools[0].Function.Name != socialDecisionToolName {
				t.Fatalf("expected only submit_decision at step > MaxToolSteps=1, got %+v", tools)
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "d1",
					Type:     "function",
					Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"silent"}`},
				}},
			}, nil
		default:
			t.Fatalf("unexpected step %d", step)
			return Message{}, nil
		}
	}}
	reg := NewRegistry()
	registerTestTool(t, reg, socialMoegirlToolName, func(context.Context, json.RawMessage) (ToolResult, error) { return ToolResult{Content: "ok"}, nil })
	d, status := spec.Decide(context.Background(), model, Preset{Model: "social"}, batch, reg, Config{}, nil, nil)
	if status != "ok" || d.Action != "silent" || step != 2 {
		t.Fatalf("unexpected result: status=%s d=%+v step=%d", status, d, step)
	}
}

func TestSocialQuoteAudioAndImagesSync(t *testing.T) {
	// Mock ASR server for both quoted audio and current audio.
	asrCalls := 0
	asrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tools/asr" {
			http.NotFound(w, r)
			return
		}
		asrCalls++
		if asrCalls == 1 {
			_, _ = w.Write([]byte(`{"text":"引用里的语音内容"}`))
			return
		}
		_, _ = w.Write([]byte(`{"text":"当前发的语音内容"}`))
	}))
	defer asrSrv.Close()

	wavB64 := "base64://" + base64.StdEncoding.EncodeToString([]byte("RIFF\x24\x00\x00\x00WAVEfmt "))
	img1 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makeTestPNGBytes(32))
	img2 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makeTestPNGBytes(40))
	img3 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makeTestPNGBytes(48))
	img4 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makeTestPNGBytes(56))
	img5 := "data:image/png;base64," + base64.StdEncoding.EncodeToString(makeTestPNGBytes(64))

	cfg := Config{
		VisionPrompt: "统一识图提示词",
		ChatProviders: map[string]ProviderConfig{
			"web": {BaseURL: asrSrv.URL},
			"vp":  {BaseURL: "https://example.invalid"},
		},
		Tools:          ToolSettings{WebProvider: "web"},
		NoVisionModels: []NoVisionModel{{Provider: "chat", Model: "text-only"}},
		Default:        DefaultChannels{Vision: DefaultImage{Provider: "vp", Model: "v-model"}},
	}
	spec := AgentSpec{
		Name:         "social",
		Capabilities: AgentCapabilities{DecisionMode: true, Quote: true, Audio: true, Vision: true},
	}

	var visionSys, visionQuestion string
	var visionImages int
	model := fakeModel{fn: func(_ context.Context, _ Preset, msgs []Message) (Message, error) {
		if len(msgs) == 2 && msgs[0].Role == "system" {
			visionSys = textContent(msgs[0].Content)
			if parts, ok := msgs[1].Content.([]Part); ok {
				visionQuestion = parts[0].Text
				visionImages = len(parts) - 1
			}
		}
		return Message{Role: "assistant", Content: "画面里是一只戴墨镜的柴犬"}, nil
	}}

	ft := &fakeTransport{
		sent: make(chan sentMessage, 4),
		quote: QuotedMessage{
			UserID: "111",
			Name:   "张三",
			Text:   "看看这个梗",
			Audio:  wavB64,
			Images: []string{img1, img2, img3},
		},
	}

	// 1. Unified quote + audio + vision preprocessing (3 quoted + 2 current -> 4 images).
	in := Incoming{
		SelfID:  "bot",
		ID:      "m1",
		Kind:    "group",
		ChatID:  "g1",
		UserID:  "222",
		Name:    "李四",
		Text:    "笑死",
		ReplyID: "q1",
		Audio:   wavB64,
		Images:  []string{img4, img5},
	}
	prep, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: cfg, Spec: spec, Preset: Preset{Provider: "chat", Model: "text-only"},
		Incoming: in, Strict: false, Transport: ft, Model: model, HTTP: asrSrv.Client(), LogSource: "social",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ft.quoteCalls != 1 {
		t.Fatalf("expected 1 Quote call, got %d", ft.quoteCalls)
	}
	outText := prep.Incoming.Text
	if !strings.Contains(outText, "[引用内容]") || !strings.Contains(outText, `"张三"`) || !strings.Contains(outText, "看看这个梗") || !strings.Contains(outText, "[引用语音转写]\n引用里的语音内容") || !strings.Contains(outText, "[引用图片 3 张，附在本轮图片列表开头]") || !strings.Contains(outText, "[当前发言]\n笑死") || !strings.Contains(outText, "[语音转写]\n当前发的语音内容") {
		t.Fatalf("unexpected quoted/audio text: %q", outText)
	}
	if len(prep.ResolvedImages) != 4 || prep.ResolvedImages[0] != img1 || prep.ResolvedImages[3] != img4 {
		t.Fatalf("expected 3 quoted + 1 current = 4 images in order, got %d", len(prep.ResolvedImages))
	}
	if len(prep.DirectImages) != 0 || prep.KeepHasImage {
		t.Fatalf("expected interpreted images to be inlined as text, got direct=%d keepImg=%v", len(prep.DirectImages), prep.KeepHasImage)
	}
	if visionSys != "统一识图提示词" || visionImages != 4 || !strings.Contains(visionQuestion, "引用里的语音内容") {
		t.Fatalf("unexpected vision request: sys=%q images=%d q=%q", visionSys, visionImages, visionQuestion)
	}
	if !strings.Contains(outText, "[图片解读]\n画面里是一只戴墨镜的柴犬") {
		t.Fatalf("expected [图片解读] block, got %q", outText)
	}

	// 2. Preloaded quote avoids duplicate get_msg call, and unset web_provider degrades audio gracefully.
	noWebCfg := cfg
	noWebCfg.Tools.WebProvider = ""
	preloaded := &QuotedMessage{UserID: "333", Name: "王五", Text: "旧消息", Audio: wavB64}
	prep2, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: noWebCfg, Spec: spec, Preset: Preset{Provider: "chat", Model: "text-only"},
		Incoming: Incoming{SelfID: "bot", Kind: "group", ChatID: "g1", Text: "回一下", ReplyID: "q2", Audio: wavB64},
		Quote:    preloaded, Strict: false, Transport: ft, Model: model, LogSource: "social",
	})
	if err != nil {
		t.Fatal(err)
	}
	if ft.quoteCalls != 1 {
		t.Fatalf("preloaded quote should not trigger another Quote call, got %d", ft.quoteCalls)
	}
	if !strings.Contains(prep2.Incoming.Text, "[引用语音]") || !strings.Contains(prep2.Incoming.Text, "[语音]") {
		t.Fatalf("expected graceful audio fallback tags, got %q", prep2.Incoming.Text)
	}
}

func TestBuildSocialBatchHistoryAndReplyLinks(t *testing.T) {
	now := time.Now()
	rows := []StoredMessage{
		{ID: 10, MessageID: "m1", Role: "user", Speaker: "张三", UserID: "111", Content: "发张图", HasImage: true, Created: now.Add(-2 * time.Minute)},
		{ID: 11, MessageID: "m2", Role: "assistant", Speaker: "Bot", UserID: "bot", Content: "这是任务型Agent的回复", Created: now.Add(-1 * time.Minute)},
		{ID: 12, MessageID: "m3", Role: "user", Speaker: "李四", UserID: "222", Content: "[引用内容]\n原发言者 {\"name\":\"张三\",\"user_id\":\"111\"}\n发张图\n[当前发言]\n太典了", ReplyID: "m1", HasImage: true, Created: now},
	}
	batch := buildSocialBatch(rows, 12, true, []string{"data:image/png;base64,AA=="})
	if !batch.Waiting || len(batch.Lines) != 3 || len(batch.batchImages) != 1 {
		t.Fatalf("unexpected batch metadata: %+v", batch)
	}
	if batch.Lines[0].New || !strings.Contains(batch.Lines[0].Text, "[历史图片]") {
		t.Fatalf("historical direct image should become [历史图片], got %+v", batch.Lines[0])
	}
	if !batch.Lines[1].Self || batch.Lines[1].Text != "这是任务型Agent的回复" {
		t.Fatalf("task reply should be included as Self=true, got %+v", batch.Lines[1])
	}
	if !batch.Lines[2].New || batch.Lines[2].Reply != 1 || batch.Lines[2].UserID != "222" || strings.Contains(batch.Lines[2].Text, "[历史图片]") {
		t.Fatalf("current line should be New=true with reply_to=1 and no [历史图片], got %+v", batch.Lines[2])
	}
}

func TestSocialSkillAssetsAndScriptExecution(t *testing.T) {
	skillsRoot := t.TempDir()

	// 1. Static asset skill (like liangwenfeng-rheostat)
	rheoDir := filepath.Join(skillsRoot, "liangwenfeng-rheostat")
	if err := os.MkdirAll(filepath.Join(rheoDir, "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rheoDir, "SKILL.md"), []byte("---\nname: liangwenfeng-rheostat\ndescription: 发送滑动变阻器梗图\n---\n\n使用 assets/liang_zi.png\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rheoDir, "assets", "liang_zi.png"), makeTestPNGBytes(48), 0600); err != nil {
		t.Fatal(err)
	}

	// 2. Single-script skill
	scriptDir := filepath.Join(skillsRoot, "demo-skill")
	if err := os.MkdirAll(filepath.Join(scriptDir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scriptDir, "SKILL.md"), []byte("---\nname: demo-skill\ndescription: 演示脚本技能\n---\n\n运行脚本\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scriptDir, "scripts", "demo.py"), []byte("print('ok')\n"), 0600); err != nil {
		t.Fatal(err)
	}

	skills, err := loadSkills(skillsRoot)
	if err != nil {
		t.Fatal(err)
	}
	c := Config{DataDir: t.TempDir(), Tools: ToolSettings{SkillsDir: skillsRoot}}
	socialTask := &toolTask{}
	defer func() {
		if socialTask.dir != "" {
			_ = os.RemoveAll(socialTask.dir)
		}
	}()

	spec := AgentSpec{
		Name:   "social",
		Prompt: "测试人格",
		Config: AgentBasicConfig{MaxReplyChars: 40, ContextBytes: 16384, RequestSeconds: 5, MaxSteps: 6},
		Capabilities: AgentCapabilities{
			DecisionMode:   true,
			MoegirlSearch:  true,
			ReadSkill:      true,
			AttachFile:     true,
			RunSkill:       true,
			Shell:          false,
			Memes:          true,
			MemeLookupGate: true,
		},
	}
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "档位停小南梁"}}}

	// Build registry using shared BuildAgentRegistry (with Shell=false).
	reg, err := BuildAgentRegistry(c, spec, skills, CapabilityDeps{})
	if err != nil {
		t.Fatal(err)
	}

	// Case A: read_skill on step 1 satisfies lookup gate; step 2 attaches image + image-only say.
	var step int
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, msgs []Message, tools []ToolDefinition) (Message, error) {
		step++
		switch step {
		case 1:
			// Must expose read_skill alongside moegirl_search even before lookup.
			hasRead := false
			for _, td := range tools {
				if td.Function.Name == socialReadSkillToolName {
					hasRead = true
				}
				if td.Function.Name == socialDecisionToolName {
					t.Fatalf("submit_decision should not be exposed before lookup/read_skill")
				}
			}
			if !hasRead {
				t.Fatalf("expected read_skill on step 1, got %+v", tools)
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "rs1",
					Type:     "function",
					Function: FunctionCall{Name: socialReadSkillToolName, Arguments: `{"name":"liangwenfeng-rheostat"}`},
				}},
			}, nil
		case 2:
			last := msgs[len(msgs)-1]
			if !strings.Contains(textContent(last.Content), "assets/liang_zi.png") {
				t.Fatalf("expected staged asset note in read_skill output, got %q", textContent(last.Content))
			}
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{
					{
						ID:       "af1",
						Type:     "function",
						Function: FunctionCall{Name: socialAttachFileToolName, Arguments: `{"paths":["assets/liang_zi.png"]}`},
					},
					{
						ID:       "dec1",
						Type:     "function",
						Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":""}`},
					},
				},
			}, nil
		default:
			t.Fatalf("unexpected step %d", step)
			return Message{}, nil
		}
	}}

	d, status := spec.Decide(t.Context(), model, Preset{Model: "social"}, batch, reg, c, socialTask, nil)
	if status != "ok" || d.Action != "say" || d.Text != "" || len(d.Attachments) != 1 || d.Attachments[0].Name != "liang_zi.png" {
		t.Fatalf("unexpected image-only skill decision: status=%s d=%+v", status, d)
	}
	if cand := formatSocialCandidate(d.Text, d.Attachments); cand != "[图片: liang_zi.png]" {
		t.Fatalf("unexpected formatted candidate: %q", cand)
	}

	// Case B: run_command MUST reject arbitrary shell command when Capabilities.Shell=false.
	shellCtx := context.WithValue(t.Context(), taskKey{}, socialTask)
	if _, err := invoke(shellCtx, reg, "run_command", `{"command":"echo hacked"}`); err == nil {
		t.Fatal("expected arbitrary shell command to be rejected when shell capability is disabled")
	}

	// Case C: Failed attach_file paired with submit_decision must NOT finalize decision; allows retry & deduplicates attachments.
	var retryStep int
	retryModel := toolCaptureModel{fn: func(_ context.Context, _ Preset, msgs []Message, _ []ToolDefinition) (Message, error) {
		retryStep++
		switch retryStep {
		case 1:
			return Message{Role: "assistant", ToolCalls: []ToolCall{{
				ID:       "rs_r",
				Type:     "function",
				Function: FunctionCall{Name: socialReadSkillToolName, Arguments: `{"name":"liangwenfeng-rheostat"}`},
			}}}, nil
		case 2:
			// Wrong filename paired with submit_decision -> must be rejected back to model!
			return Message{Role: "assistant", ToolCalls: []ToolCall{
				{ID: "af_bad", Type: "function", Function: FunctionCall{Name: socialAttachFileToolName, Arguments: `{"paths":["assets/missing.png"]}`}},
				{ID: "dec_early", Type: "function", Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"梁子"}`}},
			}}, nil
		case 3:
			last := msgs[len(msgs)-1]
			if last.Role != "tool" || last.ToolCallID != "dec_early" || !strings.Contains(textContent(last.Content), "未生效") {
				t.Fatalf("expected deferred decision rejection tool message, got %+v", last)
			}
			// Attach the same file twice to verify deduplication.
			return Message{Role: "assistant", ToolCalls: []ToolCall{
				{ID: "af_ok1", Type: "function", Function: FunctionCall{Name: socialAttachFileToolName, Arguments: `{"paths":["assets/liang_zi.png"]}`}},
				{ID: "af_ok2", Type: "function", Function: FunctionCall{Name: socialAttachFileToolName, Arguments: `{"paths":["assets/liang_zi.png"]}`}},
				{ID: "dec_ok", Type: "function", Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"梁子"}`}},
			}}, nil
		default:
			t.Fatalf("unexpected retry step %d", retryStep)
			return Message{}, nil
		}
	}}
	d2, status2 := spec.Decide(t.Context(), retryModel, Preset{Model: "social"}, batch, reg, c, socialTask, nil)
	if status2 != "ok" || d2.Action != "say" || d2.Text != "梁子" || len(d2.Attachments) != 1 || retryStep != 3 {
		t.Fatalf("unexpected retry/dedupe result: status=%s step=%d d=%+v", status2, retryStep, d2)
	}
}

func TestSocialBudgetTrimsOldMemesAndReportsOversizeDetail(t *testing.T) {
	store, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	hugeMeaning := strings.Repeat("很长的旧梗解释说明", 120)
	if _, _, _, err := store.MergeMemes("social", []memeOp{
		{Action: "ADD", Keyword: "旧梗", Meaning: hugeMeaning, ReplyStyle: "旧接法"},
	}, maxMemeEntries); err != nil {
		t.Fatal(err)
	}

	// Budget is large enough for sys + tools + 1 new line, but too small if old history + huge meme stay attached.
	spec := testDecisionSpec("测试人格", true, 40, 2600, 4)
	batch := socialBatch{Lines: []socialLine{
		{Number: 1, New: false, Text: "早前提过一次旧梗"},
		{Number: 2, New: true, Text: "现在只发个问号?"},
	}}
	var gotBatch socialBatch
	model := fakeModel{fn: func(_ context.Context, _ Preset, msgs []Message) (Message, error) {
		if err := json.Unmarshal([]byte(textContent(msgs[1].Content)), &gotBatch); err != nil {
			t.Fatal(err)
		}
		return Message{Role: "assistant", Content: `{"action":"silent"}`}, nil
	}}
	_, status := spec.Decide(t.Context(), model, Preset{Model: "social"}, batch, nil, Config{}, &toolTask{store: store, agentName: "social"}, nil)
	if status != "ok" || len(gotBatch.Lines) != 1 || len(gotBatch.MatchedMemes) != 0 {
		t.Fatalf("expected old line and its meme to be trimmed instead of oversize, got status=%s batch=%+v", status, gotBatch)
	}

	// Tiny budget triggers oversize with detailed diagnostic breakdown.
	tinySpec := testDecisionSpec("测试人格", false, 40, 200, 4)
	d, status := tinySpec.Decide(t.Context(), model, Preset{Model: "social"}, socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "hi"}}}, nil, Config{}, nil, nil)
	if status != "oversize" || !strings.Contains(d.errDetail, "budget=200") || !strings.Contains(d.errDetail, "sys=") || !strings.Contains(d.errDetail, "tools=") || !strings.Contains(d.errDetail, "user=") {
		t.Fatalf("expected oversize with byte breakdown, got status=%s detail=%q", status, d.errDetail)
	}
}

func TestSocialPlainTextAfterToolNudgesToSubmitDecision(t *testing.T) {
	spec := testDecisionSpec("测试人格", false, 100, 16384, 6)
	batch := socialBatch{Lines: []socialLine{{Number: 1, New: true, Text: "用 bili-video-reader 读一下"}}}

	var step int
	var sawSkillReminder, sawPlainTextNudge bool
	model := toolCaptureModel{fn: func(_ context.Context, _ Preset, msgs []Message, _ []ToolDefinition) (Message, error) {
		step++
		switch step {
		case 1:
			return Message{Role: "assistant", ToolCalls: []ToolCall{{
				ID:       "rs1",
				Type:     "function",
				Function: FunctionCall{Name: socialReadSkillToolName, Arguments: `{"name":"bili-video-reader"}`},
			}}}, nil
		case 2:
			if strings.Contains(textContent(msgs[len(msgs)-1].Content), "[社交模式提醒]") {
				sawSkillReminder = true
			}
			// Simulate model slipping into plain text after reading skill (exact 21:01:54 bug).
			return Message{Role: "assistant", Content: "读完了 99秒 2.1万播 核心问题：明年是继续当牛马还是当懒羊羊"}, nil
		case 3:
			last := msgs[len(msgs)-1]
			if last.Role == "user" && strings.Contains(textContent(last.Content), "请勿直接输出纯文本") {
				sawPlainTextNudge = true
			}
			return Message{Role: "assistant", ToolCalls: []ToolCall{{
				ID:       "dec1",
				Type:     "function",
				Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":1,"text":"读完了 99秒 2.1万播 核心问题：明年是继续当牛马还是当懒羊羊"}`},
			}}}, nil
		default:
			t.Fatalf("unexpected step %d", step)
			return Message{}, nil
		}
	}}

	reg := NewRegistry()
	registerTestTool(t, reg, socialReadSkillToolName, func(context.Context, json.RawMessage) (ToolResult, error) {
		return ToolResult{Content: "# bili-video-reader\n读取视频并返回总结"}, nil
	})
	d, status := spec.Decide(t.Context(), model, Preset{Model: "social"}, batch, reg, Config{}, nil, nil)
	if status != "ok" || d.Action != "say" || !strings.Contains(d.Text, "2.1万播") || !sawSkillReminder || !sawPlainTextNudge || step != 3 {
		t.Fatalf("expected auto-nudge recovery, got status=%s step=%d reminder=%v nudge=%v d=%+v", status, step, sawSkillReminder, sawPlainTextNudge, d)
	}

	// Verify it only nudges once (still returns invalid if model persists with plain text).
	stubbornCalls := 0
	stubbornModel := toolCaptureModel{fn: func(_ context.Context, _ Preset, _ []Message, _ []ToolDefinition) (Message, error) {
		stubbornCalls++
		return Message{Role: "assistant", Content: "我就不调工具"}, nil
	}}
	_, status2 := spec.Decide(t.Context(), stubbornModel, Preset{Model: "social"}, batch, nil, Config{}, nil, nil)
	if status2 != "invalid" || stubbornCalls != 2 {
		t.Fatalf("expected single nudge then invalid, got status=%s calls=%d", status2, stubbornCalls)
	}
}
