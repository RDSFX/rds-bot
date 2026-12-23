package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

func socialSpeaker(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "群友"
	}
	return strings.Clone(clip(name, 80))
}

func socialEligible(m Incoming) bool {
	text := strings.TrimSpace(m.Text)
	if strings.HasPrefix(text, "/") {
		return false
	}
	return text != "" || len(m.Images) > 0 || m.Audio != ""
}

func initialSocialContent(m Incoming) string {
	text := strings.TrimSpace(m.Text)
	if text != "" {
		return text
	}
	var tags []string
	if len(m.Images) > 0 {
		tags = append(tags, "[图片]")
	}
	if m.Audio != "" {
		tags = append(tags, "[语音]")
	}
	return strings.Join(tags, " ")
}

func appendSocialBlock(base, block string) string {
	base = strings.TrimSpace(base)
	block = strings.TrimSpace(block)
	if base == "" {
		return block
	}
	if block == "" {
		return base
	}
	return base + "\n" + block
}

// admitDecisionLocked persists a deduplicated message into the unified messages table
// and schedules immediate serial evaluation on the session queue for a decision-mode Agent.
// Caller must hold b.mu.
func (b *Bot) admitDecisionLocked(m Incoming, route string, spec AgentSpec) error {
	if b.stopped || !spec.Capabilities.DecisionMode {
		return nil
	}
	if !socialEligible(m) {
		return nil
	}
	if len(m.Text) > b.cfg.Limits.InputBytes {
		b.logger.Warn("决策消息过长已跳过", "agent", spec.Name, "route", route, "session", m.Key(), "message_id", m.ID)
		return nil
	}
	generation, preset, err := b.store.Session(m.Key(), b.cfg.DefaultModelID)
	if err != nil {
		return err
	}
	s := b.sessions[m.Key()]
	if s == nil {
		if len(b.sessions) >= b.cfg.Limits.Sessions {
			b.logger.Warn("活跃会话达到上限，跳过决策消息", "agent", spec.Name, "route", route, "session", m.Key(), "message_id", m.ID)
			return nil
		}
		agentPresets, apErr := b.store.SessionAgentPresets(m.Key())
		if apErr != nil {
			return apErr
		}
		s = &session{key: m.Key(), generation: generation, preset: preset, agentPresets: agentPresets, queue: make(chan job, b.cfg.Limits.Queue)}
		b.sessions[m.Key()] = s
		b.workers.Add(1)
		go b.runSession(s)
	}
	if b.pending >= b.cfg.Limits.Pending {
		b.logger.Warn("全局待处理任务达到上限，跳过决策消息", "agent", spec.Name, "route", route, "session", m.Key(), "message_id", m.ID)
		return nil
	}
	msgID, accepted, err := b.store.InsertMessage(StoredMessage{
		Dedupe:     m.Dedupe(),
		Session:    m.Key(),
		Generation: s.generation,
		Route:      route,
		Agent:      spec.Name,
		MessageID:  m.ID,
		Role:       "user",
		Speaker:    socialSpeaker(m.Name),
		UserID:     m.UserID,
		Content:    initialSocialContent(m),
		ReplyID:    m.ReplyID,
		Mention:    m.Mention,
		HasImage:   len(m.Images) > 0,
	})
	if err != nil || !accepted {
		return err
	}
	b.recordDailySocialLocked(spec, m)
	j := job{incoming: m, social: true, route: route, agentName: spec.Name, socialMsgID: msgID, generation: s.generation, epoch: s.epoch}
	select {
	case s.queue <- j:
		b.pending++
		return nil
	default:
		b.logger.Warn("会话队列已满，跳过决策评估（消息已入库）", "agent", spec.Name, "route", route, "session", m.Key(), "message_id", m.ID)
		return nil
	}
}

// handleFallbackDecision hands a message confirmed to route to a decision-mode Agent
// directly into the decision pipeline, reusing any already-fetched quote.
func (b *Bot) handleFallbackDecision(ctx context.Context, s *session, j job, quote *QuotedMessage, route string, spec AgentSpec) {
	cfg := b.configSnapshot()
	if !spec.Capabilities.DecisionMode {
		return
	}
	if !socialEligible(j.incoming) || len(j.incoming.Text) > cfg.Limits.InputBytes {
		return
	}
	msgID, accepted, err := b.store.InsertMessage(StoredMessage{
		Dedupe:     j.incoming.Dedupe(),
		Session:    j.incoming.Key(),
		Generation: j.generation,
		Route:      route,
		Agent:      spec.Name,
		MessageID:  j.incoming.ID,
		Role:       "user",
		Speaker:    socialSpeaker(j.incoming.Name),
		UserID:     j.incoming.UserID,
		Content:    initialSocialContent(j.incoming),
		ReplyID:    j.incoming.ReplyID,
		Mention:    j.incoming.Mention,
		HasImage:   len(j.incoming.Images) > 0,
	})
	if err != nil {
		b.logger.Warn("社交消息写入失败", "agent", spec.Name, "route", route, "session", j.incoming.Key(), "error", err)
		return
	}
	if !accepted {
		return
	}
	b.mu.Lock()
	b.recordDailySocialLocked(spec, j.incoming)
	b.mu.Unlock()
	j.social = true
	j.route = route
	j.agentName = spec.Name
	j.socialMsgID = msgID
	b.runDecisionJob(ctx, s, j, quote, spec)
}

func (b *Bot) finalizeTaskReplyMessage(taskID int64, replyText string, attachments []Attachment, messageID string) {
	if b.store == nil || taskID <= 0 {
		return
	}
	content := formatSocialCandidate(CleanMarkdown(replyText), attachments)
	if content == "" {
		return
	}
	hasImage := false
	for _, att := range attachments {
		if att.Type == "image" {
			hasImage = true
			break
		}
	}
	if err := b.store.FinalizeTaskReplyMessage(taskID, messageID, content, hasImage); err != nil {
		b.logger.Warn("更新任务回复消息记录失败", "task", taskID, "error", err)
	}
}

func buildSocialBatch(rows []StoredMessage, currentID int64, waiting bool, directImages []string) socialBatch {
	lines := make([]socialLine, 0, len(rows))
	idToNumber := make(map[string]int, len(rows))
	for i, row := range rows {
		num := i + 1
		if row.MessageID != "" {
			idToNumber[row.MessageID] = num
		}
		replyNum := 0
		if row.ReplyID != "" {
			replyNum = idToNumber[row.ReplyID]
		}
		text := row.Content
		isCurrent := row.ID == currentID
		if isCurrent {
			if strings.TrimSpace(text) == "" && (row.HasImage || len(directImages) > 0) {
				text = "[图片]"
			}
		} else if row.HasImage && !strings.Contains(text, "[历史图片]") && !strings.Contains(text, "[图片解读]") {
			text = appendSocialBlock(text, "[历史图片]")
		}
		lines = append(lines, socialLine{
			Number:  num,
			Time:    row.Created.Local().Format("15:04:05"),
			Speaker: row.Speaker,
			UserID:  row.UserID,
			Text:    text,
			Self:    row.Role == "assistant",
			Mention: row.Mention,
			Reply:   replyNum,
			New:     isCurrent,
			id:      row.MessageID,
			at:      row.Created,
		})
	}
	return socialBatch{Lines: lines, Waiting: waiting, batchImages: directImages}
}

func (b *Bot) runDecisionJob(ctx context.Context, s *session, j job, preloadedQuote *QuotedMessage, spec AgentSpec) {
	select {
	case b.socialSlots <- struct{}{}:
		defer func() { <-b.socialSlots }()
	case <-ctx.Done():
		return
	}

	started := time.Now()
	cfg := b.configSnapshot()
	if latest, ok := cfg.AgentByName(spec.Name); ok {
		spec = latest
	}
	b.mu.Lock()
	overrideID := s.agentPreset(spec.Name)
	b.mu.Unlock()
	p, _ := spec.ResolvePreset(cfg, overrideID)

	var modelClient ModelClient
	var httpClient *http.Client
	if b.agent != nil {
		modelClient = b.agent.Model
		httpClient = b.agent.HTTP
	}

	prepped, _ := PrepareInputMedia(ctx, MediaPrepOptions{
		Config:    cfg,
		Spec:      spec,
		Preset:    p,
		Incoming:  j.incoming,
		Quote:     preloadedQuote,
		Strict:    false,
		Transport: b.transport,
		Store:     b.store,
		Model:     modelClient,
		HTTP:      httpClient,
		Logger:    b.logger,
		EmitLog:   b.emitLog,
		LogSource: "social",
	})

	socialTask := &toolTask{
		session:    j.incoming.Key(),
		generation: j.generation,
		route:      j.route,
		agentName:  spec.Name,
		logSource:  "social",
		store:      b.store,
		images:     prepped.ResolvedImages,
		audio:      prepped.AudioTranscript,
		vision:     prepped.VisionFn,
	}
	defer func() {
		if socialTask.dir != "" {
			if rmErr := os.RemoveAll(socialTask.dir); rmErr != nil {
				b.logger.Warn("清理社交任务目录失败", "agent", spec.Name, "session", j.incoming.Key(), "error", rmErr)
			}
		}
	}()

	content := strings.TrimSpace(prepped.Incoming.Text)
	if content == "" && prepped.KeepHasImage {
		content = "[图片]"
	}
	if j.socialMsgID > 0 {
		if err := b.store.UpdateMessageContent(j.socialMsgID, content, prepped.KeepHasImage); err != nil {
			b.logger.Warn("更新社交消息内容失败", "agent", spec.Name, "session", j.incoming.Key(), "error", err)
		}
	}

	b.mu.Lock()
	waiting := s.socialWaiting
	valid := s.epoch == j.epoch && s.generation == j.generation && ctx.Err() == nil
	b.mu.Unlock()

	var batch socialBatch
	if valid {
		rows, err := b.store.TimelineHistory(j.incoming.Key(), j.generation, spec.EffectiveWindowMessages(), j.socialMsgID)
		if err != nil {
			b.logger.Warn("读取对话时间线失败", "agent", spec.Name, "session", j.incoming.Key(), "error", err)
			return
		}
		batch = buildSocialBatch(rows, j.socialMsgID, waiting, prepped.DirectImages)
	}

	d, status := socialDecision{}, "cancelled"
	if valid && ctx.Err() == nil && len(batch.Lines) > 0 && b.agent != nil {
		reg := b.agent.registryFor(spec)
		d, status = spec.Decide(ctx, b.agent.Model, p, batch, reg, cfg, socialTask, b.emitLog)
	}
	if ctx.Err() != nil {
		status = "cancelled"
	}
	elapsed := time.Since(started).Milliseconds()
	b.finishDecision(ctx, s, j, spec, p, batch, d, status, elapsed)
}

func formatSocialCandidate(text string, attachments []Attachment) string {
	text = strings.TrimSpace(text)
	if len(attachments) == 0 {
		return text
	}
	names := make([]string, 0, len(attachments))
	allImages := true
	for _, att := range attachments {
		if att.Type != "image" {
			allImages = false
		}
		name := strings.TrimSpace(att.Name)
		if name == "" {
			name = att.Type
		}
		names = append(names, name)
	}
	label := "附件"
	if allImages {
		label = "图片"
	}
	tag := fmt.Sprintf("[%s: %s]", label, strings.Join(names, ", "))
	if text == "" {
		return tag
	}
	return text + " " + tag
}

func deliveryErrStatus(err error) string {
	var deliveryErr *DeliveryError
	if errors.As(err, &deliveryErr) && !deliveryErr.Unknown {
		return "failed"
	}
	return "unknown"
}

func (b *Bot) finishDecision(ctx context.Context, s *session, j job, spec AgentSpec, p Preset, batch socialBatch, d socialDecision, status string, elapsed int64) {
	target := ""
	for _, l := range batch.Lines {
		if l.Number == d.Target {
			target = l.id
		}
	}
	b.mu.Lock()
	invalid := ctx.Err() != nil || b.stopped || s.epoch != j.epoch || s.generation != j.generation
	switch {
	case invalid:
		status = "cancelled"
	case status != "ok":
	case d.Action == "wait":
		s.socialWaiting = true
	default:
		s.socialWaiting = false
	}
	b.mu.Unlock()

	if status == "ok" && d.Action == "say" {
		recentCount, rateErr := b.store.CountRecentDecisions(j.incoming.Key())
		switch {
		case rateErr == nil && recentCount >= spec.EffectiveRateLimit():
			status = "limited"
		case spec.Config.ShadowMode:
			status = "shadow"
		default:
			status = "sending"
		}
	}

	candidate := formatSocialCandidate(d.Text, d.Attachments)
	id, err := b.store.InsertDecision(DecisionRecord{
		Session:    j.incoming.Key(),
		Generation: j.generation,
		Route:      j.route,
		Agent:      spec.Name,
		Provider:   p.Provider,
		Model:      p.Model,
		Shadow:     spec.Config.ShadowMode,
		Action:     d.Action,
		TargetID:   target,
		Candidate:  candidate,
		ElapsedMS:  elapsed,
		Status:     status,
	})
	if err == nil && len(d.toolCallIDs) > 0 {
		if linkErr := b.store.LinkDecisionToolCalls(id, d.toolCallIDs); linkErr != nil {
			b.logger.Warn("关联决策工具调用失败", "decision", id, "error", linkErr)
		}
	}
	level := "info"
	if status == "timeout" || status == "model_error" || status == "invalid" || status == "oversize" {
		level = "error"
	}
	detail := candidate
	if d.errDetail != "" {
		detail = d.errDetail
	}
	if level == "error" {
		b.logger.Warn("决策异常", "agent", spec.Name, "route", j.route, "session", j.incoming.Key(), "status", status, "model", p.Provider+"/"+p.Model, "detail", detail)
	}
	b.emitLog(LogEvent{
		Source:  "social",
		Level:   level,
		Session: j.incoming.Key(),
		Title:   fmt.Sprintf("决策 %s [%s]", d.Action, status),
		Detail:  detail,
		Meta:    map[string]any{"agent": spec.Name, "route": j.route, "model": p.Provider + "/" + p.Model, "elapsed_ms": elapsed, "shadow": spec.Config.ShadowMode, "target": target, "attachments": len(d.Attachments)},
	})
	if err != nil {
		b.logger.Error("决策记录写入失败", "error", err)
		return
	}
	if status != "sending" {
		return
	}
	b.mu.Lock()
	valid := ctx.Err() == nil && !b.stopped && s.epoch == j.epoch && s.generation == j.generation
	b.mu.Unlock()
	messageID := ""
	status = "cancelled"
	if valid {
		address := Incoming{Kind: j.incoming.Kind, ChatID: j.incoming.ChatID, SelfID: j.incoming.SelfID}
		status = "sent"
		sentText := false
		var sentAttachments []Attachment
		if d.Text != "" {
			sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			msgID, sendErr := b.transport.Send(sendCtx, address, d.Text, nil)
			cancel()
			if sendErr != nil {
				status = deliveryErrStatus(sendErr)
			} else {
				sentText = true
				messageID = msgID
			}
		}
		if status == "sent" {
			for i := range d.Attachments {
				att := d.Attachments[i]
				sendCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				msgID, sendErr := b.transport.Send(sendCtx, address, "", &att)
				cancel()
				if sendErr != nil {
					status = deliveryErrStatus(sendErr)
					break
				}
				sentAttachments = append(sentAttachments, att)
				if messageID == "" && msgID != "" {
					messageID = msgID
				}
			}
		}
		if sentText || len(sentAttachments) > 0 {
			actualText := ""
			if sentText {
				actualText = d.Text
			}
			actualContent := formatSocialCandidate(actualText, sentAttachments)
			hasImageAtt := false
			for _, att := range sentAttachments {
				if att.Type == "image" {
					hasImageAtt = true
					break
				}
			}
			if _, _, insErr := b.store.InsertMessage(StoredMessage{
				Session:    j.incoming.Key(),
				Generation: j.generation,
				Route:      j.route,
				Agent:      spec.Name,
				MessageID:  messageID,
				Role:       "assistant",
				Speaker:    "Bot",
				UserID:     j.incoming.SelfID,
				Content:    actualContent,
				HasImage:   hasImageAtt,
			}); insErr != nil {
				b.logger.Warn("决策回复写入消息表失败", "agent", spec.Name, "session", j.incoming.Key(), "error", insErr)
			}
		}
	}
	if err = b.store.UpdateDecisionDelivery(id, status, messageID); err != nil {
		b.logger.Error("决策发送回执写入失败", "error", err)
	}
}
