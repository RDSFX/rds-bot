package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Bot struct {
	cfg             Config
	store           *Store
	transport       Transport
	agent           *Agent
	Logs            *LogHub
	logger          *slog.Logger
	ctx             context.Context
	cancel          context.CancelFunc
	mu              sync.Mutex
	sessions        map[string]*session
	dailySocialLogs map[string][]string
	socialSlots     chan struct{}
	semaphore       chan struct{}
	pending         int
	stopped         bool
	workers         sync.WaitGroup
	notices         chan job
}
type session struct {
	key           string
	generation    int64
	epoch         int64
	preset        string
	queue         chan job
	cancel        context.CancelFunc
	running       bool
	busy          *job
	socialWaiting bool
}
type job struct {
	incoming    Incoming
	taskID      int64
	social      bool
	socialMsgID int64
	generation  int64
	epoch       int64
	feedback    string
	control     bool
}

func NewBot(cfg Config, store *Store, transport Transport, agent *Agent, logger *slog.Logger) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	var logs *LogHub
	if agent != nil {
		logs = agent.Logs
	}
	return &Bot{cfg: cfg, store: store, transport: transport, agent: agent, Logs: logs, logger: logger, sessions: make(map[string]*session), notices: make(chan job, 16), semaphore: make(chan struct{}, cfg.Limits.Concurrency)}
}

func (b *Bot) emitLog(ev LogEvent) {
	if b != nil && b.Logs != nil {
		b.Logs.Emit(ev)
	}
}
func (b *Bot) configSnapshot() Config {
	b.mu.Lock()
	cfg := b.cfg
	b.mu.Unlock()
	return cfg
}
func (b *Bot) Start(parent context.Context) {
	b.ctx, b.cancel = context.WithCancel(parent)
	b.socialSlots = make(chan struct{}, max(1, b.cfg.Limits.Concurrency))
	if b.cfg.Interaction.Enabled && b.cfg.Interaction.reviewPromptPath != "" && b.cfg.Interaction.memesPath != "" {
		b.workers.Add(1)
		go b.runNightlyReviewLoop()
	}
	b.workers.Add(1)
	go func() {
		defer b.workers.Done()
		for {
			select {
			case <-b.ctx.Done():
				return
			case j := <-b.notices:
				_, err := b.deliver(j, j.feedback, nil)
				b.record(err, j.taskID)
			}
		}
	}()
}
func (b *Bot) Stop() {
	b.mu.Lock()
	b.stopped = true
	if b.cancel != nil {
		b.cancel()
	}
	for _, s := range b.sessions {
		if s.cancel != nil {
			s.cancel()
		}
	}
	b.mu.Unlock()
	b.workers.Wait()
}

// Receive only records and schedules messages. It never waits for platform actions.
func (b *Bot) Receive(m Incoming) error {
	if b.ctx == nil {
		return fmt.Errorf("bot 尚未启动")
	}
	if m.Kind != "private" && m.Kind != "group" {
		return nil
	}
	if m.UserID == m.SelfID {
		return nil
	}
	if len(b.cfg.Access.Users) > 0 && !contains(b.cfg.Access.Users, m.UserID) {
		return nil
	}
	if m.Kind == "group" {
		if !contains(b.cfg.Access.Groups, m.ChatID) {
			return nil
		}

	} else if !b.cfg.Access.Private {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || b.ctx.Err() != nil {
		return context.Canceled
	}
	name, arg := command(m.Text)
	cmd := isCommand(name)
	socialEnabled := b.cfg.Interaction.Enabled && m.Kind == "group" && contains(b.cfg.Interaction.Groups, m.ChatID)
	if m.Kind == "group" && !m.Mention && !cmd {
		if m.ReplyID == "" {
			if !socialEnabled {
				return nil
			}
			return b.admitSocialLocked(m)
		}
		if socialEnabled {
			if peer, err := b.store.SocialKnownPeerReply(m.Key(), m.ReplyID); err == nil && peer {
				return b.admitSocialLocked(m)
			}
		}
	}
	generation, preset, err := b.store.Session(m.Key(), b.cfg.DefaultModelID)
	if err != nil {
		return err
	}
	id, accepted, err := b.store.Receive(m, generation)
	if err != nil || !accepted {
		return err
	}
	if m.Mention && !cmd && socialEnabled {
		b.recordDailySocialLocked(m)
	}
	s := b.sessions[m.Key()]
	if s == nil {
		if len(b.sessions) >= b.cfg.Limits.Sessions {
			return b.reject(id, m, "活跃会话达到上限")
		}
		s = &session{key: m.Key(), generation: generation, preset: preset, queue: make(chan job, b.cfg.Limits.Queue)}
		b.sessions[m.Key()] = s
		b.workers.Add(1)
		go b.runSession(s)
	}
	if m.Mention && !cmd {
		s.socialWaiting = false
	}
	j := job{incoming: m, taskID: id, generation: s.generation, epoch: s.epoch}
	admin := m.Kind == "private" || contains(b.cfg.Access.Admins, m.UserID)
	if (name == "/stop" || name == "/new" || name == "/meme" || name == "/provider" && arg != "") && !admin {
		j.feedback = "此操作需要配置管理员权限"
	}
	if len(m.Text) > b.cfg.Limits.InputBytes {
		j.feedback = "输入过长，请缩短后重试"
	}
	if j.feedback == "" && (name == "/stop" || name == "/new") {
		if err = b.applyControl(s, &j, name == "/new"); err != nil {
			return err
		}
	}
	if b.pending >= b.cfg.Limits.Pending && !j.control {
		return b.reject(id, m, "全局待处理任务达到上限")
	}
	select {
	case s.queue <- j:
		b.pending++
		return nil
	default:
		// The active worker sends one coalesced busy notice when it next runs.
		if err = b.store.Status(id, "rejected", fmt.Errorf("会话队列已满"), false); err != nil {
			return err
		}
		s.busy = &j
		return nil
	}
}
func (b *Bot) reject(id int64, m Incoming, reason string) error {
	select {
	case b.notices <- job{incoming: m, taskID: id, feedback: "当前繁忙，请稍后重试"}:
	default:
	}
	b.logger.Warn("消息被拒绝", "task", id, "reason", reason)
	return b.store.Status(id, "rejected", fmt.Errorf("%s", reason), false)
}
func (b *Bot) runSession(s *session) {
	defer b.workers.Done()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-b.ctx.Done():
			b.mu.Lock()
			b.drain(s)
			delete(b.sessions, s.key)
			b.mu.Unlock()
			return
		case j := <-s.queue:
			b.runJob(s, j)
			b.mu.Lock()
			b.pending--
			busy := s.busy
			s.busy = nil
			b.mu.Unlock()
			if busy != nil {
				b.send(s, *busy, "当前会话繁忙，部分消息已拒绝，请稍后重试", nil)
			}
		case <-timer.C:
			b.mu.Lock()
			if len(s.queue) == 0 && !s.running {
				delete(b.sessions, s.key)
				b.mu.Unlock()
				return
			}
			b.mu.Unlock()
			timer.Reset(30 * time.Second)
		}
	}
}
func (b *Bot) drain(s *session) {
	for {
		select {
		case pending := <-s.queue:
			b.pending--
			if pending.taskID > 0 {
				b.record(b.store.Status(pending.taskID, "cancelled", context.Canceled, false), pending.taskID)
			}
		default:
			s.busy = nil
			return
		}
	}
}

// triggered returns a quote only when it was needed to authorize a group reply.
func (b *Bot) triggered(ctx context.Context, m Incoming) (*QuotedMessage, bool, error) {
	name, _ := command(m.Text)
	cmd := isCommand(name)
	authorized := m.Kind == "private" || m.Mention || cmd
	if m.ReplyID == "" || cmd {
		return nil, authorized, nil
	}
	ownFromStore := false
	if m.Kind == "group" && !m.Mention {
		own, err := b.store.OwnReply(m)
		if err != nil {
			return nil, false, err
		}
		ownFromStore = own
	}
	quote, err := b.transport.Quote(ctx, m)
	if err != nil {
		return nil, false, err
	}
	if m.Kind == "group" && !m.Mention && !ownFromStore && !quote.IsBot {
		return &quote, false, nil
	}
	return &quote, authorized || ownFromStore || quote.IsBot, nil
}

func (b *Bot) resolveAudio(ctx context.Context, source string) (string, error) {
	if resolver, ok := b.transport.(interface {
		ResolveAudio(context.Context, string) (string, error)
	}); ok {
		return resolver.ResolveAudio(ctx, source)
	}
	return source, nil
}

func (b *Bot) prepareQuote(ctx context.Context, m Incoming, quote *QuotedMessage) (Incoming, error) {
	if m.ReplyID == "" {
		return m, nil
	}
	if quote == nil {
		value, err := b.transport.Quote(ctx, m)
		if err != nil {
			return m, err
		}
		quote = &value
	}
	if len(quote.Images)+len(m.Images) > 4 {
		return m, &UserError{Message: "当前消息与引用消息合计最多支持 4 张图片"}
	}
	hasSender := quote.UserID != "" || quote.Name != ""
	if hasSender || quote.Text != "" || quote.Audio != "" || len(quote.Images) > 0 {
		label := quote.Text
		if hasSender {
			label = "原发言者 " + senderIdentity(quote.Name, quote.UserID)
			if quote.Text != "" {
				label += "\n" + quote.Text
			}
		}
		if quote.Audio != "" {
			src, err := b.resolveAudio(ctx, quote.Audio)
			if err != nil {
				return m, &UserError{Message: "无法读取引用语音，请重新发送", Cause: err}
			}
			transcript, err := b.configSnapshot().transcribe(ctx, src)
			if err != nil {
				return m, &UserError{Message: "引用语音转写失败，请改发文字", Cause: err}
			}
			label += "\n[引用语音转写]\n" + transcript
		}
		if len(quote.Images) > 0 {
			label += fmt.Sprintf("\n[引用图片 %d 张，附在本轮图片列表开头]", len(quote.Images))
		}
		m.Text = "[引用内容]\n" + label + "\n[当前发言]\n" + m.Text
	}
	m.Images = append(append([]string(nil), quote.Images...), m.Images...)
	return m, nil
}
func (b *Bot) runJob(s *session, j job) {
	b.mu.Lock()
	if s.epoch != j.epoch || s.generation != j.generation {
		b.mu.Unlock()
		if j.taskID > 0 {
			b.record(b.store.Status(j.taskID, "cancelled", context.Canceled, false), j.taskID)
		}
		return
	}
	ctx, cancel := context.WithTimeout(b.ctx, time.Duration(b.cfg.Limits.TurnSeconds)*time.Second)
	s.running = true
	s.cancel = cancel
	preset := s.preset
	b.mu.Unlock()
	defer func() { cancel(); b.mu.Lock(); s.running = false; s.cancel = nil; b.mu.Unlock() }()
	if ctx.Err() != nil {
		if j.taskID > 0 {
			b.record(b.store.Status(j.taskID, "cancelled", ctx.Err(), false), j.taskID)
		}
		return
	}
	if j.social {
		b.runSocialJob(ctx, s, j, nil)
		return
	}
	quote, accepted, quoteErr := b.triggered(ctx, j.incoming)
	if quoteErr != nil {
		status := "failed"
		if ctx.Err() != nil {
			status = "cancelled"
		}
		b.record(b.store.Status(j.taskID, status, quoteErr, false), j.taskID)
		b.logger.Warn("引用消息归属查询失败", "task", j.taskID, "error", quoteErr)
		if ctx.Err() == nil {
			b.send(s, j, "无法读取引用消息或图片、语音，请重新发送或稍后再试", nil)
		}
		return
	}
	if !accepted {
		b.record(b.store.Status(j.taskID, "ignored", nil, false), j.taskID)
		if j.incoming.Kind == "group" && !j.incoming.Mention && ctx.Err() == nil {
			b.handleFallbackSocial(ctx, s, j, quote)
		}
		return
	}

	if j.feedback != "" {
		var cause error
		if !j.control {
			cause = fmt.Errorf("%s", j.feedback)
		}
		b.record(b.store.Status(j.taskID, feedbackStatus(j.control), cause, false), j.taskID)
		b.send(s, j, j.feedback, nil)
		return
	}
	name, arg := command(j.incoming.Text)
	if name == "/stop" || name == "/new" {
		b.mu.Lock()
		err := b.applyControl(s, &j, name == "/new")
		b.mu.Unlock()
		if err != nil {
			b.emitLog(LogEvent{Source: "command", Level: "error", Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 " + name + " 失败", Detail: err.Error(), Meta: map[string]any{"user": j.incoming.Name}})
			b.record(b.store.Status(j.taskID, "failed", err, false), j.taskID)
			return
		}
		b.emitLog(LogEvent{Source: "command", Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 " + name, Detail: j.feedback, Meta: map[string]any{"user": j.incoming.Name}})
		b.record(b.store.Status(j.taskID, "completed", nil, false), j.taskID)
		b.send(s, j, j.feedback, nil)
		return
	}
	if name == "/help" {
		text := helpText()
		b.emitLog(LogEvent{Source: "command", Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 /help", Detail: text, Meta: map[string]any{"user": j.incoming.Name}})
		b.record(b.store.Status(j.taskID, "completed", nil, false), j.taskID)
		b.send(s, j, text, nil)
		return
	}
	if name == "/meme" {
		text, err := b.memeCommand(arg)
		level := "info"
		if err != nil {
			level = "error"
			b.logger.Warn("梗库指令失败", "error", err)
			text = "梗库操作失败，请检查配置和运行日志"
		}
		b.emitLog(LogEvent{Source: "command", Level: level, Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 /meme " + arg, Detail: text, Meta: map[string]any{"user": j.incoming.Name}})
		b.record(b.store.Status(j.taskID, "completed", nil, false), j.taskID)
		b.send(s, j, text, nil)
		return
	}
	if name == "/provider" {
		text, changed, err := b.providerCommand(ctx, s, preset, arg)
		level := "info"
		if err != nil {
			level = "error"
			b.logger.Warn("供应商指令失败", "error", err)
			text = "供应商操作失败，请检查配置和运行日志"
		}
		b.emitLog(LogEvent{Source: "command", Level: level, Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 /provider " + arg, Detail: text, Meta: map[string]any{"user": j.incoming.Name, "changed": changed}})
		if changed {
			b.mu.Lock()
			preset = s.preset
			b.mu.Unlock()
		}
		b.record(b.store.Status(j.taskID, "completed", nil, false), j.taskID)
		b.send(s, j, text, nil)
		return
	}

	if preset == "" {
		b.record(b.store.Status(j.taskID, "failed", fmt.Errorf("尚未获取可用模型"), false), j.taskID)
		b.send(s, j, "当前没有已缓存的模型，请先发送 /provider refresh，再用 /provider <ID> 选择模型", nil)
		return
	}
	b.mu.Lock()
	p, ok := b.cfg.Presets[preset]
	b.mu.Unlock()
	if !ok {
		b.record(b.store.Status(j.taskID, "failed", fmt.Errorf("模型 ID %s 已从配置移除，请使用 /provider refresh 更新目录", preset), false), j.taskID)
		b.send(s, j, "当前模型已从列表移除，请使用 /provider refresh 刷新", nil)
		return
	}
	select {
	case b.semaphore <- struct{}{}:
		defer func() { <-b.semaphore }()
	case <-ctx.Done():
		b.record(b.store.Status(j.taskID, "cancelled", ctx.Err(), false), j.taskID)
		return
	}
	if err := b.store.Start(j.taskID, preset, p); err != nil {
		b.record(err, j.taskID)
		return
	}
	if ctx.Err() != nil {
		b.record(b.store.Status(j.taskID, "cancelled", ctx.Err(), false), j.taskID)
		return
	}
	incoming, err := b.prepareQuote(ctx, j.incoming, quote)
	if err != nil {
		err = fmt.Errorf("读取引用消息: %w", err)
	}
	if err == nil && len(incoming.Images) > 0 {
		if resolver, ok := b.transport.(ImageResolver); ok {
			incoming.Images, err = resolver.ResolveImages(ctx, incoming.Images)
			if err != nil {
				err = fmt.Errorf("获取消息图片: %w", err)
			}
		}
	}
	var text string
	task := &toolTask{}
	ctx = context.WithValue(ctx, taskKey{}, task)
	defer func() {
		if task.dir != "" {
			b.record(os.RemoveAll(task.dir), j.taskID)
		}
	}()
	var attachments []Attachment
	var usable bool
	if err == nil {
		if incoming.Audio != "" {
			incoming.Audio, err = b.resolveAudio(ctx, incoming.Audio)
			if err != nil {
				err = &UserError{Message: "无法读取语音", Cause: err}
			}
		}
		if err == nil {
			b.emitLog(LogEvent{Source: "task", Session: j.incoming.Key(), TaskID: j.taskID, Title: "开始任务", Detail: incoming.Text, Meta: map[string]any{"user": incoming.Name, "model": p.Provider + "/" + p.Model}})
			text, attachments, usable, err = b.agent.Run(ctx, j.taskID, incoming, j.generation, p)
		}
	} else if ctx.Err() == nil {
		var userError *UserError
		if !errors.As(err, &userError) {
			err = &UserError{Message: "无法读取引用消息或图片、语音，请重新发送或稍后再试", Cause: err}
		}
	}
	if err != nil {
		status := "failed"
		if errors.Is(err, context.Canceled) {
			status = "cancelled"
		}
		b.emitLog(LogEvent{Source: "task", Level: "error", Session: j.incoming.Key(), TaskID: j.taskID, Title: "任务" + status, Detail: err.Error(), Meta: map[string]any{"model": p.Provider + "/" + p.Model}})
		b.record(b.store.Status(j.taskID, status, err, usable), j.taskID)
		b.logger.Warn("执行失败", "task", j.taskID, "preset", preset, "error", err)
		if !errors.Is(err, context.Canceled) {
			feedback := "执行失败，请检查运行日志后重试"
			var userError *UserError
			if errors.As(err, &userError) {
				feedback = userError.Message
			}
			b.send(s, j, feedback, nil)
		}
		return
	}
	b.mu.Lock()
	valid := s.epoch == j.epoch && s.generation == j.generation && ctx.Err() == nil
	if valid {
		err = b.store.Status(j.taskID, "completed", nil, usable)
	} else {
		err = b.store.Status(j.taskID, "cancelled", context.Canceled, usable)
	}
	b.mu.Unlock()
	if err != nil {
		b.record(err, j.taskID)
		return
	}
	if !valid {
		return
	}
	b.emitLog(LogEvent{Source: "task", Session: j.incoming.Key(), TaskID: j.taskID, Title: "任务完成", Detail: text, Meta: map[string]any{"model": p.Provider + "/" + p.Model, "attachments": len(attachments)}})
	chunkSize := b.cfg.Limits.ReplyChunkChars
	if chunkSize <= 0 {
		chunkSize = 500
	}
	chunks := splitText(CleanMarkdown(text), chunkSize)
	firstMsgID := ""
	for i, chunk := range chunks {
		if i > 0 {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-b.ctx.Done():
				return
			}
		}
		msgID, ok := b.sendWithID(s, j, chunk, nil)
		if !ok {
			return
		}
		if firstMsgID == "" && msgID != "" {
			firstMsgID = msgID
		}
	}
	for _, attachment := range attachments {
		msgID, ok := b.sendWithID(s, j, "", &attachment)
		if !ok {
			return
		}
		if firstMsgID == "" && msgID != "" {
			firstMsgID = msgID
		}
	}
	b.recordTaskReplyToSocial(j.incoming, j.generation, text, attachments, firstMsgID)
}
func splitText(text string, size int) []string {
	runes := []rune(strings.TrimSpace(text))
	var result []string
	for len(runes) > 0 {
		n := min(size, len(runes))
		if n < len(runes) {
			half := n / 2
			splitAt := 0
			// Prefer paragraph or line breaks in the latter half of the chunk.
			for i := n - 1; i >= half; i-- {
				if runes[i] == '\n' {
					if i > 0 && runes[i-1] == '\n' {
						splitAt = i + 1
						break
					}
					if splitAt == 0 {
						splitAt = i + 1
					}
				}
			}
			if splitAt > 0 {
				n = splitAt
			} else {
				// Keep links intact when they fit in a single message.
				for i := n - 1; i > 0; i-- {
					if runes[i] == ' ' || runes[i] == '\n' {
						break
					}
					if runes[i] == 'h' && strings.HasPrefix(string(runes[i:min(i+8, len(runes))]), "http") {
						n = i
						break
					}
				}
			}
		}
		chunk := strings.TrimSpace(string(runes[:n]))
		if chunk != "" {
			result = append(result, chunk)
		}
		runes = runes[n:]
	}
	return result
}
func (b *Bot) send(s *session, j job, text string, a *Attachment) bool {
	_, ok := b.sendWithID(s, j, text, a)
	return ok
}
func (b *Bot) sendWithID(s *session, j job, text string, a *Attachment) (string, bool) {
	b.mu.Lock()
	valid := s.generation == j.generation && s.epoch == j.epoch && !b.stopped
	b.mu.Unlock()
	if !valid {
		return "", false
	}
	messageID, err := b.deliver(j, text, a)
	b.record(err, j.taskID)
	return messageID, err == nil
}
func (b *Bot) deliver(j job, text string, a *Attachment) (string, error) {
	id, err := b.store.Delivery(j.taskID, text, a)
	if err != nil {
		return "", err
	}
	if err = b.store.DeliveryStatus(id, "sending", "", nil); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(b.ctx, 15*time.Second)
	defer cancel()
	messageID, sendErr := b.transport.Send(ctx, j.incoming, text, a)
	status := "sent"
	if sendErr != nil {
		status = "unknown"
		var deliveryErr *DeliveryError
		if errors.As(sendErr, &deliveryErr) && !deliveryErr.Unknown {
			status = "failed"
		}
	}
	if err = b.store.DeliveryStatus(id, status, messageID, sendErr); err != nil {
		return messageID, err
	}
	return messageID, sendErr
}
func (b *Bot) record(err error, task int64) {
	if err != nil {
		b.logger.Error("任务状态或发送操作失败", "task", task, "error", err)
	}
}

func feedbackStatus(control bool) string {
	if control {
		return "completed"
	}
	return "rejected"
}

// applyControl runs under b.mu so later admissions see the new generation and epoch.
func (b *Bot) applyControl(s *session, j *job, reset bool) error {
	if reset {
		generation, err := b.store.Reset(s.key)
		if err != nil {
			return err
		}
		s.generation = generation
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.socialWaiting = false
	s.epoch++
	b.drain(s)
	j.generation = s.generation
	j.epoch = s.epoch
	j.control = true
	j.feedback = "已停止当前任务并清理等待消息"
	if reset {
		j.feedback = "已开始新会话，保留当前模型选择"
	}
	return nil
}

func (b *Bot) providerCommand(ctx context.Context, s *session, current, arg string) (string, bool, error) {
	if arg == "refresh" {
		cfg := b.configSnapshot()
		names, err := cfg.ProviderNames()
		if err != nil {
			return "", false, err
		}
		total := 0
		var failures []string
		for _, name := range names {
			refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, refreshErr := cfg.RefreshProvider(refreshCtx, name, b.agent.HTTP)
			cancel()
			if refreshErr != nil {
				failures = append(failures, name+": "+refreshErr.Error())
				continue
			}
			models, presets, loadErr := cfg.LoadCachedProvider(name)
			if loadErr != nil {
				failures = append(failures, name+": "+loadErr.Error())
				continue
			}
			b.mu.Lock()
			for id, m := range b.cfg.Models {
				if m.Provider == name {
					delete(b.cfg.Models, id)
					delete(b.cfg.Presets, id)
				}
			}
			for id, m := range models {
				b.cfg.Models[id] = m
				b.cfg.Presets[id] = presets[id]
			}
			b.mu.Unlock()
			total += len(models)
		}
		b.mu.Lock()
		b.cfg.DefaultModelID = chooseDefaultModel(b.cfg.Models, b.cfg.Default.Chat)
		if _, available := b.cfg.Presets[s.preset]; !available && b.cfg.DefaultModelID != "" {
			if err = b.store.SetPreset(s.key, b.cfg.DefaultModelID); err == nil {
				s.preset = b.cfg.DefaultModelID
			}
		}
		chosen := s.preset
		if b.cfg.Directory != "" {
			if writeErr := writeListedModelsYAML(filepath.Join(b.cfg.Directory, "listed_models.yaml"), b.cfg.Models); writeErr != nil {
				failures = append(failures, "listed_models.yaml: "+writeErr.Error())
			}
		}
		b.mu.Unlock()
		summary := fmt.Sprintf("已缓存 %d 个模型。", total)
		if chosen != "" {
			summary += fmt.Sprintf("\n当前可用模型：%s。", chosen)
		}
		if len(failures) > 0 {
			summary += "\n刷新失败：" + strings.Join(failures, "；")
		}
		return summary, false, nil
	}
	if arg != "" {
		b.mu.Lock()
		targetID := arg
		p, ok := b.cfg.Presets[targetID]
		if !ok {
			if idx, convErr := strconv.Atoi(arg); convErr == nil && idx >= 1 {
				displayed, dispErr := displayModelsFromConfig(b.cfg)
				if dispErr != nil {
					b.mu.Unlock()
					return "", false, dispErr
				}
				if idx <= len(displayed) {
					targetID = displayed[idx-1].ID
					p, ok = b.cfg.Presets[targetID]
				}
			}
		}
		if !ok {
			b.mu.Unlock()
			return "未知模型 ID：" + arg + "。请发送 /provider 查看列表。", false, nil
		}
		if err := b.store.SetPreset(s.key, targetID); err != nil {
			b.mu.Unlock()
			return "", false, err
		}
		s.preset = targetID
		b.mu.Unlock()
		return fmt.Sprintf("已切换到 %s（%s）", targetID, p.Provider+"/"+p.Model), true, nil
	}
	b.mu.Lock()
	selected := s.preset
	selectedPreset, hasSelected := b.cfg.Presets[selected]
	displayed, dispErr := displayModelsFromConfig(b.cfg)
	b.mu.Unlock()
	if dispErr != nil {
		return "", false, dispErr
	}
	if len(displayed) == 0 {
		return "暂无模型缓存。请发送 /provider refresh 获取模型列表。", false, nil
	}
	currentLine := "当前模型 ID：" + selected
	if hasSelected {
		currentLine = fmt.Sprintf("当前模型：%s/%s（%s）", selectedPreset.Provider, selectedPreset.Model, selected)
	}
	lines := []string{currentLine, "可用模型："}
	lastProvider := ""
	for i, model := range displayed {
		if model.Provider != lastProvider {
			lines = append(lines, fmt.Sprintf("[%s]", model.Provider))
			lastProvider = model.Provider
		}
		marker := " "
		if model.ID == selected {
			marker = "*"
		}
		lines = append(lines, fmt.Sprintf("%s %d  %s", marker, i+1, model.Name))
	}
	lines = append(lines, "使用 /provider <ID> 切换。使用 /provider refresh 更新缓存。")
	return strings.Join(lines, "\n"), false, nil
}

func helpText() string {
	return strings.Join([]string{
		"可用指令：",
		"/help — 查看指令说明",
		"/provider — 查看可选模型列表与当前模型",
		"/provider <序号|ID> — 切换当前会话模型（需管理员）",
		"/provider refresh — 刷新模型缓存并同步 listed_models.yaml（需管理员）",
		"/stop — 停止当前会话正在执行的任务（需管理员）",
		"/new — 开启新会话并重置当前群社交上下文（需管理员）",
		"/meme list — 查看当前社交梗库（需管理员）",
		"/meme del <关键词> — 删除指定社交梗条目（需管理员）",
	}, "\n")
}

func isCommand(name string) bool {
	return name == "/help" || name == "/provider" || name == "/stop" || name == "/new" || name == "/meme"
}

func providerDisplayModels(all map[string]ModelInfo) []ModelInfo {
	byProvider := make(map[string][]ModelInfo)
	for _, m := range all {
		byProvider[m.Provider] = append(byProvider[m.Provider], m)
	}
	providers := make([]string, 0, len(byProvider))
	for p := range byProvider {
		providers = append(providers, p)
	}
	sort.Strings(providers)

	var result []ModelInfo
	for _, provider := range providers {
		models := byProvider[provider]
		sort.Slice(models, func(i, j int) bool {
			return models[i].Name > models[j].Name
		})
		picked := filterProviderModels(provider, models)
		if len(picked) > 6 {
			picked = picked[:6]
		}
		result = append(result, picked...)
	}
	return result
}

func filterProviderModels(provider string, sortedDesc []ModelInfo) []ModelInfo {
	if kw := lastSegment(provider, "-"); kw != "" {
		if matched := matchModels(sortedDesc, kw); len(matched) > 0 {
			return matched
		}
	}
	if kw := lastSegment(provider, "_"); kw != "" {
		if matched := matchModels(sortedDesc, kw); len(matched) > 0 {
			return matched
		}
	}
	return sortedDesc
}

func lastSegment(s, sep string) string {
	i := strings.LastIndex(s, sep)
	if i < 0 || i+1 >= len(s) {
		return ""
	}
	return s[i+1:]
}

func matchModels(models []ModelInfo, keyword string) []ModelInfo {
	kw := strings.ToLower(keyword)
	var matched []ModelInfo
	for _, m := range models {
		if strings.Contains(strings.ToLower(m.Name), kw) {
			matched = append(matched, m)
		}
	}
	return matched
}
