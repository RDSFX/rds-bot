package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// All mutable room state is protected by Bot.mu. One worker owns inference
// and delivery for a room. Receive only updates the window and wakes it.
type socialRoom struct {
	key        string
	address    Incoming
	lines      []socialLine
	sequence   int
	revision   int
	first, due time.Time
	waiting    bool
	wake       chan struct{}
	cancel     context.CancelFunc
	sent       []time.Time
}

func (r *socialRoom) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}
func (r *socialRoom) interrupt() {
	r.revision++
	r.first = time.Time{}
	r.waiting = false
	for i := range r.lines {
		r.lines[i].New = false
	}
	if r.cancel != nil {
		r.cancel()
	}
	r.signal()
}
func (r *socialRoom) prune(now time.Time, v InteractionConfig) {
	for len(r.lines) > 0 && now.Sub(r.lines[0].at) >= time.Duration(v.Seconds)*time.Second {
		r.lines = r.lines[1:]
	}
	for len(r.sent) > 0 && now.Sub(r.sent[0]) >= time.Minute {
		r.sent = r.sent[1:]
	}
}

// A reply to a peer already in the window needs no platform lookup.
func (b *Bot) knownPeerReplyLocked(m Incoming) bool {
	if r := b.social[m.Key()]; r != nil {
		r.prune(time.Now(), b.cfg.Interaction)
		for _, l := range r.lines {
			if l.id == m.ReplyID {
				return !l.Self
			}
		}
	}
	return false
}
func (b *Bot) observeLocked(m Incoming, ambient, self bool) {
	v := b.cfg.Interaction
	if b.stopped || !v.Enabled || m.Kind != "group" || !contains(v.Groups, m.ChatID) {
		return
	}
	text := strings.TrimSpace(m.Text)
	if len(m.Images) > 0 {
		text += " [图片]"
	}
	if m.Audio != "" {
		text += " [语音]"
	}
	if ambient && (text == "" || strings.HasPrefix(text, "/")) {
		return
	}
	key := m.Key()
	r := b.social[key]
	if r == nil {
		r = &socialRoom{key: key, address: Incoming{Kind: "group", ChatID: m.ChatID, SelfID: m.SelfID}, wake: make(chan struct{}, 1)}
		b.social[key] = r
		b.workers.Add(1)
		go b.socialWorker(r)
	}
	now := time.Now()
	r.prune(now, v)
	reply := 0
	for _, l := range r.lines {
		if m.ID != "" && l.id == m.ID {
			return
		}
		if m.ReplyID != "" && l.id == m.ReplyID {
			reply = l.Number
		}
	}
	if !ambient {
		r.interrupt()
	}
	if !self {
		b.recordDailySocialLocked(m)
	}
	r.sequence++
	r.revision++
	name := strings.TrimSpace(m.Name)
	if name == "" {
		name = "群友"
	}
	var imgs []string
	if !self && len(m.Images) > 0 {
		imgs = append([]string(nil), m.Images...)
	}
	r.lines = append(r.lines, socialLine{Number: r.sequence, Time: now.Format("15:04:05"), Speaker: strings.Clone(clip(name, 80)), Text: strings.Clone(clip(text, 1000)), Self: self, Mention: m.Mention, Reply: reply, New: ambient, id: m.ID, at: now, images: imgs})
	if len(r.lines) > v.Window {
		r.lines = r.lines[len(r.lines)-v.Window:]
	}
	if ambient {
		if r.first.IsZero() {
			r.first = now
		}
		delay := time.Duration(v.Debounce) * time.Millisecond
		if r.waiting {
			delay /= 2
		}
		r.due = now.Add(delay)
		if last := r.first.Add(time.Duration(v.MaxWait) * time.Millisecond); last.Before(r.due) {
			r.due = last
		}
	}
	r.signal()
}

func (b *Bot) socialWorker(r *socialRoom) {
	defer b.workers.Done()
	v := b.cfg.Interaction
	for {
		b.mu.Lock()
		if b.stopped || b.ctx.Err() != nil || b.social[r.key] != r {
			b.mu.Unlock()
			return
		}
		now := time.Now()
		r.prune(now, v)
		if len(r.lines) == 0 {
			r.first = time.Time{}
			r.waiting = false
		}
		if len(r.lines) == 0 && len(r.sent) == 0 {
			delete(b.social, r.key)
			b.mu.Unlock()
			return
		}
		due := now.Add(time.Duration(v.Seconds) * time.Second)
		if len(r.lines) > 0 {
			due = r.lines[len(r.lines)-1].at.Add(time.Duration(v.Seconds) * time.Second)
		} else {
			due = r.sent[0].Add(time.Minute)
		}
		if !r.first.IsZero() && len(r.lines) > 0 {
			due = r.due
		}
		if due.After(now) {
			b.mu.Unlock()
			timer := time.NewTimer(time.Until(due))
			select {
			case <-b.ctx.Done():
				timer.Stop()
				return
			case <-r.wake:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		r.first = time.Time{}
		batch := socialBatch{Lines: append([]socialLine(nil), r.lines...), Waiting: r.waiting}
		for i := range r.lines {
			r.lines[i].New = false
		}
		r.waiting = false
		version := r.revision
		p := v.preset
		if p.Model == "" {
			p = b.cfg.Presets[b.cfg.DefaultModelID]
		}
		ctx, cancel := context.WithCancel(b.ctx)
		r.cancel = cancel
		b.mu.Unlock()

		select {
		case b.socialSlots <- struct{}{}:
		case <-ctx.Done():
			cancel()
			continue
		}
		started := time.Now()
		b.mu.Lock()
		stale := r.revision != version || time.Since(batch.Lines[len(batch.Lines)-1].at) >= time.Duration(v.Seconds)*time.Second
		b.mu.Unlock()
		if !stale && ctx.Err() == nil {
			b.enrichSocialImages(ctx, r, p, &batch)
			b.mu.Lock()
			stale = r.revision != version || time.Since(batch.Lines[len(batch.Lines)-1].at) >= time.Duration(v.Seconds)*time.Second
			b.mu.Unlock()
		}
		call, stop := context.WithTimeout(ctx, time.Duration(v.Timeout)*time.Second)
		d, status := socialDecision{}, "superseded"
		if !stale && call.Err() == nil {
			var hooks socialHooks
			var httpClient *http.Client
			if b.agent != nil {
				httpClient = b.agent.HTTP
			}
			hooks.moegirl = func(mctx context.Context, query string) (string, error) {
				res, err := searchMoegirl(mctx, httpClient, "", query)
				if err != nil {
					b.emitLog(LogEvent{
						Source:  "social",
						Level:   "warn",
						Session: r.key,
						Title:   "萌娘百科查询失败",
						Detail:  err.Error(),
						Meta:    map[string]any{"query": query},
					})
					return "", err
				}
				b.emitLog(LogEvent{
					Source:  "social",
					Session: r.key,
					Title:   "萌娘百科查询",
					Detail:  clip(res, 200),
					Meta:    map[string]any{"query": query},
				})
				return res, nil
			}
			if b.cfg.Tools.WebProvider != "" {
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
						Session: r.key,
						Title:   fmt.Sprintf("社交自学习录入梗库 (+%d / ~%d)", added, updated),
						Detail:  fmt.Sprintf("%s — %s", op.Keyword, op.Meaning),
						Meta:    map[string]any{"keyword": op.Keyword},
					})
					return fmt.Sprintf("已录入梗库: %s（新增 %d / 更新 %d）", op.Keyword, added, updated), nil
				}
			}
			d, status = v.decideWithHooks(call, b.agent.Model, p, batch, hooks)
		}
		if call.Err() != nil {
			status = "cancelled"
			if ctx.Err() == nil {
				status = "timeout"
			}
		}
		stop()
		<-b.socialSlots
		elapsed := time.Since(started).Milliseconds()
		b.finishSocial(ctx, r, version, p, batch, d, status, elapsed)
		cancel()
		b.mu.Lock()
		r.cancel = nil
		b.mu.Unlock()
	}
}

func (b *Bot) finishSocial(ctx context.Context, r *socialRoom, version int, p Preset, batch socialBatch, d socialDecision, status string, elapsed int64) {
	v := b.cfg.Interaction
	target := ""
	for _, l := range batch.Lines {
		if l.Number == d.Target {
			target = l.id
		}
	}
	b.mu.Lock()
	now := time.Now()
	r.prune(now, v)
	s := b.sessions[r.key]
	switch {
	case ctx.Err() != nil || b.social[r.key] != r:
		status = "cancelled"
	case version != r.revision || len(r.lines) == 0:
		status = "superseded"
	case status != "ok":
	case s != nil && (s.running || len(s.queue) > 0):
		status = "busy"
	case d.Action == "wait":
		r.waiting = true
	case d.Action == "say":
		switch {
		case len(r.sent) >= v.Rate:
			status = "limited"
		case v.Shadow:
			r.sent = append(r.sent, now)
			status = "shadow"
		default:
			status = "sending"
		}
	}
	b.mu.Unlock()
	var id int64
	err := b.store.db.QueryRow(`INSERT INTO interaction_decisions(session,provider,model,shadow,action,target_id,candidate,elapsed_ms,status) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`, r.key, p.Provider, p.Model, v.Shadow, d.Action, target, d.Text, elapsed, status).Scan(&id)
	level := "info"
	if status == "timeout" || status == "model_error" || status == "invalid" || status == "oversize" {
		level = "error"
	}
	detail := d.Text
	if d.errDetail != "" {
		detail = d.errDetail
	}
	if level == "error" {
		b.logger.Warn("社交决策异常", "session", r.key, "status", status, "model", p.Provider+"/"+p.Model, "detail", detail)
	}
	b.emitLog(LogEvent{
		Source:  "social",
		Level:   level,
		Session: r.key,
		Title:   fmt.Sprintf("社交决策 %s [%s]", d.Action, status),
		Detail:  detail,
		Meta:    map[string]any{"model": p.Provider + "/" + p.Model, "elapsed_ms": elapsed, "shadow": v.Shadow, "target": target},
	})
	if err != nil {
		b.logger.Error("旁听决策写入失败", "error", err)
		return
	}
	if status != "sending" {
		return
	}
	b.mu.Lock()
	valid := ctx.Err() == nil && r.revision == version && b.social[r.key] == r
	b.mu.Unlock()
	messageID := ""
	status = "cancelled"
	if valid {
		send, cancel := context.WithTimeout(ctx, 15*time.Second)
		messageID, err = b.transport.Send(send, r.address, d.Text, nil)
		cancel()
		status = "unknown"
		if err == nil {
			status = "sent"
			b.mu.Lock()
			if b.social[r.key] == r {
				r.sent = append(r.sent, time.Now())
				m := r.address
				m.ID = messageID
				m.Name = "Bot"
				m.Text = d.Text
				b.observeLocked(m, false, true)
			}
			b.mu.Unlock()
		}
	}
	if _, err = b.store.db.Exec("UPDATE interaction_decisions SET status=$1,message_id=$2 WHERE id=$3", status, messageID, id); err != nil {
		b.logger.Error("社交发送回执写入失败", "error", err)
	}
}

func (b *Bot) enrichSocialImages(ctx context.Context, r *socialRoom, p Preset, batch *socialBatch) {
	if b.agent == nil || b.agent.Model == nil {
		return
	}
	type lineImages struct {
		idx    int
		images []string
	}
	var targets []lineImages
	total := 0
	for i := range batch.Lines {
		l := &batch.Lines[i]
		if !l.New || l.Self || len(l.images) == 0 {
			continue
		}
		take := l.images
		if total+len(take) > 4 {
			take = take[:4-total]
		}
		if len(take) == 0 {
			break
		}
		targets = append(targets, lineImages{idx: i, images: take})
		total += len(take)
		if total >= 4 {
			break
		}
	}
	if len(targets) == 0 {
		return
	}

	resolve := func(imgs []string) ([]string, error) {
		if resolver, ok := b.transport.(ImageResolver); ok {
			var err error
			imgs, err = resolver.ResolveImages(ctx, imgs)
			if err != nil {
				return nil, err
			}
		}
		m, err := b.agent.prepareImages(ctx, Incoming{Images: imgs})
		if err != nil {
			return nil, err
		}
		return m.Images, nil
	}

	if !b.configSnapshot().UsesImageInterpreter(p) {
		for _, t := range targets {
			resolved, err := resolve(t.images)
			if err != nil {
				b.logger.Warn("社交图片解析失败", "session", r.key, "error", err)
				b.emitLog(LogEvent{Source: "social", Level: "warn", Session: r.key, Title: "社交图片解析失败", Detail: err.Error()})
				continue
			}
			batch.batchImages = append(batch.batchImages, resolved...)
		}
		if len(batch.batchImages) > 0 {
			mimes, totalBytes := describeImagesForLog(batch.batchImages)
			b.emitLog(LogEvent{
				Source:  "social",
				Session: r.key,
				Title:   "触发社交图片直传",
				Meta: map[string]any{
					"model":  p.Provider + "/" + p.Model,
					"images": len(batch.batchImages),
					"mimes":  mimes,
					"bytes":  totalBytes,
				},
			})
		}
		return
	}

	if !b.cfg.Default.Vision.Enabled() {
		b.emitLog(LogEvent{Source: "social", Level: "warn", Session: r.key, Title: "跳过社交识图（未配置 vision 渠道）", Meta: map[string]any{"images": total}})
		return
	}
	vcfg, ok := b.cfg.ChatProviders[b.cfg.Default.Vision.Provider]
	if !ok || strings.TrimSpace(b.cfg.Default.Vision.Model) == "" {
		return
	}
	vp := presetFor(vcfg, ModelInfo{
		Provider: b.cfg.Default.Vision.Provider,
		Name:     b.cfg.Default.Vision.Model,
		ID:       stableModelID(b.cfg.Default.Vision.Provider, b.cfg.Default.Vision.Model),
	})

	for _, t := range targets {
		if ctx.Err() != nil {
			return
		}
		resolved, err := resolve(t.images)
		if err != nil {
			b.logger.Warn("社交图片解析失败", "session", r.key, "error", err)
			b.emitLog(LogEvent{Source: "social", Level: "warn", Session: r.key, Title: "社交识图解析失败", Detail: err.Error()})
			continue
		}
		mimes, totalBytes := describeImagesForLog(resolved)
		b.emitLog(LogEvent{
			Source:  "social",
			Session: r.key,
			Title:   "触发社交识图",
			Meta: map[string]any{
				"model":  vp.Provider + "/" + vp.Model,
				"images": len(resolved),
				"mimes":  mimes,
				"bytes":  totalBytes,
			},
		})
		const socialVisionPrompt = "请用1~2句简短中文描述图片内容（优先点出具体角色/IP/表情包名称、人物、地点或事件梗，以及画面文字与笑点；不确定身份时描述关键外观特征），不超过80字。"
		started := time.Now()
		visionCtx, cancel := context.WithTimeout(ctx, b.configSnapshot().visionTimeout())
		desc, hit, err := cachedVisionComplete(visionCtx, b.store, b.agent.Model, vp, "", socialVisionPrompt, resolved)
		cancel()
		elapsed := time.Since(started)
		if err != nil {
			b.logger.Warn("社交识图模型失败", "session", r.key, "error", err)
			b.emitLog(LogEvent{
				Source:  "social",
				Level:   "warn",
				Session: r.key,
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
			continue
		}
		desc = clip(desc, 300)
		b.emitLog(LogEvent{
			Source:  "social",
			Session: r.key,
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

		lineID := batch.Lines[t.idx].id
		updatedText := strings.Replace(batch.Lines[t.idx].Text, " [图片]", " [图片内容: "+desc+"]", 1)
		if updatedText == batch.Lines[t.idx].Text {
			updatedText = strings.TrimSpace(updatedText + " [图片内容: " + desc + "]")
		}
		batch.Lines[t.idx].Text = clip(updatedText, 1000)

		b.mu.Lock()
		for j := range r.lines {
			if r.lines[j].id == lineID && lineID != "" {
				r.lines[j].Text = batch.Lines[t.idx].Text
				r.lines[j].images = nil
				break
			}
		}
		b.mu.Unlock()
	}
}
