package app

import (
	"bytes"
	"context"

	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

var errEmptyModelReply = errors.New("模型回复为空")

type ModelClient interface {
	Complete(context.Context, Preset, []Message, []ToolDefinition) (Message, error)
}
type HTTPModel struct{ Client *http.Client }

func (h *HTTPModel) Complete(ctx context.Context, p Preset, messages []Message, tools []ToolDefinition) (Message, error) {
	payload := map[string]any{"model": p.Model, "messages": messages}
	if len(tools) > 0 {
		payload["tools"] = tools
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return Message{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Message{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := p.pool.next(p.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := h.Client.Do(req)
	if err != nil {
		return Message{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024+1))
	if err != nil {
		return Message{}, err
	}
	if len(b) > 8*1024*1024 {
		return Message{}, fmt.Errorf("模型响应超过 8 MiB")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Message{}, fmt.Errorf("模型 HTTP %d: %s", resp.StatusCode, clip(string(b), 2000))
	}
	var result struct {
		Choices []struct {
			Message      Message `json:"message"`
			FinishReason string  `json:"finish_reason"`
		} `json:"choices"`
	}
	if err = json.Unmarshal(b, &result); err != nil {
		return Message{}, err
	}
	if len(result.Choices) == 0 {
		return Message{}, fmt.Errorf("模型没有返回 choices")
	}
	choice := result.Choices[0]
	if choice.FinishReason == "length" || choice.FinishReason == "content_filter" {
		return Message{}, fmt.Errorf("模型回复未完成 (%s)", choice.FinishReason)
	}
	m := choice.Message
	if m.Role != "assistant" {
		return Message{}, fmt.Errorf("模型返回了无效角色")
	}
	if m.Content == nil {
		m.Content = ""
	}
	if _, ok := m.Content.(string); !ok {
		return Message{}, fmt.Errorf("模型助手回复必须是文本")
	}
	if len(m.ToolCalls) > 16 {
		return Message{}, fmt.Errorf("单次工具调用超过 16 个")
	}
	seen := map[string]bool{}
	for _, call := range m.ToolCalls {
		if call.ID == "" || call.Type != "function" || call.Function.Name == "" || !json.Valid([]byte(call.Function.Arguments)) || seen[call.ID] {
			return Message{}, fmt.Errorf("模型返回无效工具调用")
		}
		seen[call.ID] = true
	}
	if len(m.ToolCalls) == 0 && strings.TrimSpace(textContent(m.Content)) == "" {
		return Message{}, errEmptyModelReply
	}
	return m, nil
}

type Agent struct {
	Config   Config
	Store    *Store
	Tools    *Registry
	Model    ModelClient
	HTTP     *http.Client
	Logs     *LogHub
	configFn func() Config
}

func (a *Agent) config() Config {
	if a != nil && a.configFn != nil {
		return a.configFn()
	}
	return a.Config
}

func (a *Agent) emitLog(ev LogEvent) {
	if a != nil && a.Logs != nil {
		a.Logs.Emit(ev)
	}
}

const (
	maxImageBytes        = 5 * 1024 * 1024
	maxGIFImageBytes     = 20 * 1024 * 1024
	maxImageDataURIBytes = 7 * 1024 * 1024
	maxGIFDataURIBytes   = 28 * 1024 * 1024
)

func imageByteLimit(mime string) (int, string) {
	if mime == "image/gif" {
		return maxGIFImageBytes, "20 MiB"
	}
	return maxImageBytes, "5 MiB"
}

func readImageBytes(r io.Reader) ([]byte, string, error) {
	head := make([]byte, 512)
	n, err := io.ReadFull(r, head)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, "", err
	}
	head = head[:n]
	if len(head) == 0 {
		return nil, "", fmt.Errorf("图片为空")
	}
	mime := http.DetectContentType(head)
	if !strings.HasPrefix(mime, "image/") {
		return nil, "", fmt.Errorf("附件不是有效图片")
	}
	limit, label := imageByteLimit(mime)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		return head, mime, nil
	}
	rest, readErr := io.ReadAll(io.LimitReader(r, int64(limit-len(head)+1)))
	if readErr != nil {
		return nil, "", readErr
	}
	if len(head)+len(rest) > limit {
		return nil, "", fmt.Errorf("图片超过 %s", label)
	}
	data := make([]byte, len(head)+len(rest))
	copy(data, head)
	copy(data[len(head):], rest)
	return data, mime, nil
}

func (a *Agent) prepareImages(ctx context.Context, m Incoming) (Incoming, error) {
	if len(m.Images) > 4 {
		return m, fmt.Errorf("每条消息最多支持 4 张图片")
	}
	for i, u := range m.Images {
		if strings.HasPrefix(u, "data:image/") {
			limit := maxImageDataURIBytes
			if strings.HasPrefix(u, "data:image/gif;") {
				limit = maxGIFDataURIBytes
			}
			if len(u) > limit {
				return m, fmt.Errorf("图片超过大小限制")
			}
			continue
		}
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return m, fmt.Errorf("图片地址需要 HTTP 或 HTTPS")
		}
		imageCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, err := http.NewRequestWithContext(imageCtx, http.MethodGet, u, nil)
		if err != nil {
			cancel()
			return m, err
		}
		resp, err := a.HTTP.Do(req)
		if err != nil {
			cancel()
			return m, fmt.Errorf("下载图片: %w", err)
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			cancel()
			return m, fmt.Errorf("图片下载失败 HTTP %d", resp.StatusCode)
		}
		b, mime, readErr := readImageBytes(resp.Body)
		resp.Body.Close()
		cancel()
		if readErr != nil {
			return m, readErr
		}
		m.Images[i] = "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(b)
	}
	return m, nil
}
func (a *Agent) Run(ctx context.Context, id int64, m Incoming, generation int64, p Preset) (string, []Attachment, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, false, err
	}
	rounds, err := a.Store.History(m.Key(), generation, 100)
	if err != nil {
		return "", nil, false, err
	}
	m.Images = append([]string(nil), m.Images...)
	m, err = a.prepareImages(ctx, m)
	if err != nil {
		return "", nil, false, err
	}
	if t, _ := ctx.Value(taskKey{}).(*toolTask); t != nil {
		t.id = id
	} else {
		ctx = context.WithValue(ctx, taskKey{}, &toolTask{id: id})
	}
	cfg := a.config()
	hadImages := len(m.Images) > 0
	ctx, m, err = a.prepareTask(ctx, m, p)
	if err != nil {
		return "", nil, false, err
	}
	current := []Message{userMessage(m)}
	if err = a.Store.Append(id, current[0]); err != nil {
		return "", nil, false, err
	}
	if a.Store != nil && cfg.Interaction.Enabled && m.Kind == "group" && contains(cfg.Interaction.Groups, m.ChatID) {
		_, _, _ = a.Store.InsertSocialMessage(m.Dedupe(), SocialMessage{
			Session:    m.Key(),
			Generation: generation,
			MessageID:  m.ID,
			Role:       "user",
			Speaker:    socialSpeaker(m.Name),
			UserID:     m.UserID,
			Content:    strings.TrimSpace(m.Text),
			ReplyID:    m.ReplyID,
			Mention:    m.Mention,
			HasImage:   len(m.Images) > 0 || (hadImages && !strings.Contains(m.Text, "[图片解读]")),
		})
	}
	history := projectHistory(rounds)
	ctx = context.WithValue(ctx, recallKey{}, recallScope{a.Store, id, a.Config.DataDir, a.Config.Limits.ToolBytes})
	var definitions []ToolDefinition
	definitions = a.Tools.Definitions()
	var attachments []Attachment
	seenAttachments := map[string]bool{}
	seenCalls := map[string]bool{}
	for step := 0; step <= a.Config.Limits.Steps; step++ {
		messages, e := buildContext(a.Config.SystemPrompt, history, current, definitions, a.Config.Limits.ContextBytes)
		if e != nil {
			return a.failed(id, e)
		}
		a.emitLog(LogEvent{
			Source:  "task",
			Session: m.Key(),
			TaskID:  id,
			Title:   fmt.Sprintf("Step %d 请求模型", step+1),
			Meta:    map[string]any{"model": p.Provider + "/" + p.Model},
		})
		callCtx, cancel := context.WithTimeout(ctx, time.Duration(a.Config.Limits.RequestSeconds)*time.Second)
		response, e := a.Model.Complete(callCtx, p, messages, definitions)
		cancel()
		if e != nil {
			if errors.Is(e, errEmptyModelReply) && len(attachments) > 0 {
				if saveErr := a.Store.Append(id, Message{Role: "assistant", Content: formatSocialCandidate("", attachments)}); saveErr != nil {
					return "", nil, false, saveErr
				}
				return "", attachments, true, nil
			}
			a.emitLog(LogEvent{
				Source:  "task",
				Level:   "error",
				Session: m.Key(),
				TaskID:  id,
				Title:   fmt.Sprintf("Step %d 模型请求失败", step+1),
				Detail:  e.Error(),
				Meta:    map[string]any{"model": p.Provider + "/" + p.Model},
			})
			return a.failed(id, e)
		}
		if replyText := strings.TrimSpace(textContent(response.Content)); replyText != "" {
			title := fmt.Sprintf("Step %d 模型回复", step+1)
			if len(response.ToolCalls) > 0 {
				title = fmt.Sprintf("Step %d 模型思考/文本", step+1)
			}
			a.emitLog(LogEvent{
				Source:  "task",
				Session: m.Key(),
				TaskID:  id,
				Title:   title,
				Detail:  replyText,
				Meta:    map[string]any{"model": p.Provider + "/" + p.Model, "tool_calls": len(response.ToolCalls)},
			})
		}
		if len(response.ToolCalls) > 0 && step == a.Config.Limits.Steps {
			return a.failed(id, &UserError{Message: "工具循环达到步数上限，本轮已停止"})
		}
		for _, call := range response.ToolCalls {
			if seenCalls[call.ID] {
				return a.failed(id, fmt.Errorf("模型重复使用工具调用 ID"))
			}
			seenCalls[call.ID] = true
		}
		if e = a.Store.Append(id, response); e != nil {
			return "", nil, false, e
		}
		current = append(current, response)
		if len(response.ToolCalls) == 0 {
			return textContent(response.Content), attachments, true, nil
		}
		for index, call := range response.ToolCalls {
			if e = ctx.Err(); e != nil {
				for _, remaining := range response.ToolCalls[index:] {
					if writeErr := a.Store.Append(id, Message{Role: "tool", Content: "执行已取消，此工具尚未执行", ToolCallID: remaining.ID}); writeErr != nil {
						return "", nil, false, writeErr
					}
				}
				return a.failed(id, e)
			}
			if e = a.Store.CallStart(id, call); e != nil {
				return "", nil, false, e
			}
			a.emitLog(LogEvent{
				Source:  "tool",
				Session: m.Key(),
				TaskID:  id,
				Title:   "调用工具 " + call.Function.Name,
				Detail:  call.Function.Arguments,
				Meta:    map[string]any{"call_id": call.ID},
			})
			started := time.Now()
			result, toolErr := a.Tools.Execute(ctx, call)
			elapsed := time.Since(started)
			status := "completed"
			if toolErr != nil {
				status = "failed"
				result = ToolResult{Content: "工具执行失败: " + toolErr.Error()}
				if errors.Is(toolErr, context.DeadlineExceeded) || errors.Is(toolErr, context.Canceled) {
					status = "unknown"
					result.Content = "工具执行结果未知: " + toolErr.Error()
				}
			}
			if !utf8.ValidString(result.Content) {
				result = ToolResult{Content: "工具输出包含无效 UTF-8"}
				status = "failed"
			}
			outputBytes := len(result.Content)
			if len(result.Content) > a.Config.Limits.ToolBytes {
				path := outputPath(a.Config.DataDir, id, call.ID)
				if e = os.MkdirAll(filepath.Dir(path), 0700); e != nil {
					return "", nil, false, e
				}
				if e = os.WriteFile(path, []byte(result.Content), 0600); e != nil {
					return "", nil, false, e
				}
				result.Content = clip(result.Content, a.Config.Limits.ToolBytes) + "\n完整 UTF-8 输出文件 " + path
			}
			if len(result.Attachments) > 8 {
				result.Attachments = result.Attachments[:8]
			}
			toolMessage := Message{Role: "tool", Content: result.Content, ToolCallID: call.ID}
			cost := toolCost{elapsed.Microseconds(), len(call.Function.Arguments), outputBytes, messageCost(toolMessage), outputBytes > a.Config.Limits.ToolBytes}
			level := "info"
			if status != "completed" {
				level = "error"
			}
			a.emitLog(LogEvent{
				Source:  "tool",
				Level:   level,
				Session: m.Key(),
				TaskID:  id,
				Title:   fmt.Sprintf("工具结果 %s (%s)", call.Function.Name, status),
				Detail:  result.Content,
				Meta:    map[string]any{"call_id": call.ID, "elapsed_ms": elapsed.Milliseconds(), "status": status},
			})
			if e = a.Store.CallFinish(id, call, status, result, cost); e != nil {
				return "", nil, false, e
			}

			if e = a.Store.Append(id, toolMessage); e != nil {
				return "", nil, false, e
			}
			current = append(current, toolMessage)
			for _, att := range result.Attachments {
				if seenAttachments[att.URL] || len(attachments) >= 8 {
					continue
				}
				seenAttachments[att.URL] = true
				attachments = append(attachments, att)
			}
		}
	}
	return "", nil, true, fmt.Errorf("执行步数耗尽")
}

// failed records an explicit outcome after all recorded calls have paired results.
func (a *Agent) failed(id int64, cause error) (string, []Attachment, bool, error) {
	if err := a.Store.Append(id, Message{Role: "assistant", Content: "[本轮执行中断，任务未完成，请以已记录的工具结果为准]"}); err != nil {
		return "", nil, false, fmt.Errorf("%v; 保存中断信息: %w", cause, err)
	}
	return "", nil, true, cause
}
