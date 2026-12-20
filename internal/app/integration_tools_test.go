package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	r := NewRegistry()
	if err := RegisterConfiguredTools(r, c); err != nil {
		t.Fatal(err)
	}
	a := Agent{Config: c, Model: fakeModel{fn: func(ctx context.Context, p Preset, msg []Message) (Message, error) {
		if p.Model != "vision" || len(msg) != 2 || msg[0].Role != "system" || !strings.Contains(textContent(msg[0].Content), "优先精准识别") || len(msg[1].Content.([]Part)) != 2 {
			t.Fatal("vision request")
		}
		return Message{Role: "assistant", Content: "红色"}, nil
	}}}
	m, err := parseOneBot(oneBotEvent{MessageType: "private", MessageID: 1, UserID: 2, SelfID: 3, Message: json.RawMessage(`[{"type":"record","data":{"file":"voice"}}]`)})
	if err != nil || m.Audio != "voice" {
		t.Fatal(m, err)
	}
	m.Audio = "base64://" + base64.StdEncoding.EncodeToString([]byte("RIFF1234WAVE"))
	m.Images = []string{"data:image/png;base64,YQ=="}
	ctx, out, err := a.prepareTask(t.Context(), m, Preset{Provider: "test", Model: "text"})
	if err != nil || len(out.Images) != 0 || !strings.Contains(out.Text, "红色") || !strings.Contains(out.Text, "你好") {
		t.Fatal(out, err)
	}
	for name, args := range map[string]string{"web_search": `{"query":"go"}`, "web_fetch": `{"url":"https://example.com"}`, "transcribe_audio": "{}", "understand_image": `{"question":"颜色"}`} {
		result, e := invoke(ctx, r, name, args)
		if e != nil || result.Content == "" {
			t.Fatal(name, e)
		}
	}
	m.Audio = ""
	_, out, err = a.prepareTask(t.Context(), m, Preset{Model: "native"})
	if err != nil || len(out.Images) != 1 {
		t.Fatal(err)
	}
}
func TestLocalTools(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	c.Tools.HostTools = true
	c.Tools.SkillsDir, _ = filepath.Abs("../../skills")
	r := NewRegistry()
	if err := RegisterConfiguredTools(r, c); err != nil {
		t.Fatal(err)
	}
	task := &toolTask{}
	ctx := context.WithValue(t.Context(), taskKey{}, task)
	for _, name := range []string{"tea-master", "image-create-support", "amap-usage", "bili-video-reader"} {
		result, err := invoke(ctx, r, "read_skill", fmt.Sprintf(`{"name":%q}`, name))
		if err != nil || !strings.Contains(result.Content, name) {
			t.Fatal(name, err)
		}
	}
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

func TestSkillEntrypoints(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	c.Tools.GenerationProvider = "demo"
	c.ImageProviders = map[string]ImageProviderConfig{"demo": {ProviderConfig: ProviderConfig{BaseURL: "https://example.invalid", APIKey: "demo"}, Model: "image"}}
	c.Tools.HostTools = true
	c.Tools.SkillsDir, _ = filepath.Abs("../../skills")
	if _, err := exec.LookPath(skillPython(c.Tools.SkillsDir)); err != nil {
		t.Skip("Python unavailable")
	}
	r := NewRegistry()
	if err := RegisterConfiguredTools(r, c); err != nil {
		t.Fatal(err)
	}
	task := &toolTask{}
	ctx := context.WithValue(t.Context(), taskKey{}, task)
	for _, name := range []string{"tea-master", "image-create-support", "amap-usage", "bili-video-reader"} {
		arg := "--help"
		if name == "tea-master" {
			arg = "brands"
		}
		res, err := invoke(ctx, r, "run_command", fmt.Sprintf(`{"skill":%q,"args":[%q]}`, name, arg))
		if err != nil || res.Content == "" {
			t.Error(name, err)
		}
		if name == "tea-master" && !strings.Contains(res.Content, "喜茶") {
			t.Error(res.Content)
		}
	}
}

func TestImageSkillLocalServer(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	c.Tools.HostTools = true
	c.Tools.SkillsDir, _ = filepath.Abs("../../skills")
	if _, err := exec.LookPath(skillPython(c.Tools.SkillsDir)); err != nil {
		t.Skip("Python unavailable")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/generations" || r.Header.Get("Authorization") != "Bearer example" {
			t.Error(r.URL.Path)
		}
		fmt.Fprint(w, `{"data":[{"b64_json":"iVBORw0KGgo="}]}`)
	}))
	defer server.Close()
	c.Tools.GenerationProvider = "gen"
	c.ImageProviders = map[string]ImageProviderConfig{"gen": {ProviderConfig: ProviderConfig{BaseURL: server.URL, APIKey: "example"}, Model: "image"}}
	r := NewRegistry()
	if err := RegisterConfiguredTools(r, c); err != nil {
		t.Fatal(err)
	}
	task := &toolTask{}
	ctx := context.WithValue(t.Context(), taskKey{}, task)
	out, err := invoke(ctx, r, "run_command", `{"skill":"image-create-support","args":["generate","--prompt","蓝色"]}`)
	if err != nil || len(out.Attachments) != 1 || out.Attachments[0].Type != "image" {
		t.Fatal(out, err)
	}
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8((x * 3) % 256), G: uint8((y * 5) % 256), B: uint8((x + y) % 256), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImageSkillRetry524Shrink(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	c.Tools.HostTools = true
	c.Tools.SkillsDir, _ = filepath.Abs("../../skills")
	py := skillPython(c.Tools.SkillsDir)
	if _, err := exec.LookPath(py); err != nil {
		t.Skip("Python unavailable")
	}
	hasPillow := exec.Command(py, "-c", "import PIL").Run() == nil

	smallPNG := base64.StdEncoding.EncodeToString(makeTestPNG(t, 16, 16))
	largePNG := makeTestPNG(t, 1024, 768)

	var hits atomic.Int32
	var firstBytes int
	var secondW, secondH, secondBytes int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/images/edits" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		file, _, err := r.FormFile("image[]")
		if err != nil {
			t.Errorf("missing image[]: %v", err)
			w.WriteHeader(400)
			return
		}
		data, err := io.ReadAll(file)
		file.Close()
		if err != nil {
			t.Errorf("read upload: %v", err)
			w.WriteHeader(500)
			return
		}
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			t.Errorf("decode uploaded image: %v", err)
			w.WriteHeader(400)
			return
		}
		n := hits.Add(1)
		if n == 1 {
			firstBytes = len(data)
			if cfg.Width != 1024 || cfg.Height != 768 {
				t.Errorf("expected original 1024x768, got %dx%d", cfg.Width, cfg.Height)
			}
			w.WriteHeader(524)
			fmt.Fprint(w, `{"title":"Error 524: A timeout occurred","status":524}`)
			return
		}
		secondW, secondH, secondBytes = cfg.Width, cfg.Height, len(data)
		fmt.Fprintf(w, `{"data":[{"b64_json":%q}]}`, smallPNG)
	}))
	defer server.Close()

	c.Tools.GenerationProvider = "gen"
	c.ImageProviders = map[string]ImageProviderConfig{"gen": {ProviderConfig: ProviderConfig{BaseURL: server.URL, APIKey: "example"}, Model: "image"}}
	r := NewRegistry()
	if err := RegisterConfiguredTools(r, c); err != nil {
		t.Fatal(err)
	}
	task := &toolTask{images: []string{"data:image/png;base64," + base64.StdEncoding.EncodeToString(largePNG)}}
	ctx := context.WithValue(t.Context(), taskKey{}, task)
	out, err := invoke(ctx, r, "run_command", `{"skill":"image-create-support","args":["generate","--prompt","换背景","--image","input-1.png"]}`)
	if err != nil {
		t.Fatalf("expected retry success, got error: %v", err)
	}
	if hits.Load() != 2 || len(out.Attachments) != 1 || out.Attachments[0].Type != "image" {
		t.Fatalf("hits=%d attachments=%+v content=%s", hits.Load(), out.Attachments, out.Content)
	}
	var payload struct {
		OK       bool `json:"ok"`
		Attempts int  `json:"attempts"`
		Shrunk   bool `json:"shrunk"`
	}
	if err := json.Unmarshal([]byte(out.Content), &payload); err != nil {
		t.Fatalf("invalid json output: %v (%s)", err, out.Content)
	}
	if !payload.OK || payload.Attempts != 2 {
		t.Fatalf("unexpected payload: %+v", payload)
	}
	if hasPillow {
		if !payload.Shrunk || max(secondW, secondH) > 512 || secondBytes >= firstBytes {
			t.Fatalf("expected shrunk retry <=512px and smaller bytes: shrunk=%v dims=%dx%d bytes=%d->%d", payload.Shrunk, secondW, secondH, firstBytes, secondBytes)
		}
	}
}

func TestImageSkillRetry524AndNonRetryable(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	c.Tools.HostTools = true
	c.Tools.SkillsDir, _ = filepath.Abs("../../skills")
	if _, err := exec.LookPath(skillPython(c.Tools.SkillsDir)); err != nil {
		t.Skip("Python unavailable")
	}
	smallPNG := base64.StdEncoding.EncodeToString(makeTestPNG(t, 8, 8))

	t.Run("generations_retry_524", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				w.WriteHeader(524)
				fmt.Fprint(w, `{"status":524}`)
				return
			}
			fmt.Fprintf(w, `{"data":[{"b64_json":%q}]}`, smallPNG)
		}))
		defer server.Close()
		cfg := c
		cfg.DataDir = t.TempDir()
		cfg.Tools.GenerationProvider = "gen"
		cfg.ImageProviders = map[string]ImageProviderConfig{"gen": {ProviderConfig: ProviderConfig{BaseURL: server.URL, APIKey: "example"}, Model: "image"}}
		r := NewRegistry()
		if err := RegisterConfiguredTools(r, cfg); err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(t.Context(), taskKey{}, &toolTask{})
		out, err := invoke(ctx, r, "run_command", `{"skill":"image-create-support","args":["generate","--prompt","红苹果"]}`)
		if err != nil || hits.Load() != 2 || len(out.Attachments) != 1 {
			t.Fatalf("hits=%d err=%v out=%+v", hits.Load(), err, out)
		}
	})

	t.Run("exhausted_524", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(524)
			fmt.Fprint(w, `{"status":524}`)
		}))
		defer server.Close()
		cfg := c
		cfg.DataDir = t.TempDir()
		cfg.Tools.GenerationProvider = "gen"
		cfg.ImageProviders = map[string]ImageProviderConfig{"gen": {ProviderConfig: ProviderConfig{BaseURL: server.URL, APIKey: "example"}, Model: "image"}}
		r := NewRegistry()
		if err := RegisterConfiguredTools(r, cfg); err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(t.Context(), taskKey{}, &toolTask{})
		_, err := invoke(ctx, r, "run_command", `{"skill":"image-create-support","args":["generate","--prompt","红苹果","--retries","1"]}`)
		if err == nil || hits.Load() != 2 || !strings.Contains(err.Error(), "524") || !strings.Contains(err.Error(), "重试 1 次") {
			t.Fatalf("expected 524 after 2 attempts, hits=%d err=%v", hits.Load(), err)
		}
	})

	t.Run("no_retry_on_400", func(t *testing.T) {
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":"bad request"}`)
		}))
		defer server.Close()
		cfg := c
		cfg.DataDir = t.TempDir()
		cfg.Tools.GenerationProvider = "gen"
		cfg.ImageProviders = map[string]ImageProviderConfig{"gen": {ProviderConfig: ProviderConfig{BaseURL: server.URL, APIKey: "example"}, Model: "image"}}
		r := NewRegistry()
		if err := RegisterConfiguredTools(r, cfg); err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(t.Context(), taskKey{}, &toolTask{})
		_, err := invoke(ctx, r, "run_command", `{"skill":"image-create-support","args":["generate","--prompt","红苹果"]}`)
		if err == nil || hits.Load() != 1 || !strings.Contains(err.Error(), "400") {
			t.Fatalf("expected immediate 400 without retry, hits=%d err=%v", hits.Load(), err)
		}
	})

	t.Run("no_retry_on_client_timeout", func(t *testing.T) {
		var hits atomic.Int32
		done := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			select {
			case <-time.After(3 * time.Second):
			case <-done:
			}
		}))
		defer func() {
			close(done)
			server.Close()
		}()
		cfg := c
		cfg.DataDir = t.TempDir()
		cfg.Tools.GenerationProvider = "gen"
		cfg.ImageProviders = map[string]ImageProviderConfig{"gen": {ProviderConfig: ProviderConfig{BaseURL: server.URL, APIKey: "example"}, Model: "image"}}
		r := NewRegistry()
		if err := RegisterConfiguredTools(r, cfg); err != nil {
			t.Fatal(err)
		}
		ctx := context.WithValue(t.Context(), taskKey{}, &toolTask{})
		_, err := invoke(ctx, r, "run_command", `{"skill":"image-create-support","args":["generate","--prompt","红苹果","--timeout","1","--retries","2"]}`)
		if err == nil || hits.Load() != 1 {
			t.Fatalf("expected immediate failure without retry on client timeout, hits=%d err=%v", hits.Load(), err)
		}
	})
}

func TestToolRoundTripCleanup(t *testing.T) {
	c := testConfig()
	c.DataDir = t.TempDir()
	c.Tools.HostTools = true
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
	if err := RegisterConfiguredTools(b.agent.Tools, c); err != nil {
		t.Fatal(err)
	}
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
	c.Tools.HostTools = true
	c.Tools.AllowShell = false
	c.Tools.SkillsDir = skillsRoot

	r := NewRegistry()
	if err := RegisterConfiguredTools(r, c); err != nil {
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
