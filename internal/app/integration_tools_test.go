package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func invoke(ctx context.Context, r *Registry, name, args string) (ToolResult, error) {
	return r.Execute(ctx, ToolCall{Function: FunctionCall{Name: name, Arguments: args}})
}
func TestConfiguredServices(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer demo" || r.Method != "POST" {
			t.Error("request")
		}
		switch r.URL.Path {
		case "/tools/search", "/tools/fetch":
			fmt.Fprint(w, `{"result":"ok"}`)
		case "/tools/asr":
			f, h, err := r.FormFile("file")
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			if h.Filename != "audio.wav" {
				t.Error(h.Filename)
			}
			fmt.Fprint(w, `{"text":"你好"}`)
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	c := testConfig()
	c.Tools.WebProvider = "test"
	c.ChatProviders = map[string]ProviderConfig{"test": {BaseURL: server.URL, APIKey: "demo"}}
	c.Default.Vision = DefaultImage{Provider: "test", Model: "vision"}
	c.VisionPrompt = "优先精准识别图片中的人物、角色或地点"
	c.NoVisionModels = []NoVisionModel{{Provider: "test", Model: "text"}}
	spec := c.DefaultDirectAgent()
	r, err := BuildAgentRegistry(c, spec, nil, CapabilityDeps{})
	if err != nil {
		t.Fatal(err)
	}
	model := fakeModel{fn: func(ctx context.Context, p Preset, msg []Message) (Message, error) {
		if p.Model != "vision" || len(msg) != 2 || msg[0].Role != "system" || !strings.Contains(textContent(msg[0].Content), "优先精准识别") || len(msg[1].Content.([]Part)) != 2 {
			t.Fatal("vision request")
		}
		return Message{Role: "assistant", Content: "红色"}, nil
	}}
	m, err := parseOneBot(oneBotEvent{MessageType: "private", MessageID: 1, UserID: 2, SelfID: 3, Message: json.RawMessage(`[{"type":"record","data":{"file":"voice"}}]`)})
	if err != nil || m.Audio != "voice" {
		t.Fatal(m, err)
	}
	m.Audio = "base64://" + base64.StdEncoding.EncodeToString([]byte("RIFF1234WAVE"))
	m.Images = []string{"data:image/png;base64,YQ=="}
	prep, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: c, Spec: spec, Preset: Preset{Provider: "test", Model: "text"}, Incoming: m, Strict: true, Model: model,
	})
	if err != nil || len(prep.Incoming.Images) != 0 || !strings.Contains(prep.Incoming.Text, "红色") || !strings.Contains(prep.Incoming.Text, "你好") {
		t.Fatal(prep.Incoming, err)
	}
	ctx := context.WithValue(t.Context(), taskKey{}, &toolTask{images: prep.ResolvedImages, audio: prep.AudioTranscript, vision: prep.VisionFn})
	for name, args := range map[string]string{"web_search": `{"query":"go"}`, "web_fetch": `{"url":"https://example.com"}`, "transcribe_audio": "{}", "understand_image": `{"question":"颜色"}`} {
		result, e := invoke(ctx, r, name, args)
		if e != nil || result.Content == "" {
			t.Fatal(name, e)
		}
	}
	m.Audio = ""
	prep2, err := PrepareInputMedia(t.Context(), MediaPrepOptions{
		Config: c, Spec: spec, Preset: Preset{Model: "native"}, Incoming: m, Strict: true, Model: model,
	})
	if err != nil || len(prep2.Incoming.Images) != 1 {
		t.Fatal(err)
	}
}
func TestLocalTools(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	spec := c.DefaultDirectAgent()
	spec.Capabilities.Shell = false
	r, err := BuildAgentRegistry(c, spec, nil, CapabilityDeps{})
	if err != nil {
		t.Fatal(err)
	}
	task := &toolTask{}
	ctx := context.WithValue(t.Context(), taskKey{}, task)
	result, err := invoke(ctx, r, "write_file", `{"path":"sub/test.txt","content":"中文","attach":true}`)
	if err != nil || len(result.Attachments) != 1 {
		t.Fatal(result, err)
	}
	if _, err = os.Stat(result.Attachments[0].URL); err != nil {
		t.Fatal(err)
	}
	result, err = invoke(ctx, r, "read_file", `{"path":"sub/test.txt"}`)
	if err != nil || result.Content != "中文" {
		t.Fatal(result, err)
	}
	for name, args := range map[string]string{"read_file": `{"path":"../bot.db"}`, "write_file": `{"path":"../bad","content":"a"}`, "run_command": `{"command":"echo hi"}`} {
		if _, err = invoke(ctx, r, name, args); err == nil {
			t.Fatal(name)
		}
	}
}
func TestQQMarkdown(t *testing.T) {
	text := "## **标题**\n[文档](https://example.com/a__b__c)\n" + "\x60\x60\x60go\n**literal**\n\x60\x60\x60"
	if got := CleanMarkdown(text); got != "标题\n文档 (https://example.com/a__b__c)\n**literal**" {
		t.Fatal(got)
	}
}

func TestToolRoundTripCleanup(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	b, _, transport := setupBot(t, c, fakeModel{fn: func(ctx context.Context, p Preset, msgs []Message) (Message, error) {
		last := msgs[len(msgs)-1]
		if last.Role == "user" {
			return Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "create", Type: "function", Function: FunctionCall{Name: "write_file", Arguments: `{"path":"hello.txt","content":"你好","attach":true}`}}}}, nil
		}
		if last.Role != "tool" || last.ToolCallID != "create" || !strings.Contains(textContent(last.Content), "已写入") {
			return Message{}, fmt.Errorf("unexpected tool result")
		}
		return Message{Role: "assistant", Content: "**完成**"}, nil
	}})
	receive(t, b, input("1", "创建文件"))
	if got := awaitSent(t, transport); got.Text != "完成" {
		t.Fatal(got)
	}
	if got := awaitSent(t, transport); got.Text != "" {
		t.Fatal(got)
	}
	waitFor(t, func() bool {
		files, err := os.ReadDir(filepath.Join(c.DataDir, "workspaces"))
		return err == nil && len(files) == 0
	})
}

func TestQuotedAndCurrentAudio(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer file.Close()
		data, _ := io.ReadAll(file)
		json.NewEncoder(w).Encode(map[string]string{"text": strings.TrimPrefix(string(data), "RIFF1234WAVE")})
	}))
	defer server.Close()
	audio := func(text string) string {
		return "base64://" + base64.StdEncoding.EncodeToString([]byte("RIFF1234WAVE"+text))
	}
	c := testConfig()
	c.Tools.WebProvider = "demo"
	c.ChatProviders = map[string]ProviderConfig{"demo": {BaseURL: server.URL}}
	bot, store, tr := setupBot(t, c, fakeModel{fn: func(_ context.Context, _ Preset, msgs []Message) (Message, error) {
		return Message{Role: "assistant", Content: textContent(msgs[len(msgs)-1].Content)}, nil
	}})
	tr.quote = QuotedMessage{UserID: "123", Name: "张三", Audio: audio("原语音"), Text: "原文"}
	m := input("22", "问题")
	m.ReplyID = "11"
	m.Audio = audio("新语音")
	receive(t, bot, m)
	if got := awaitSent(t, tr).Text; !strings.Contains(got, `发言者 {"name":"User","user_id":"user"}`+"\n[引用内容]\n"+`原发言者 {"name":"张三","user_id":"123"}`+"\n原文\n[引用语音转写]\n原语音\n[当前发言]\n问题\n[语音转写]\n新语音") {
		t.Fatal(got)
	}
	var raw string
	if err := store.db.QueryRow("SELECT incoming FROM tasks WHERE dedupe=$1", m.Dedupe()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	expected, _ := json.Marshal(m)
	if raw != string(expected) {
		t.Fatal(raw)
	}
}

func TestSkillAssetsStagingAndAttachFile(t *testing.T) {
	skillsRoot := t.TempDir()

	// 1. Static-asset-only skill (like liangwenfeng-rheostat)
	rheostatDir := filepath.Join(skillsRoot, "liangwenfeng-rheostat")
	assetsDir := filepath.Join(rheostatDir, "assets")
	if err := os.MkdirAll(assetsDir, 0700); err != nil {
		t.Fatal(err)
	}
	skillMD := "---\nname: liangwenfeng-rheostat\ndescription: 发送滑动变阻器梗图\n---\n\n发送 assets/liang_zi.png。\n"
	if err := os.WriteFile(filepath.Join(rheostatDir, "SKILL.md"), []byte(skillMD), 0600); err != nil {
		t.Fatal(err)
	}
	pngData := makeTestPNGBytes(64)
	if err := os.WriteFile(filepath.Join(assetsDir, "liang_zi.png"), pngData, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "liang_shen.png"), pngData, 0600); err != nil {
		t.Fatal(err)
	}

	// 2. Auto-discovered multi-script skill (pipeline.py + helper.py) and frontmatter metadata isolation
	autoDir := filepath.Join(skillsRoot, "custom-tool")
	if err := os.MkdirAll(filepath.Join(autoDir, "scripts"), 0700); err != nil {
		t.Fatal(err)
	}
	autoMD := "---\nname: custom-tool\ndescription: |\n  自定义脚本技能\n  第二行描述\nmetadata:\n  author: should-not-leak\n---\n\n脚本说明\n"
	if err := os.WriteFile(filepath.Join(autoDir, "SKILL.md"), []byte(autoMD), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(autoDir, "scripts", "pipeline.py"), []byte("print('ok')\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(autoDir, "scripts", "helper.py"), []byte("def f(): pass\n"), 0600); err != nil {
		t.Fatal(err)
	}

	c := testConfig()
	c.DataDir = t.TempDir()
	c.Tools.SkillsDir = skillsRoot

	spec := c.DefaultDirectAgent()
	spec.Capabilities.Shell = false
	skills, err := loadSkills(skillsRoot)
	if err != nil {
		t.Fatal(err)
	}
	r, err := BuildAgentRegistry(c, spec, skills, CapabilityDeps{})
	if err != nil {
		t.Fatal(err)
	}
	task := &toolTask{}
	ctx := context.WithValue(t.Context(), taskKey{}, task)

	// Reading static-asset skill stages assets into task workspace and documents attach_file usage.
	res, err := invoke(ctx, r, "read_skill", `{"name":"liangwenfeng-rheostat"}`)
	if err != nil {
		t.Fatalf("read_skill failed: %v", err)
	}
	if !strings.Contains(res.Content, "无可执行脚本入口") || !strings.Contains(res.Content, "attach_file") || !strings.Contains(res.Content, "assets/liang_zi.png") || !strings.Contains(res.Content, "assets/liang_shen.png") {
		t.Fatalf("unexpected read_skill content: %s", res.Content)
	}

	// attach_file attaches the staged image cleanly without needing shell commands.
	attRes, err := invoke(ctx, r, "attach_file", `{"paths":["assets/liang_zi.png"]}`)
	if err != nil {
		t.Fatalf("attach_file failed: %v", err)
	}
	if len(attRes.Attachments) != 1 || attRes.Attachments[0].Type != "image" || attRes.Attachments[0].Name != "liang_zi.png" {
		t.Fatalf("unexpected attachments: %+v", attRes.Attachments)
	}
	gotBytes, err := os.ReadFile(attRes.Attachments[0].URL)
	if err != nil || !bytes.Equal(gotBytes, pngData) {
		t.Fatalf("staged attachment mismatch: err=%v len=%d", err, len(gotBytes))
	}

	// Path traversal must be rejected.
	if _, err := invoke(ctx, r, "attach_file", `{"paths":["../secret.png"]}`); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
	if _, err := invoke(ctx, r, "attach_file", `{"paths":[]}`); err == nil {
		t.Fatal("expected empty paths to be rejected")
	}

	// Auto-discovered multi-script skill reports runnable script entrypoint and clean description.
	loaded, err := loadSkills(skillsRoot)
	if err != nil {
		t.Fatal(err)
	}
	if gotDesc := loaded["custom-tool"].description; strings.Contains(gotDesc, "should-not-leak") || !strings.Contains(gotDesc, "自定义脚本技能") || !strings.Contains(gotDesc, "第二行描述") {
		t.Fatalf("unexpected frontmatter description: %q", gotDesc)
	}
	res2, err := invoke(ctx, r, "read_skill", `{"name":"custom-tool"}`)
	if err != nil {
		t.Fatalf("read_skill custom-tool failed: %v", err)
	}
	if !strings.Contains(res2.Content, `skill="custom-tool"`) {
		t.Fatalf("expected auto-discovered script note, got: %s", res2.Content)
	}

	// Verify shellCommandTimeout caps shell command independently of turn_seconds.
	if got := shellCommandTimeout(180); got != 45*time.Second {
		t.Fatalf("shellCommandTimeout(180) = %v, want 45s", got)
	}
	if got := shellCommandTimeout(60); got != 20*time.Second {
		t.Fatalf("shellCommandTimeout(60) = %v, want 20s", got)
	}
	if got := shellCommandTimeout(30); got != 15*time.Second {
		t.Fatalf("shellCommandTimeout(30) = %v, want 15s", got)
	}
}
