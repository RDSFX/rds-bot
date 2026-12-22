package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type taskKey struct{}
type toolTask struct {
	id     int64
	images []string
	audio  string
	dir    string
	vision func(context.Context, string) (string, error)
}

func addTool(r *Registry, name, desc, params string, run func(context.Context, *toolTask, json.RawMessage) (ToolResult, error)) error {
	return addToolWithTimeout(r, name, desc, params, 120*time.Second, run)
}
func addToolWithTimeout(r *Registry, name, desc, params string, timeout time.Duration, run func(context.Context, *toolTask, json.RawMessage) (ToolResult, error)) error {
	return r.Register(Tool{Definition: ToolFunction{Name: name, Description: desc, Parameters: json.RawMessage(params)}, Timeout: timeout, Execute: func(ctx context.Context, b json.RawMessage) (ToolResult, error) {
		task, _ := ctx.Value(taskKey{}).(*toolTask)
		if task == nil {
			return ToolResult{}, fmt.Errorf("缺少任务上下文")
		}
		return run(ctx, task, b)
	}})
}
func textResult(s string, e error) (ToolResult, error) { return ToolResult{Content: s}, e }
func RegisterConfiguredTools(r *Registry, c Config) error {
	if c.Tools.WebProvider != "" {
		for _, spec := range []struct{ name, desc, param, path string }{
			{"web_search", "联网搜索，返回搜索结果", "query", "/tools/search"},
			{"web_fetch", "读取指定网页正文", "url", "/tools/fetch"},
		} {
			schema := fmt.Sprintf(`{"type":"object","properties":{"%s":{"type":"string"}},"required":["%s"],"additionalProperties":false}`, spec.param, spec.param)
			if err := addTool(r, spec.name, spec.desc, schema, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
				var args map[string]string
				if json.Unmarshal(b, &args) != nil || len(args) != 1 || strings.TrimSpace(args[spec.param]) == "" {
					return ToolResult{}, fmt.Errorf("需要 %s", spec.param)
				}
				res, err := c.toolRequest(ctx, spec.path, "application/json", bytes.NewReader(b))
				if err == nil && spec.name == "web_search" {
					res = enrichSearchWithShortCodes(ctx, res)
				}
				return textResult(res, err)
			}); err != nil {
				return err
			}
		}
		if err := addTool(r, "transcribe_audio", "转写任务目录内 WAV 或 Ogg 文件，省略 path 则取本轮语音转录结果", `{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			var args struct{ Path string }
			if err := json.Unmarshal(b, &args); err != nil {
				return ToolResult{}, err
			}
			if args.Path != "" {
				if t.dir == "" || !filepath.IsLocal(args.Path) {
					return ToolResult{}, fmt.Errorf("需要任务目录内的音频文件")
				}
				file, err := os.OpenInRoot(t.dir, args.Path)
				if err != nil {
					return ToolResult{}, err
				}
				defer file.Close()
				return textResult(c.transcribeReader(ctx, file))
			}
			if t.audio == "" {
				return ToolResult{}, fmt.Errorf("本轮没有语音")
			}
			return textResult(t.audio, nil)
		}); err != nil {
			return err
		}
	}
	if c.Default.Vision.Enabled() {
		if err := addToolWithTimeout(r, "understand_image", "根据问题分析当前消息和引用中的图片", `{"type":"object","properties":{"question":{"type":"string"}},"required":["question"],"additionalProperties":false}`, c.visionTimeout(), func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			var q struct{ Question string }
			if json.Unmarshal(b, &q) != nil || q.Question == "" {
				return ToolResult{}, fmt.Errorf("缺少 question")
			}
			return textResult(t.vision(ctx, q.Question))
		}); err != nil {
			return err
		}
	}
	return registerLocal(r, c)
}

func (c Config) toolRequest(ctx context.Context, path, kind string, body io.Reader) (string, error) {
	p, ok := c.ChatProviders[c.Tools.WebProvider]
	if !ok {
		return "", fmt.Errorf("未配置 web_provider")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(p.BaseURL, "/")+path, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", kind)
	if key := p.pool.next(p.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%s HTTP %d", path, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20+1))
	if err != nil {
		return "", err
	}
	if len(b) > 4<<20 || !json.Valid(b) {
		return "", fmt.Errorf("%s 返回无效或过大的 JSON", path)
	}
	return string(b), nil
}

func (o *OneBot) ResolveAudio(ctx context.Context, id string) (string, error) {
	if strings.HasPrefix(id, "https://") || strings.HasPrefix(id, "http://") || strings.HasPrefix(id, "base64://") {
		return id, nil
	}
	resp, err := o.action(ctx, "get_record", map[string]any{"file": id, "out_format": "wav"})
	if err != nil {
		return "", err
	}
	var v struct{ File, URL, Base64 string }
	if err = json.Unmarshal(resp.Data, &v); err != nil {
		return "", err
	}
	if v.Base64 != "" {
		return "base64://" + v.Base64, nil
	}
	if v.File != "" {
		return v.File, nil
	}
	if v.URL != "" {
		return v.URL, nil
	}
	return "", fmt.Errorf("get_record 未返回语音")
}
var audioHTTPClient = &http.Client{Timeout: 30 * time.Second}

func (c Config) transcribe(ctx context.Context, src string) (string, error) {
	var reader io.Reader
	switch {
	case strings.HasPrefix(src, "base64://"):
		reader = base64.NewDecoder(base64.StdEncoding, strings.NewReader(strings.TrimPrefix(src, "base64://")))
	case strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "https://"):
		req, err := http.NewRequestWithContext(ctx, "GET", src, nil)
		if err != nil {
			return "", err
		}
		resp, err := audioHTTPClient.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return "", fmt.Errorf("语音下载失败 HTTP %d", resp.StatusCode)
		}
		reader = resp.Body
	default:
		f, err := os.Open(src)
		if err != nil {
			return "", err
		}
		defer f.Close()
		reader = f
	}
	return c.transcribeReader(ctx, reader)
}
func (c Config) transcribeReader(ctx context.Context, reader io.Reader) (string, error) {
	data, err := io.ReadAll(io.LimitReader(reader, 8<<20+1))
	if err != nil || len(data) > 8<<20 {
		return "", fmt.Errorf("语音读取失败或超过 8 MiB")
	}
	name := "audio.wav"
	if bytes.HasPrefix(data, []byte("OggS")) {
		name = "audio.ogg"
	} else if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return "", fmt.Errorf("需要 WAV 或 Ogg 音频")
	}
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	part, err := w.CreateFormFile("file", name)
	if err != nil {
		return "", err
	}
	if _, err = part.Write(data); err != nil {
		return "", err
	}
	if err = w.Close(); err != nil {
		return "", err
	}
	raw, err := c.toolRequest(ctx, "/tools/asr", w.FormDataContentType(), &buf)
	if err != nil {
		return "", err
	}
	var result struct {
		Text string
		Data struct{ Text string }
	}
	if json.Unmarshal([]byte(raw), &result) == nil {
		if result.Text != "" {
			return result.Text, nil
		}
		if result.Data.Text != "" {
			return result.Data.Text, nil
		}
	}
	return "", fmt.Errorf("没有取得转写文字")
}

func (a *Agent) prepareTask(ctx context.Context, m Incoming, p Preset) (context.Context, Incoming, error) {
	c := a.config()
	t, _ := ctx.Value(taskKey{}).(*toolTask)
	if t == nil {
		t = &toolTask{}
	}
	t.images = m.Images
	runVision := func(ctx context.Context, trigger, question string) (string, error) {
		if len(t.images) == 0 {
			return "", fmt.Errorf("本轮没有图片")
		}
		v, ok := c.ChatProviders[c.Default.Vision.Provider]
		if !ok || strings.TrimSpace(c.Default.Vision.Model) == "" {
			return "", fmt.Errorf("未配置图片解读渠道")
		}
		vp := presetFor(v, ModelInfo{Provider: c.Default.Vision.Provider, Name: c.Default.Vision.Model, ID: stableModelID(c.Default.Vision.Provider, c.Default.Vision.Model)})
		mimes, totalBytes := describeImagesForLog(t.images)
		triggerTitle := "触发识图（" + trigger + "）"
		a.emitLog(LogEvent{
			Source:  "task",
			Session: m.Key(),
			TaskID:  t.id,
			Title:   triggerTitle,
			Detail:  clip(question, 300),
			Meta: map[string]any{
				"trigger": trigger,
				"model":   vp.Provider + "/" + vp.Model,
				"images":  len(t.images),
				"mimes":   mimes,
				"bytes":   totalBytes,
			},
		})
		started := time.Now()
		visionCtx, cancel := context.WithTimeout(ctx, c.visionTimeout())
		text, hit, err := cachedVisionComplete(visionCtx, a.Store, a.Model, vp, c.VisionPrompt, question, t.images)
		cancel()
		elapsed := time.Since(started)
		if err != nil {
			a.emitLog(LogEvent{
				Source:  "task",
				Level:   "error",
				Session: m.Key(),
				TaskID:  t.id,
				Title:   "识图失败",
				Detail:  err.Error(),
				Meta: map[string]any{
					"trigger":    trigger,
					"model":      vp.Provider + "/" + vp.Model,
					"images":     len(t.images),
					"mimes":      mimes,
					"bytes":      totalBytes,
					"elapsed_ms": elapsed.Milliseconds(),
				},
			})
			return "", err
		}
		a.emitLog(LogEvent{
			Source:  "task",
			Session: m.Key(),
			TaskID:  t.id,
			Title:   "识图完成",
			Detail:  text,
			Meta: map[string]any{
				"trigger":    trigger,
				"model":      vp.Provider + "/" + vp.Model,
				"images":     len(t.images),
				"mimes":      mimes,
				"bytes":      totalBytes,
				"cache_hit":  hit,
				"elapsed_ms": elapsed.Milliseconds(),
			},
		})
		return text, nil
	}
	t.vision = func(ctx context.Context, question string) (string, error) {
		return runVision(ctx, "understand_image", question)
	}
	if m.Audio != "" {
		transcript, err := c.transcribe(ctx, m.Audio)
		if err != nil {
			return ctx, m, &UserError{Message: "语音转写失败，请改发文字", Cause: err}
		}
		t.audio = transcript
		m.Text += "\n[语音转写]\n" + transcript
	}
	if len(m.Images) > 0 && c.UsesImageInterpreter(p) && !c.Default.Vision.Enabled() {
		if !c.Tools.HostTools || c.Tools.GenerationProvider == "" || c.Tools.SkillsDir == "" {
			return ctx, m, &UserError{Message: "当前模型不支持图片，请切换视觉模型或配置图片解读渠道"}
		}
		m.Text += fmt.Sprintf("\n[本轮有 %d 张图片，未解读，不能推断图片内容。若用户要求编辑图片，使用 list_dir 查找 input-*，再调用 image-create-support；若要求识图，请提示切换视觉模型。]", len(m.Images))
		m.Images = nil
	}
	if len(m.Images) > 0 && c.UsesImageInterpreter(p) {
		desc, err := runVision(ctx, "auto", "请识别图片中的具体人物/角色/IP/地点/事件梗，完整提取画面文字，并结合用户问题提供高辨识度的视觉细节："+m.Text)
		if err != nil {
			return ctx, m, &UserError{Message: "图片解读失败，请检查图片渠道或切换视觉模型", Cause: err}
		}
		m.Text += "\n[图片解读]\n" + desc
		m.Images = nil
	} else if len(m.Images) > 0 {
		mimes, totalBytes := describeImagesForLog(m.Images)
		a.emitLog(LogEvent{
			Source:  "task",
			Session: m.Key(),
			TaskID:  t.id,
			Title:   "触发图片直传",
			Meta: map[string]any{
				"model":  p.Provider + "/" + p.Model,
				"images": len(m.Images),
				"mimes":  mimes,
				"bytes":  totalBytes,
			},
		})
	}
	return context.WithValue(ctx, taskKey{}, t), m, nil
}
