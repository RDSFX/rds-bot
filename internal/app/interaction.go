package app

import (
	"bytes"
	"context"
	"encoding/json"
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

// admitSocialLocked persists a deduplicated group message into social_messages
// and schedules immediate serial evaluation on the group's session queue.
// Caller must hold b.mu.
func (b *Bot) admitSocialLocked(m Incoming) error {
	if b.stopped || !b.cfg.Interaction.Enabled || m.Kind != "group" || !contains(b.cfg.Interaction.Groups, m.ChatID) {
		return nil
	}
	if !socialEligible(m) {
		return nil
	}
	if len(m.Text) > b.cfg.Limits.InputBytes {
		b.logger.Warn("社交消息过长已跳过", "session", m.Key(), "message_id", m.ID)
		return nil
	}
	generation, preset, err := b.store.Session(m.Key(), b.cfg.DefaultModelID)
	if err != nil {
		return err
	}
	s := b.sessions[m.Key()]
	if s == nil {
		if len(b.sessions) >= b.cfg.Limits.Sessions {
			b.logger.Warn("活跃会话达到上限，跳过社交消息", "session", m.Key(), "message_id", m.ID)
			return nil
		}
		s = &session{key: m.Key(), generation: generation, preset: preset, queue: make(chan job, b.cfg.Limits.Queue)}
		b.sessions[m.Key()] = s
		b.workers.Add(1)
		go b.runSession(s)
	}
	if b.pending >= b.cfg.Limits.Pending {
		b.logger.Warn("全局待处理任务达到上限，跳过社交消息", "session", m.Key(), "message_id", m.ID)
		return nil
	}
	msgID, accepted, err := b.store.InsertSocialMessage(m.Dedupe(), SocialMessage{
		Session:    m.Key(),
		Generation: s.generation,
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
	b.recordDailySocialLocked(m)
	j := job{incoming: m, social: true, socialMsgID: msgID, generation: s.generation, epoch: s.epoch}
	select {
	case s.queue <- j:
		b.pending++
		return nil
	default:
		b.logger.Warn("会话队列已满，跳过社交评估（消息已入库）", "session", m.Key(), "message_id", m.ID)
		return nil
	}
}

// handleFallbackSocial hands a group reply message that was confirmed not to
// target the Bot directly into the social pipeline, reusing the fetched quote.
func (b *Bot) handleFallbackSocial(ctx context.Context, s *session, j job, quote *QuotedMessage) {
	cfg := b.configSnapshot()
	if !cfg.Interaction.Enabled || j.incoming.Kind != "group" || !contains(cfg.Interaction.Groups, j.incoming.ChatID) {
		return
	}
	if !socialEligible(j.incoming) || len(j.incoming.Text) > cfg.Limits.InputBytes {
		return
	}
	msgID, accepted, err := b.store.InsertSocialMessage(j.incoming.Dedupe(), SocialMessage{
		Session:    j.incoming.Key(),
		Generation: j.generation,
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
		b.logger.Warn("社交消息写入失败", "session", j.incoming.Key(), "error", err)
		return
	}
	if !accepted {
		return
	}
	b.mu.Lock()
	b.recordDailySocialLocked(j.incoming)
	b.mu.Unlock()
	j.social = true
	j.socialMsgID = msgID
	b.runSocialJob(ctx, s, j, quote)
}

func (b *Bot) recordTaskReplyToSocial(m Incoming, generation int64, replyText string, attachments []Attachment, messageID string) {
	cfg := b.configSnapshot()
	if b.store == nil || !cfg.Interaction.Enabled || m.Kind != "group" || !contains(cfg.Interaction.Groups, m.ChatID) {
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
	if _, _, err := b.store.InsertSocialMessage("", SocialMessage{
		Session:    m.Key(),
		Generation: generation,
		MessageID:  messageID,
		Role:       "assistant",
		Speaker:    "Bot",
		UserID:     m.SelfID,
		Content:    content,
		HasImage:   hasImage,
	}); err != nil {
		b.logger.Warn("任务回复同步社交上下文失败", "session", m.Key(), "error", err)
	}
}

func (b *Bot) prepareSocialQuote(ctx context.Context, cfg Config, m Incoming, quote *QuotedMessage) Incoming {
	if m.ReplyID == "" {
		return m
	}
	if quote == nil && b.transport != nil {
		q, err := b.transport.Quote(ctx, m)
		if err != nil {
			b.logger.Warn("社交引用消息获取失败", "session", m.Key(), "reply_id", m.ReplyID, "error", err)
			b.emitLog(LogEvent{Source: "social", Level: "warn", Session: m.Key(), Title: "社交引用消息获取失败", Detail: err.Error(), Meta: map[string]any{"reply_id": m.ReplyID}})
			return m
		}
		quote = &q
	}
	if quote == nil {
		return m
	}
	hasSender := quote.UserID != "" || quote.Name != ""
	combined := append(append([]string(nil), quote.Images...), m.Images...)
	if len(combined) > 4 {
		b.logger.Warn("社交消息与引用图片超过 4 张，仅保留前 4 张", "session", m.Key(), "total", len(combined))
		combined = combined[:4]
	}
	quotedImageCount := min(len(quote.Images), len(combined))
	if hasSender || quote.Text != "" || quote.Audio != "" || quotedImageCount > 0 {
		label := quote.Text
		if hasSender {
			label = "原发言者 " + senderIdentity(quote.Name, quote.UserID)
			if quote.Text != "" {
				label += "\n" + quote.Text
			}
		}
		if quote.Audio != "" {
			if cfg.Tools.WebProvider != "" {
				src, err := b.resolveAudio(ctx, quote.Audio)
				if err == nil {
					var transcript string
					transcript, err = cfg.transcribe(ctx, src)
					if err == nil {
						b.emitLog(LogEvent{Source: "social", Session: m.Key(), Title: "社交引用语音转写", Detail: clip(transcript, 300)})
						label += "\n[引用语音转写]\n" + transcript
					} else {
						b.logger.Warn("社交引用语音转写失败", "session", m.Key(), "error", err)
						b.emitLog(LogEvent{Source: "social", Level: "warn", Session: m.Key(), Title: "社交引用语音转写失败", Detail: err.Error()})
						label += "\n[引用语音]"
					}
				} else {
					b.logger.Warn("社交引用语音解析失败", "session", m.Key(), "error", err)
					b.emitLog(LogEvent{Source: "social", Level: "warn", Session: m.Key(), Title: "社交引用语音解析失败", Detail: err.Error()})
					label += "\n[引用语音]"
				}
			} else {
				label += "\n[引用语音]"
			}
		}
		if quotedImageCount > 0 {
			label += fmt.Sprintf("\n[引用图片 %d 张，附在本轮图片列表开头]", quotedImageCount)
		}
		m.Text = "[引用内容]\n" + label + "\n[当前发言]\n" + m.Text
	}
	m.Images = combined
	return m
}

func (b *Bot) prepareSocialAudio(ctx context.Context, cfg Config, m Incoming) Incoming {
	if m.Audio == "" {
		return m
	}
	if cfg.Tools.WebProvider == "" {
		m.Text = appendSocialBlock(m.Text, "[语音]")
		return m
	}
	src, err := b.resolveAudio(ctx, m.Audio)
	if err != nil {
		b.logger.Warn("社交语音解析失败", "session", m.Key(), "error", err)
		b.emitLog(LogEvent{Source: "social", Level: "warn", Session: m.Key(), Title: "社交语音解析失败", Detail: err.Error()})
		m.Text = appendSocialBlock(m.Text, "[语音]")
		return m
	}
	transcript, err := cfg.transcribe(ctx, src)
	if err != nil {
		b.logger.Warn("社交语音转写失败", "session", m.Key(), "error", err)
		b.emitLog(LogEvent{Source: "social", Level: "warn", Session: m.Key(), Title: "社交语音转写失败", Detail: err.Error()})
		m.Text = appendSocialBlock(m.Text, "[语音]")
		return m
	}
	b.emitLog(LogEvent{Source: "social", Session: m.Key(), Title: "社交语音转写", Detail: clip(transcript, 300)})
	m.Text = appendSocialBlock(m.Text, "[语音转写]\n"+transcript)
	return m
}

// prepareSocialImages resolves, downloads, and routes images for the social agent
// identically to the task agent (merging quoted+current up to 4 images, using
// vision_prompt.md + vision_cache + vision_seconds for non-vision models, or
// passing images directly for native-vision models).
func (b *Bot) prepareSocialImages(ctx context.Context, cfg Config, sessionKey string, p Preset, m Incoming) (Incoming, []string, bool) {
	out, direct, _, keep := b.prepareSocialImagesWithRaw(ctx, cfg, sessionKey, p, m)
	return out, direct, keep
}

func (b *Bot) prepareSocialImagesWithRaw(ctx context.Context, cfg Config, sessionKey string, p Preset, m Incoming) (Incoming, []string, []string, bool) {
	if len(m.Images) == 0 || b.agent == nil {
		return m, nil, nil, false
	}
	imgs := append([]string(nil), m.Images...)
	if len(imgs) > 4 {
		imgs = imgs[:4]
	}
	if resolver, ok := b.transport.(ImageResolver); ok {
		var err error
		imgs, err = resolver.ResolveImages(ctx, imgs)
		if err != nil {
			b.logger.Warn("社交图片解析失败", "session", sessionKey, "error", err)
			b.emitLog(LogEvent{Source: "social", Level: "warn", Session: sessionKey, Title: "社交图片解析失败", Detail: err.Error()})
			return m, nil, nil, true
		}
	}
	prepared, err := b.agent.prepareImages(ctx, Incoming{Images: imgs})
	if err != nil {
		b.logger.Warn("社交图片下载失败", "session", sessionKey, "error", err)
		b.emitLog(LogEvent{Source: "social", Level: "warn", Session: sessionKey, Title: "社交图片解析失败", Detail: err.Error()})
		return m, nil, nil, true
	}
	resolved := prepared.Images
	if len(resolved) == 0 {
		return m, nil, nil, false
	}
	if !cfg.UsesImageInterpreter(p) {
		mimes, totalBytes := describeImagesForLog(resolved)
		b.emitLog(LogEvent{
			Source:  "social",
			Session: sessionKey,
			Title:   "触发社交图片直传",
			Meta: map[string]any{
				"model":  p.Provider + "/" + p.Model,
				"images": len(resolved),
				"mimes":  mimes,
				"bytes":  totalBytes,
			},
		})
		m.Images = resolved
		return m, resolved, resolved, true
	}
	if b.agent.Model == nil {
		return m, nil, resolved, true
	}
	if !cfg.Default.Vision.Enabled() {
		b.emitLog(LogEvent{Source: "social", Level: "warn", Session: sessionKey, Title: "跳过社交识图（未配置 vision 渠道）", Meta: map[string]any{"images": len(resolved)}})
		return m, nil, resolved, true
	}
	vcfg, ok := cfg.ChatProviders[cfg.Default.Vision.Provider]
	if !ok || strings.TrimSpace(cfg.Default.Vision.Model) == "" {
		return m, nil, resolved, true
	}
	vp := presetFor(vcfg, ModelInfo{
		Provider: cfg.Default.Vision.Provider,
		Name:     cfg.Default.Vision.Model,
		ID:       stableModelID(cfg.Default.Vision.Provider, cfg.Default.Vision.Model),
	})
	mimes, totalBytes := describeImagesForLog(resolved)
	question := "请识别图片中的具体人物/角色/IP/地点/事件梗，完整提取画面文字，并结合用户问题提供高辨识度的视觉细节：" + m.Text
	b.emitLog(LogEvent{
		Source:  "social",
		Session: sessionKey,
		Title:   "触发社交识图",
		Detail:  clip(question, 300),
		Meta: map[string]any{
			"model":  vp.Provider + "/" + vp.Model,
			"images": len(resolved),
			"mimes":  mimes,
			"bytes":  totalBytes,
		},
	})
	started := time.Now()
	visionCtx, cancel := context.WithTimeout(ctx, cfg.visionTimeout())
	desc, hit, err := cachedVisionComplete(visionCtx, b.store, b.agent.Model, vp, cfg.VisionPrompt, question, resolved)
	cancel()
	elapsed := time.Since(started)
	if err != nil {
		b.logger.Warn("社交识图模型失败", "session", sessionKey, "error", err)
		b.emitLog(LogEvent{
			Source:  "social",
			Level:   "warn",
			Session: sessionKey,
			Title:   "社交识图失败",
			Detail:  err.Error(),
			Meta: map[string]any{
				"model":      vp.Provider + "/" + vp.Model,
				"images":     len(resolved),
				"mimes":      mimes,
				"bytes":      totalBytes,
				"elapsed_ms": elapsed.Milliseconds(),
			},
		})
		return m, nil, resolved, true
	}
	b.emitLog(LogEvent{
		Source:  "social",
		Session: sessionKey,
		Title:   "社交识图",
		Detail:  desc,
		Meta: map[string]any{
			"model":      vp.Provider + "/" + vp.Model,
			"images":     len(resolved),
			"mimes":      mimes,
			"bytes":      totalBytes,
			"cache_hit":  hit,
			"elapsed_ms": elapsed.Milliseconds(),
		},
	})
	m.Text = appendSocialBlock(m.Text, "[图片解读]\n"+desc)
	m.Images = nil
	return m, nil, resolved, false
}

func buildSocialBatch(rows []SocialMessage, currentID int64, waiting bool, directImages []string) socialBatch {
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

func (b *Bot) cachedSocialSkills(dir string) map[string]skill {
	b.socialSkillsMu.Lock()
	defer b.socialSkillsMu.Unlock()
	if b.socialSkillsLoaded {
		return b.socialSkills
	}
	skills, err := loadSkills(dir)
	if err != nil {
		b.logger.Warn("加载社交技能失败", "dir", dir, "error", err)
		return nil
	}
	b.socialSkills = skills
	b.socialSkillsLoaded = true
	return skills
}

func (b *Bot) runSocialJob(ctx context.Context, s *session, j job, preloadedQuote *QuotedMessage) {
	select {
	case b.socialSlots <- struct{}{}:
		defer func() { <-b.socialSlots }()
	case <-ctx.Done():
		return
	}

	started := time.Now()
	cfg := b.configSnapshot()
	v := cfg.Interaction
	p := v.preset
	if p.Model == "" {
		p = cfg.Presets[cfg.DefaultModelID]
	}

	incoming := j.incoming
	incoming.Images = append([]string(nil), incoming.Images...)
	incoming = b.prepareSocialQuote(ctx, cfg, incoming, preloadedQuote)
	incoming = b.prepareSocialAudio(ctx, cfg, incoming)
	var directImages, resolvedImages []string
	var keepHasImage bool
	incoming, directImages, resolvedImages, keepHasImage = b.prepareSocialImagesWithRaw(ctx, cfg, j.incoming.Key(), p, incoming)

	socialTask := &toolTask{images: resolvedImages}
	defer func() {
		if socialTask.dir != "" {
			if rmErr := os.RemoveAll(socialTask.dir); rmErr != nil {
				b.logger.Warn("清理社交任务目录失败", "session", j.incoming.Key(), "error", rmErr)
			}
		}
	}()

	content := strings.TrimSpace(incoming.Text)
	if content == "" && keepHasImage {
		content = "[图片]"
	}
	if j.socialMsgID > 0 {
		if err := b.store.UpdateSocialMessage(j.socialMsgID, content, keepHasImage); err != nil {
			b.logger.Warn("更新社交消息内容失败", "session", j.incoming.Key(), "error", err)
		}
	}

	b.mu.Lock()
	waiting := s.socialWaiting
	valid := s.epoch == j.epoch && s.generation == j.generation && ctx.Err() == nil
	b.mu.Unlock()

	var batch socialBatch
	if valid {
		rows, err := b.store.SocialHistory(j.incoming.Key(), j.generation, v.Window, j.socialMsgID)
		if err != nil {
			b.logger.Warn("读取社交上下文失败", "session", j.incoming.Key(), "error", err)
			return
		}
		batch = buildSocialBatch(rows, j.socialMsgID, waiting, directImages)
	}

	d, status := socialDecision{}, "cancelled"
	if valid && ctx.Err() == nil && len(batch.Lines) > 0 {
		var hooks socialHooks
		var httpClient *http.Client
		if b.agent != nil {
			httpClient = b.agent.HTTP
		}
		hooks.moegirl = func(mctx context.Context, query string) (string, error) {
			mgCtx, cancel := context.WithTimeout(mctx, 15*time.Second)
			defer cancel()
			res, err := searchMoegirl(mgCtx, httpClient, "", query)
			if err != nil {
				b.emitLog(LogEvent{
					Source:  "social",
					Level:   "warn",
					Session: j.incoming.Key(),
					Title:   "萌娘百科查询失败",
					Detail:  err.Error(),
					Meta:    map[string]any{"query": query},
				})
				return "", err
			}
			b.emitLog(LogEvent{
				Source:  "social",
				Session: j.incoming.Key(),
				Title:   "萌娘百科查询",
				Detail:  clip(res, 200),
				Meta:    map[string]any{"query": query},
			})
			return res, nil
		}
		if cfg.Tools.WebProvider != "" {
			hooks.search = func(sctx context.Context, query string) (string, error) {
				body, _ := json.Marshal(map[string]string{"query": query})
				return b.configSnapshot().toolRequest(sctx, "/tools/search", "application/json", bytes.NewReader(body))
			}
		}
		if v.memesPath != "" {
			hooks.saveMeme = func(op memeOp) (string, error) {
				added, updated, _, mergeErr := mergeMemes(v.memesPath, []memeOp{op}, maxMemeEntries)
				if mergeErr != nil {
					return "", mergeErr
				}
				b.emitLog(LogEvent{
					Source:  "social",
					Session: j.incoming.Key(),
					Title:   fmt.Sprintf("社交自学习录入梗库 (+%d / ~%d)", added, updated),
					Detail:  fmt.Sprintf("%s — %s", op.Keyword, op.Meaning),
					Meta:    map[string]any{"keyword": op.Keyword},
				})
				return fmt.Sprintf("已录入梗库: %s（新增 %d / 更新 %d）", op.Keyword, added, updated), nil
			}
		}
		if cfg.Tools.SkillsDir != "" {
			if skills := b.cachedSocialSkills(cfg.Tools.SkillsDir); len(skills) > 0 {
				hooks.skillDesc = buildReadSkillDescription(skills)
				hooks.readSkill = func(args json.RawMessage) (ToolResult, error) {
					res, err := executeReadSkill(cfg, socialTask, skills, args)
					level := "info"
					detail := clip(res.Content, 300)
					if err != nil {
						level = "warn"
						detail = err.Error()
					}
					b.emitLog(LogEvent{Source: "social", Level: level, Session: j.incoming.Key(), Title: "社交读取技能 read_skill", Detail: detail, Meta: map[string]any{"args": string(args)}})
					return res, err
				}
				if cfg.Tools.HostTools {
					hooks.attachFile = func(args json.RawMessage) (ToolResult, error) {
						res, err := executeAttachFile(cfg, socialTask, args)
						level := "info"
						detail := res.Content
						if err != nil {
							level = "warn"
							detail = err.Error()
						}
						b.emitLog(LogEvent{Source: "social", Level: level, Session: j.incoming.Key(), Title: "社交附加文件 attach_file", Detail: detail, Meta: map[string]any{"attachments": len(res.Attachments)}})
						return res, err
					}
					hooks.listDir = func(args json.RawMessage) (ToolResult, error) {
						res, err := executeListDir(cfg, socialTask, args)
						level := "info"
						detail := clip(res.Content, 300)
						if err != nil {
							level = "warn"
							detail = err.Error()
						}
						b.emitLog(LogEvent{Source: "social", Level: level, Session: j.incoming.Key(), Title: "社交查看目录 list_dir", Detail: detail})
						return res, err
					}
					hooks.runSkill = func(rctx context.Context, args json.RawMessage) (ToolResult, error) {
						startedRun := time.Now()
						res, err := executeSkillScript(rctx, cfg, socialTask, args, skills)
						level := "info"
						detail := clip(res.Content, 300)
						if err != nil {
							level = "warn"
							detail = err.Error()
						}
						b.emitLog(LogEvent{
							Source:  "social",
							Level:   level,
							Session: j.incoming.Key(),
							Title:   "社交执行技能脚本 run_command",
							Detail:  detail,
							Meta:    map[string]any{"args": string(args), "attachments": len(res.Attachments), "elapsed_ms": time.Since(startedRun).Milliseconds()},
						})
						return res, err
					}
				}
			}
		}
		d, status = v.decideWithHooks(ctx, b.agent.Model, p, batch, hooks)
	}
	if ctx.Err() != nil {
		status = "cancelled"
	}
	elapsed := time.Since(started).Milliseconds()
	b.finishSocial(ctx, s, j, cfg, p, batch, d, status, elapsed)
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

func (b *Bot) finishSocial(ctx context.Context, s *session, j job, cfg Config, p Preset, batch socialBatch, d socialDecision, status string, elapsed int64) {
	v := cfg.Interaction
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
		recentCount, rateErr := b.store.CountRecentSocialReplies(j.incoming.Key())
		switch {
		case rateErr == nil && recentCount >= v.Rate:
			status = "limited"
		case v.Shadow:
			status = "shadow"
		default:
			status = "sending"
		}
	}

	candidate := formatSocialCandidate(d.Text, d.Attachments)
	var id int64
	err := b.store.db.QueryRow(`INSERT INTO interaction_decisions(session,provider,model,shadow,action,target_id,candidate,elapsed_ms,status) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`, j.incoming.Key(), p.Provider, p.Model, v.Shadow, d.Action, target, candidate, elapsed, status).Scan(&id)
	level := "info"
	if status == "timeout" || status == "model_error" || status == "invalid" || status == "oversize" {
		level = "error"
	}
	detail := candidate
	if d.errDetail != "" {
		detail = d.errDetail
	}
	if level == "error" {
		b.logger.Warn("社交决策异常", "session", j.incoming.Key(), "status", status, "model", p.Provider+"/"+p.Model, "detail", detail)
	}
	b.emitLog(LogEvent{
		Source:  "social",
		Level:   level,
		Session: j.incoming.Key(),
		Title:   fmt.Sprintf("社交决策 %s [%s]", d.Action, status),
		Detail:  detail,
		Meta:    map[string]any{"model": p.Provider + "/" + p.Model, "elapsed_ms": elapsed, "shadow": v.Shadow, "target": target, "attachments": len(d.Attachments)},
	})
	if err != nil {
		b.logger.Error("旁听决策写入失败", "error", err)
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
		address := Incoming{Kind: "group", ChatID: j.incoming.ChatID, SelfID: j.incoming.SelfID}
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
			if _, _, insErr := b.store.InsertSocialMessage("", SocialMessage{
				Session:    j.incoming.Key(),
				Generation: j.generation,
				MessageID:  messageID,
				Role:       "assistant",
				Speaker:    "Bot",
				UserID:     j.incoming.SelfID,
				Content:    actualContent,
				HasImage:   hasImageAtt,
			}); insErr != nil {
				b.logger.Warn("社交回复写入上下文失败", "session", j.incoming.Key(), "error", insErr)
			}
		}
	}
	if _, err = b.store.db.Exec("UPDATE interaction_decisions SET status=$1,message_id=$2 WHERE id=$3", status, messageID, id); err != nil {
		b.logger.Error("社交发送回执写入失败", "error", err)
	}
}
