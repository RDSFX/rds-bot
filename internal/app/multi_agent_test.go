package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMultiAgentConfigRoutingAndOverrides(t *testing.T) {
	dir := t.TempDir()
	providerDir := filepath.Join(dir, ".provider")
	chatDir := filepath.Join(providerDir, ".chat")
	agentRoot := filepath.Join(dir, ".agent")
	for _, d := range []string{chatDir, filepath.Join(agentRoot, "task"), filepath.Join(agentRoot, "social"), filepath.Join(agentRoot, "coder")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON := func(path string, v any) {
		t.Helper()
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(b, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(filepath.Join(dir, "app.json"), map[string]any{"database": "postgres://test@localhost/test", "data_dir": "data"})
	writeJSON(filepath.Join(dir, "onebot.json"), map[string]any{"url": "ws://127.0.0.1:3001"})
	writeJSON(filepath.Join(dir, "access.json"), map[string]any{"private": true, "groups": []string{"g1", "g2", "g3"}, "users": []string{}, "admins": []string{"admin"}})
	writeJSON(filepath.Join(dir, "limits.json"), map[string]any{})
	writeJSON(filepath.Join(dir, "tools.json"), map[string]any{"web_provider": "demo"})
	writeJSON(filepath.Join(chatDir, "demo.json"), map[string]any{"base_url": "http://127.0.0.1:8080/v1", "api_key": "k"})
	writeJSON(filepath.Join(providerDir, "default.json"), map[string]any{"chat": "demo"})

	writeJSON(filepath.Join(agentRoot, "task", "config.json"), map[string]any{"provider": "demo", "model": "chat", "request_seconds": 45, "max_steps": 200})
	writeJSON(filepath.Join(agentRoot, "task", "capabilities.json"), map[string]any{"quote": true, "current_time": true})
	_ = os.WriteFile(filepath.Join(agentRoot, "task", "prompt.md"), []byte("你是任务助手"), 0600)

	writeJSON(filepath.Join(agentRoot, "social", "config.json"), map[string]any{"provider": "demo", "model": "flash", "max_reply_chars": 80, "max_replies_per_minute": 5})
	writeJSON(filepath.Join(agentRoot, "social", "capabilities.json"), map[string]any{"decision_mode": true, "moegirl_search": true, "memes": true, "meme_lookup_gate": true})
	_ = os.WriteFile(filepath.Join(agentRoot, "social", "prompt.md"), []byte("你是群友"), 0600)

	writeJSON(filepath.Join(agentRoot, "coder", "config.json"), map[string]any{"provider": "demo", "model": "pro"})
	writeJSON(filepath.Join(agentRoot, "coder", "capabilities.json"), map[string]any{"current_time": true, "short_url": true})
	_ = os.WriteFile(filepath.Join(agentRoot, "coder", "prompt.md"), []byte("你是代码专家"), 0600)

	// Global ambient="social", g1 overrides mention="coder" (inherits ambient="social"),
	// g2 explicitly disables ambient="", g3 inherits both.
	writeJSON(filepath.Join(agentRoot, "routing.json"), map[string]any{
		"private": "task",
		"mention": "task",
		"ambient": "social",
		"groups": map[string]any{
			"g1": map[string]any{"mention": "coder"},
			"g2": map[string]any{"ambient": ""},
		},
	})

	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	if p, ok := cfg.PrivateAgent(); !ok || p.Name != "task" {
		t.Fatalf("private agent = %+v %v", p, ok)
	}
	if m1, ok := cfg.MentionAgent("g1"); !ok || m1.Name != "coder" || m1.Preset.Model != "pro" {
		t.Fatalf("g1 mention agent = %+v %v", m1, ok)
	}
	if a1, ok := cfg.AmbientAgent("g1"); !ok || a1.Name != "social" {
		t.Fatalf("g1 ambient agent = %+v %v", a1, ok)
	}
	if _, ok := cfg.AmbientAgent("g2"); ok {
		t.Fatalf("g2 ambient should be explicitly disabled")
	}
	if m3, ok := cfg.MentionAgent("g3"); !ok || m3.Name != "task" {
		t.Fatalf("g3 mention agent = %+v %v", m3, ok)
	}
	if a3, ok := cfg.AmbientAgent("g3"); !ok || a3.Name != "social" {
		t.Fatalf("g3 ambient agent = %+v %v", a3, ok)
	}

	// Build registries and verify each Agent only gets its enabled shared capabilities.
	regs, _, err := BuildAgentRegistries(cfg, CapabilityDeps{})
	if err != nil {
		t.Fatalf("BuildAgentRegistries failed: %v", err)
	}
	if !regs["task"].hasTool("current_time") || regs["task"].hasTool("moegirl_search") || regs["task"].hasTool("short_url") {
		t.Fatalf("unexpected task tools: %+v", regs["task"].Definitions())
	}
	if !regs["social"].hasTool("moegirl_search") || !regs["social"].hasTool("save_meme") || regs["social"].hasTool("current_time") {
		t.Fatalf("unexpected social tools: %+v", regs["social"].Definitions())
	}
	if !regs["coder"].hasTool("current_time") || !regs["coder"].hasTool("short_url") || regs["coder"].hasTool("save_meme") {
		t.Fatalf("unexpected coder tools: %+v", regs["coder"].Definitions())
	}

	// Verify max_steps=200 (no upper cap) loaded cleanly.
	if cfg.Agents["task"].Config.MaxSteps != 200 {
		t.Fatalf("expected max_steps=200, got %d", cfg.Agents["task"].Config.MaxSteps)
	}

	// Negative max_steps must fail validation.
	writeJSON(filepath.Join(agentRoot, "task", "config.json"), map[string]any{"provider": "demo", "model": "chat", "max_steps": -1})
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("expected negative max_steps error")
	}

	// Empty provider or model must fail validation.
	writeJSON(filepath.Join(agentRoot, "task", "config.json"), map[string]any{"provider": "", "model": "chat"})
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("expected empty provider error")
	}
	writeJSON(filepath.Join(agentRoot, "task", "config.json"), map[string]any{"provider": "demo", "model": ""})
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("expected empty model error")
	}
	writeJSON(filepath.Join(agentRoot, "task", "config.json"), map[string]any{"provider": "demo", "model": "chat"})

	// Unknown agent reference in routing.json must fail validation.
	writeJSON(filepath.Join(agentRoot, "routing.json"), map[string]any{"private": "ghost", "mention": "task", "ambient": ""})
	if _, err := LoadConfig(dir); err == nil {
		t.Fatal("expected unknown agent reference error")
	}
}

func TestProviderPerAgentSwitchingAndReset(t *testing.T) {
	dir := t.TempDir()
	c := testConfig()
	c.Directory = dir
	c.ChatProviders = map[string]ProviderConfig{"test": {BaseURL: "https://example.invalid"}}
	idFlash := stableModelID("test", "model-flash")
	idPro := stableModelID("test", "model-pro")
	c.Models = map[string]ModelInfo{
		idFlash: {ID: idFlash, Provider: "test", Name: "model-flash"},
		idPro:   {ID: idPro, Provider: "test", Name: "model-pro"},
	}
	c.Presets = map[string]Preset{
		idFlash: {ID: idFlash, Provider: "test", Model: "model-flash"},
		idPro:   {ID: idPro, Provider: "test", Model: "model-pro"},
	}
	c.DefaultModelID = idFlash
	if err := writeListedModelsYAML(filepath.Join(dir, "listed_models.yaml"), c.Models); err != nil {
		t.Fatal(err)
	}

	amb := "social"
	c.Agents = map[string]AgentSpec{
		"task": {
			Name:   "task",
			Prompt: "TASK",
			Config: AgentBasicConfig{Provider: "test", Model: "model-flash", MaxSteps: 3},
			Preset: c.Presets[idFlash],
		},
		"social": {
			Name:         "social",
			Prompt:       "SOCIAL",
			Config:       AgentBasicConfig{Provider: "test", Model: "model-flash", ContextBytes: 8192, RequestSeconds: 5, MaxSteps: 3, MaxReplyChars: 40, MaxRepliesPerMinute: 10},
			Capabilities: AgentCapabilities{DecisionMode: true},
			Preset:       c.Presets[idFlash],
		},
	}
	c.Routing = AgentRouting{
		Private: "task",
		Mention: "task",
		Groups:  map[string]GroupRouteOverride{"group": {Ambient: &amb}},
	}

	seenModels := make(chan string, 10)
	model := fakeModel{fn: func(_ context.Context, p Preset, msgs []Message) (Message, error) {
		seenModels <- p.Model
		if strings.Contains(textContent(msgs[0].Content), "SOCIAL") {
			var batch socialBatch
			_ = json.Unmarshal([]byte(textContent(msgs[1].Content)), &batch)
			last := batch.Lines[len(batch.Lines)-1]
			return Message{Role: "assistant", Content: fmt.Sprintf(`{"action":"say","target":%d,"text":"ok-%s"}`, last.Number, p.Model)}, nil
		}
		return Message{Role: "assistant", Content: "task:" + p.Model}, nil
	}}

	b, store, tr := setupBot(t, c, model)
	groupAdmin := func(id, text string) Incoming {
		return Incoming{SelfID: "bot", ID: id, Kind: "group", ChatID: "group", UserID: "admin", Name: "Admin", Text: text}
	}

	// 1. /provider shows per-Agent default models.
	receive(t, b, groupAdmin("p1", "/provider"))
	listOut := awaitSent(t, tr).Text
	if !strings.Contains(listOut, "- social: test/model-flash（默认）") || !strings.Contains(listOut, "- task: test/model-flash（默认）") {
		t.Fatalf("unexpected /provider output:\n%s", listOut)
	}

	// 2. Switch ONLY social to model #2 (model-pro) via /provider social 2; task stays on model-flash!
	receive(t, b, groupAdmin("p2", "/provider social 2"))
	if got := awaitSent(t, tr).Text; !strings.Contains(got, "Agent social") || !strings.Contains(got, "model-pro") {
		t.Fatalf("unexpected switch reply: %s", got)
	}

	// Verify DB persistence in sessions.agent_presets.
	saved, err := store.SessionAgentPresets("bot:group:group")
	if err != nil || saved["social"] != idPro || saved["task"] != "" {
		t.Fatalf("unexpected persisted agent_presets: %+v err=%v", saved, err)
	}

	// 3. Ambient message -> social uses model-pro!
	receive(t, b, Incoming{SelfID: "bot", ID: "m1", Kind: "group", ChatID: "group", UserID: "u1", Name: "张三", Text: "嗨"})
	checkDecision(t, store, 1, "sent")
	awaitSent(t, tr)
	if got := <-seenModels; got != "model-pro" {
		t.Fatalf("expected social to use model-pro, got %q", got)
	}

	// 4. @Bot message -> task still uses its default model-flash!
	receive(t, b, Incoming{SelfID: "bot", ID: "m2", Kind: "group", ChatID: "group", UserID: "u1", Name: "张三", Text: "问个事", Mention: true})
	if got := awaitSent(t, tr).Text; got != "task:model-flash" {
		t.Fatalf("expected task to stay on model-flash, got %q", got)
	}
	<-seenModels

	// 5. Unknown agent returns helpful message.
	receive(t, b, groupAdmin("p3", "/provider ghost 1"))
	if got := awaitSent(t, tr).Text; !strings.Contains(got, "未知 Agent：ghost") {
		t.Fatalf("unexpected unknown agent reply: %s", got)
	}

	// 6. Reset social back to default -> uses model-flash again!
	receive(t, b, groupAdmin("p4", "/provider social reset"))
	if got := awaitSent(t, tr).Text; !strings.Contains(got, "恢复默认模型") || !strings.Contains(got, "model-flash") {
		t.Fatalf("unexpected reset reply: %s", got)
	}
	receive(t, b, Incoming{SelfID: "bot", ID: "m3", Kind: "group", ChatID: "group", UserID: "u1", Name: "张三", Text: "再来一句"})
	checkDecision(t, store, 2, "sent")
	awaitSent(t, tr)
	if got := <-seenModels; got != "model-flash" {
		t.Fatalf("expected social after reset to use model-flash, got %q", got)
	}
}

func TestMultiAgentRuntimeRoutingAndSharedCapabilities(t *testing.T) {
	c := testConfig()
	c.Access.Groups = []string{"g-social", "g-direct-ambient"}
	coderName := "coder"
	socialName := "social"
	helperName := "helper"

	// 1. coder: direct-reply Agent with pinned model, custom prompt, memes+current_time enabled!
	c.Agents["coder"] = AgentSpec{
		Name:   "coder",
		Prompt: "CODER_PROMPT",
		Config: AgentBasicConfig{RequestSeconds: 5, MaxSteps: 3},
		Capabilities: AgentCapabilities{
			CurrentTime: true,
			Memes:       true,
		},
		Preset: Preset{Provider: "test", Model: "coder-model"},
	}
	// 2. social: decision-mode Agent that also turns on current_time shared capability!
	c.Agents["social"] = AgentSpec{
		Name:   "social",
		Prompt: "SOCIAL_PROMPT",
		Config: AgentBasicConfig{
			ShadowMode:          false,
			WindowMessages:      10,
			ContextBytes:        8192,
			RequestSeconds:      5,
			MaxSteps:            4,
			MaxReplyChars:       40,
			MaxRepliesPerMinute: 10,
		},
		Capabilities: AgentCapabilities{
			DecisionMode: true,
			CurrentTime:  true,
		},
		Preset: Preset{Provider: "test", Model: "social-model"},
	}
	// 3. helper: direct-reply Agent routed as ambient (non-@ messages reply directly without @Bot).
	c.Agents["helper"] = AgentSpec{
		Name:   "helper",
		Prompt: "HELPER_PROMPT",
		Config: AgentBasicConfig{RequestSeconds: 5, MaxSteps: 2},
		Preset: Preset{Provider: "test", Model: "helper-model"},
	}
	c.Routing = AgentRouting{
		Private: "task",
		Mention: "task",
		Ambient: "",
		Groups: map[string]GroupRouteOverride{
			"g-social":         {Mention: &coderName, Ambient: &socialName},
			"g-direct-ambient": {Ambient: &helperName},
		},
	}

	var socialCalledTime bool
	var coderSawMeme bool
	model := fakeModel{fn: func(_ context.Context, p Preset, msgs []Message) (Message, error) {
		sys := textContent(msgs[0].Content)
		switch p.Model {
		case "coder-model":
			if sys != "CODER_PROMPT" {
				t.Errorf("expected CODER_PROMPT, got %q", sys)
			}
			if strings.Contains(textContent(msgs[1].Content), "[命中梗库参考]") && strings.Contains(textContent(msgs[1].Content), "测试梗") {
				coderSawMeme = true
			}
			if len(msgs) == 2 {
				return Message{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID:       "coder_t1",
						Type:     "function",
						Function: FunctionCall{Name: "current_time", Arguments: `{"timezone":"Asia/Shanghai"}`},
					}},
				}, nil
			}
			return Message{Role: "assistant", Content: "coder回复"}, nil
		case "social-model":
			if !strings.Contains(sys, "SOCIAL_PROMPT") {
				t.Errorf("expected SOCIAL_PROMPT, got %q", sys)
			}
			var batch socialBatch
			if err := json.Unmarshal([]byte(textContent(msgs[1].Content)), &batch); err != nil {
				return Message{}, err
			}
			// Step 1: call shared current_time tool inside decision mode!
			if len(msgs) == 2 {
				if len(batch.Lines) != 3 || batch.Lines[1].Text != "coder回复" || !batch.Lines[2].New {
					t.Errorf("expected social batch to include prior coder exchange + new line, got %+v", batch.Lines)
				}
				return Message{
					Role: "assistant",
					ToolCalls: []ToolCall{{
						ID:       "t1",
						Type:     "function",
						Function: FunctionCall{Name: "current_time", Arguments: `{"timezone":"Asia/Shanghai"}`},
					}},
				}, nil
			}
			if msgs[len(msgs)-1].Role == "tool" && strings.Contains(textContent(msgs[len(msgs)-1].Content), "+08:00") {
				socialCalledTime = true
			}
			last := batch.Lines[len(batch.Lines)-1]
			return Message{
				Role: "assistant",
				ToolCalls: []ToolCall{{
					ID:       "d1",
					Type:     "function",
					Function: FunctionCall{Name: socialDecisionToolName, Arguments: `{"action":"say","target":` + string(rune('0'+last.Number)) + `,"text":"社交已查时间"}`},
				}},
			}, nil
		case "helper-model":
			if sys != "HELPER_PROMPT" {
				t.Errorf("expected HELPER_PROMPT, got %q", sys)
			}
			return Message{Role: "assistant", Content: "helper无@直答"}, nil
		default:
			return Message{Role: "assistant", Content: "task回复"}, nil
		}
	}}

	b, s, tr := setupBot(t, c, model)
	if _, _, _, err := s.MergeMemes("coder", []memeOp{{Action: "ADD", Keyword: "测试梗", Meaning: "用于验证直答Agent复用梗库", ReplyStyle: "复用了"}}, maxMemeEntries); err != nil {
		t.Fatal(err)
	}

	// 1. @Bot in g-social routes to coder (direct mode + meme reuse!).
	mCoder := Incoming{SelfID: "bot", ID: "m1", Kind: "group", ChatID: "g-social", UserID: "u1", Name: "张三", Text: "讲个测试梗", Mention: true}
	receive(t, b, mCoder)
	if got := awaitSent(t, tr); got.Text != "coder回复" {
		t.Fatalf("expected coder reply, got %+v", got)
	}
	if !coderSawMeme {
		t.Fatal("expected direct-reply coder agent to reuse memes capability")
	}
	waitFor(t, func() bool {
		var cnt int
		return s.db.QueryRow("SELECT count(*) FROM messages WHERE session=$1 AND role IN ('user','assistant') AND content<>''", mCoder.Key()).Scan(&cnt) == nil && cnt == 2
	})

	// 2. Non-@ in g-social routes to social (decision mode + shared current_time tool!).
	mSocial := Incoming{SelfID: "bot", ID: "m2", Kind: "group", ChatID: "g-social", UserID: "u1", Name: "张三", Text: "现在几点了"}
	receive(t, b, mSocial)
	checkDecision(t, s, 1, "sent")
	if got := awaitSent(t, tr); got.Text != "社交已查时间" {
		t.Fatalf("expected social reply, got %+v", got)
	}
	if !socialCalledTime {
		t.Fatal("expected decision-mode social agent to execute shared current_time tool")
	}

	// 3. Non-@ in g-direct-ambient routes to helper (direct mode without @Bot!).
	mHelper := Incoming{SelfID: "bot", ID: "m3", Kind: "group", ChatID: "g-direct-ambient", UserID: "u1", Name: "张三", Text: "直接问"}
	receive(t, b, mHelper)
	if got := awaitSent(t, tr); got.Text != "helper无@直答" {
		t.Fatalf("expected helper direct ambient reply, got %+v", got)
	}

	// 4. Private chat routes to global private="task".
	receive(t, b, input("m4", "私聊问"))
	if got := awaitSent(t, tr); got.Text != "task回复" {
		t.Fatalf("expected task private reply, got %+v", got)
	}

	// Verify unified DB schema:
	// (a) messages table carries route (private / mention / ambient) and agent across all flows.
	checkMsgRoute := func(msgID, wantRoute, wantAgent string) {
		t.Helper()
		var gotRoute, gotAgent string
		if err := s.db.QueryRow("SELECT route, agent FROM messages WHERE message_id=$1 AND role='user'", msgID).Scan(&gotRoute, &gotAgent); err != nil {
			t.Fatalf("query message %s failed: %v", msgID, err)
		}
		if gotRoute != wantRoute || gotAgent != wantAgent {
			t.Fatalf("message %s got route=%q agent=%q, want route=%q agent=%q", msgID, gotRoute, gotAgent, wantRoute, wantAgent)
		}
	}
	checkMsgRoute("m1", RouteMention, "coder")
	checkMsgRoute("m2", RouteAmbient, "social")
	checkMsgRoute("m3", RouteAmbient, "helper")
	checkMsgRoute("m4", RoutePrivate, "task")

	// (b) decisions table carries agent & route provenance.
	var decAgent, decRoute string
	if err := s.db.QueryRow("SELECT agent, route FROM decisions WHERE id=1").Scan(&decAgent, &decRoute); err != nil {
		t.Fatalf("query decision failed: %v", err)
	}
	if decAgent != "social" || decRoute != RouteAmbient {
		t.Fatalf("decision got agent=%q route=%q, want social/ambient", decAgent, decRoute)
	}

	// (c) unified tool_calls table records BOTH direct-mode (coder) AND decision-mode (social) tool calls with agent provenance!
	var coderToolStatus, coderToolRoute string
	var coderTaskID int64
	if err := s.db.QueryRow("SELECT status, route, COALESCE(task_id,0) FROM tool_calls WHERE agent='coder' AND name='current_time'").Scan(&coderToolStatus, &coderToolRoute, &coderTaskID); err != nil {
		t.Fatalf("query coder tool_call failed: %v", err)
	}
	if coderToolStatus != "completed" || coderToolRoute != RouteMention || coderTaskID <= 0 {
		t.Fatalf("unexpected coder tool_call: status=%q route=%q task_id=%d", coderToolStatus, coderToolRoute, coderTaskID)
	}

	var socialToolStatus, socialToolRoute, socialToolResult string
	var socialDecisionID int64
	if err := s.db.QueryRow("SELECT status, route, result, COALESCE(decision_id,0) FROM tool_calls WHERE agent='social' AND name='current_time'").Scan(&socialToolStatus, &socialToolRoute, &socialToolResult, &socialDecisionID); err != nil {
		t.Fatalf("query social tool_call failed: %v", err)
	}
	if socialToolStatus != "completed" || socialToolRoute != RouteAmbient || socialDecisionID != 1 || !strings.Contains(socialToolResult, "+08:00") {
		t.Fatalf("unexpected social tool_call: status=%q route=%q decision_id=%d result=%q", socialToolStatus, socialToolRoute, socialDecisionID, socialToolResult)
	}
}
