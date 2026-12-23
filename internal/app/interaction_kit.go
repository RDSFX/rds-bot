package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxMemeEntries        = 100
	maxDailySocialLogs    = 500
	nightlyReviewToolName = "submit_meme_updates"
)

type dailyLogKey struct {
	agent   string
	session string
}

func nightlyReviewTool() ToolDefinition {
	return ToolDefinition{
		Type: "function",
		Function: ToolFunction{
			Name:        nightlyReviewToolName,
			Description: "拼装并提交夜间梗库复盘更新列表。每次复盘都必须调用此工具，不要直接输出纯文本。",
			Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "ops": {
      "type": "array",
      "description": "需要新增或更新的梗列表；若今天没有值得记录的新梗，传空数组 []",
      "items": {
        "type": "object",
        "properties": {
          "action": {
            "type": "string",
            "enum": ["ADD", "UPDATE", "DELETE"],
            "description": "ADD 表示新增梗，UPDATE 表示更新已有梗的接法，DELETE 表示移除过时梗"
          },
          "keyword": {
            "type": "string",
            "description": "触发词或梗的核心名称（尽量简短，2-8字）"
          },
          "meaning": {
            "type": "string",
            "description": "ADD/UPDATE 时必填，一句话说清含义、出处或本群背景（群内部梗标注【群梗】）"
          },
          "reply_style": {
            "type": "string",
            "description": "ADD/UPDATE 时必填，1 到 2 个地道幽默的群聊接话示范，用 / 分隔"
          }
        },
        "required": ["action", "keyword"]
      }
    }
  },
  "required": ["ops"]
}`),
		},
	}
}

func parseNightlyReviewOps(resp Message) ([]memeOp, string, error) {
	if len(resp.ToolCalls) > 0 {
		if len(resp.ToolCalls) != 1 {
			return nil, textContent(resp.Content), fmt.Errorf("模型返回了 %d 个工具调用（期望 1 个）", len(resp.ToolCalls))
		}
		call := resp.ToolCalls[0]
		if call.Function.Name != nightlyReviewToolName {
			return nil, textContent(resp.Content), fmt.Errorf("调用了未知工具 %q", call.Function.Name)
		}
		var payload struct {
			Ops []memeOp `json:"ops"`
		}
		dec := json.NewDecoder(strings.NewReader(call.Function.Arguments))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&payload); err != nil {
			return nil, call.Function.Arguments, err
		}
		if dec.Decode(new(any)) != io.EOF {
			return nil, call.Function.Arguments, fmt.Errorf("工具参数后存在多余内容")
		}
		return payload.Ops, call.Function.Arguments, nil
	}
	raw := stripJSONFence(textContent(resp.Content))
	var ops []memeOp
	if err := json.Unmarshal([]byte(raw), &ops); err != nil {
		return nil, raw, err
	}
	return ops, raw, nil
}

type memeEntry struct {
	Keyword    string `json:"keyword"`
	Meaning    string `json:"meaning"`
	ReplyStyle string `json:"reply_style"`
}

type memeOp struct {
	Action     string `json:"action"`
	Keyword    string `json:"keyword"`
	Meaning    string `json:"meaning"`
	ReplyStyle string `json:"reply_style"`
}

func matchMemesInText(entries []memeEntry, text string) []memeEntry {
	if len(entries) == 0 || strings.TrimSpace(text) == "" {
		return nil
	}
	lower := strings.ToLower(text)
	var matched []memeEntry
	for _, e := range entries {
		kw := strings.ToLower(strings.TrimSpace(e.Keyword))
		if kw != "" && strings.Contains(lower, kw) {
			matched = append(matched, e)
		}
	}
	return matched
}

func matchMemesInLines(entries []memeEntry, lines []socialLine) ([]memeEntry, bool) {
	if len(entries) == 0 || len(lines) == 0 {
		return nil, false
	}
	seen := make(map[int]bool)
	var matched []memeEntry
	hitNew := false
	for _, l := range lines {
		lower := strings.ToLower(l.Text)
		for i, e := range entries {
			kw := strings.ToLower(strings.TrimSpace(e.Keyword))
			if kw != "" && strings.Contains(lower, kw) {
				if !seen[i] {
					seen[i] = true
					matched = append(matched, e)
				}
				if l.New && !l.Self {
					hitNew = true
				}
			}
		}
	}
	return matched, hitNew
}

func batchHasSearchableText(batch socialBatch) bool {
	for _, l := range batch.Lines {
		if !l.New || l.Self {
			continue
		}
		s := l.Text
		for _, tag := range []string{"[图片]", "[历史图片]", "[语音]", "[引用语音]"} {
			s = strings.ReplaceAll(s, tag, "")
		}
		if strings.TrimSpace(s) != "" {
			return true
		}
	}
	return false
}

func (b *Bot) memeCommand(chatKind, chatID, arg string) (string, error) {
	cfg := b.configSnapshot()
	spec, ok := cfg.ResolveMemeAgent(chatKind, chatID)
	if !ok {
		return "当前未启用任何带梗库能力的 Agent", nil
	}
	if b.store == nil {
		return "", fmt.Errorf("数据库未初始化")
	}
	fields := strings.Fields(strings.TrimSpace(arg))
	sub := "list"
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
	}
	switch sub {
	case "list":
		entries, err := b.store.ListMemes(spec.Name)
		if err != nil {
			return "", err
		}
		if len(entries) == 0 {
			return fmt.Sprintf("当前梗库（%s）为空", spec.Name), nil
		}
		lines := make([]string, 0, len(entries)+2)
		lines = append(lines, fmt.Sprintf("当前梗库（%s）共 %d 条：", spec.Name, len(entries)))
		for i, e := range entries {
			lines = append(lines, fmt.Sprintf("%d. %s — %s", i+1, e.Keyword, clip(e.Meaning, 80)))
		}
		lines = append(lines, "使用 /meme del <关键词> 删除指定条目。")
		return strings.Join(lines, "\n"), nil
	case "del", "rm", "delete":
		kw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(arg), fields[0]))
		if kw == "" {
			return "用法：/meme del <关键词>", nil
		}
		_, _, deleted, err := b.store.MergeMemes(spec.Name, []memeOp{{Action: "DELETE", Keyword: kw}}, maxMemeEntries)
		if err != nil {
			return "", err
		}
		if deleted == 0 {
			return fmt.Sprintf("未找到梗: %s", kw), nil
		}
		return fmt.Sprintf("已删除梗: %s", kw), nil
	default:
		return "用法：/meme list 查看梗库，/meme del <关键词> 删除条目", nil
	}
}

func (b *Bot) hasNightlyReviewAgent() bool {
	for _, spec := range b.cfg.Agents {
		if spec.Capabilities.Memes && spec.ReviewPromptPath != "" {
			return true
		}
	}
	return false
}

func (b *Bot) recordDailySocialLocked(spec AgentSpec, m Incoming) {
	if !spec.Capabilities.Memes || spec.ReviewPromptPath == "" {
		return
	}
	text := strings.TrimSpace(m.Text)
	if text == "" {
		return
	}
	if b.dailySocialLogs == nil {
		b.dailySocialLogs = make(map[dailyLogKey][]string)
	}
	speaker := strings.TrimSpace(m.Name)
	if speaker == "" {
		speaker = m.UserID
	}
	line := fmt.Sprintf("[%s] %s: %s", time.Now().Format("15:04"), speaker, clip(text, 300))
	key := dailyLogKey{agent: spec.Name, session: m.Key()}
	logs := append(b.dailySocialLogs[key], line)
	if len(logs) > maxDailySocialLogs {
		logs = logs[len(logs)-maxDailySocialLogs:]
	}
	b.dailySocialLogs[key] = logs
}

func (b *Bot) runNightlyReviewLoop() {
	defer b.workers.Done()
	for {
		now := time.Now()
		next := time.Date(now.Year(), now.Month(), now.Day(), 3, 0, 0, 0, now.Location())
		if !next.After(now) {
			next = next.Add(24 * time.Hour)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-b.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
			b.runNightlyReviewOnce(b.ctx)
		}
	}
}

func (b *Bot) runNightlyReviewOnce(ctx context.Context) {
	if b.agent == nil || b.agent.Model == nil || b.store == nil {
		return
	}
	b.mu.Lock()
	if len(b.dailySocialLogs) == 0 {
		b.mu.Unlock()
		return
	}
	cfg := b.cfg
	snapshot := make(map[dailyLogKey][]string, len(b.dailySocialLogs))
	for k, lines := range b.dailySocialLogs {
		if len(lines) > 0 {
			snapshot[k] = append([]string(nil), lines...)
		}
	}
	b.dailySocialLogs = make(map[dailyLogKey][]string)
	b.mu.Unlock()

	if len(snapshot) == 0 {
		return
	}

	restoreLogs := func(k dailyLogKey, failed []string) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.dailySocialLogs == nil {
			b.dailySocialLogs = make(map[dailyLogKey][]string)
		}
		combined := append(append([]string(nil), failed...), b.dailySocialLogs[k]...)
		if len(combined) > maxDailySocialLogs {
			combined = combined[len(combined)-maxDailySocialLogs:]
		}
		b.dailySocialLogs[k] = combined
	}

	for key, lines := range snapshot {
		spec, ok := cfg.AgentByName(key.agent)
		if !ok || !spec.Capabilities.Memes || spec.ReviewPromptPath == "" {
			continue
		}
		rawPrompt, err := os.ReadFile(spec.ReviewPromptPath)
		if err != nil || !utf8.Valid(rawPrompt) {
			continue
		}
		promptTpl := strings.TrimSpace(strings.TrimPrefix(string(rawPrompt), "\ufeff"))
		if promptTpl == "" {
			continue
		}
		p, ok := spec.ResolvePreset(cfg, "")
		if !ok || p.Model == "" {
			continue
		}
		if ctx.Err() != nil {
			restoreLogs(key, lines)
			continue
		}
		memesJSON, err := b.store.ListMemesJSON(spec.Name)
		if err != nil {
			restoreLogs(key, lines)
			b.logger.Warn("读取梗库失败", "agent", spec.Name, "error", err)
			continue
		}
		content := strings.ReplaceAll(promptTpl, "{{EXISTING_MEMES_JSON}}", memesJSON)
		content = strings.ReplaceAll(content, "{{TODAY_CHAT_LOGS}}", strings.Join(lines, "\n"))

		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		resp, err := b.agent.Model.Complete(callCtx, p, []Message{{Role: "user", Content: content}}, []ToolDefinition{nightlyReviewTool()})
		cancel()
		if err != nil {
			restoreLogs(key, lines)
			b.logger.Warn("夜间梗库复盘请求失败", "agent", spec.Name, "session", key.session, "error", err)
			b.emitLog(LogEvent{Source: "social", Level: "error", Session: key.session, Title: "夜间梗库复盘失败", Detail: err.Error(), Meta: map[string]any{"agent": spec.Name, "model": p.Provider + "/" + p.Model}})
			continue
		}
		ops, raw, err := parseNightlyReviewOps(resp)
		if err != nil {
			restoreLogs(key, lines)
			b.logger.Warn("夜间梗库复盘 JSON 解析失败", "agent", spec.Name, "session", key.session, "error", err)
			b.emitLog(LogEvent{Source: "social", Level: "error", Session: key.session, Title: "夜间梗库复盘解析失败", Detail: raw, Meta: map[string]any{"agent": spec.Name, "model": p.Provider + "/" + p.Model}})
			continue
		}
		added, updated, deleted, err := b.store.MergeMemes(spec.Name, ops, maxMemeEntries)
		if err != nil {
			restoreLogs(key, lines)
			b.logger.Warn("夜间梗库写入失败", "agent", spec.Name, "session", key.session, "error", err)
			b.emitLog(LogEvent{Source: "social", Level: "error", Session: key.session, Title: "夜间梗库写入失败", Detail: err.Error(), Meta: map[string]any{"agent": spec.Name}})
			continue
		}
		b.emitLog(LogEvent{
			Source:  "social",
			Session: key.session,
			Title:   fmt.Sprintf("夜间梗库复盘完成 (+%d / ~%d / -%d)", added, updated, deleted),
			Detail:  raw,
			Meta:    map[string]any{"agent": spec.Name, "model": p.Provider + "/" + p.Model, "logs": len(lines)},
		})
	}
}
