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
	"strings"
	"time"
)

type taskKey struct{}
type toolTask struct {
	id         int64
	session    string
	generation int64
	route      string
	agentName  string
	logSource  string
	store      *Store
	images     []string
	audio      string
	dir        string
	vision     func(context.Context, string) (string, error)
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
