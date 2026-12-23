package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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
	dailySocialLogs map[dailyLogKey][]string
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
	agentPresets  map[string]string
	queue         chan job
	cancel        context.CancelFunc
	running       bool
	busy          *job
	socialWaiting bool
}

func (s *session) agentPreset(name string) string {
	if s == nil || s.agentPresets == nil {
		return ""
	}
	return s.agentPresets[name]
}
type job struct {
	incoming      Incoming
	taskID        int64
	social        bool
	route         string
	agentName     string
	ambientDirect bool
	socialMsgID   int64
	generation    int64
	epoch         int64
	feedback      string
	control       bool
}

func NewBot(cfg Config, store *Store, transport Transport, agent *Agent, logger *slog.Logger) *Bot {
	if logger == nil {
		logger = slog.Default()
	}
	var logs *LogHub
	if agent != nil {
		logs = agent.Logs
	}
	b := &Bot{
		cfg:       cfg,
		store:     store,
		transport: transport,
		agent:     agent,
		Logs:      logs,
		logger:    logger,
		sessions:  make(map[string]*session),
		notices:   make(chan job, 16),
		semaphore: make(chan struct{}, max(1, cfg.Limits.Concurrency)),
	}
	if agent != nil {
		agent.configFn = b.configSnapshot
		if len(agent.Registries) == 0 && len(cfg.Agents) > 0 {
			if regs, _, err := BuildAgentRegistries(cfg, CapabilityDeps{
				HTTP:   agent.HTTP,
				Config: b.configSnapshot,
				Log:    b.emitLog,
			}); err == nil {
				agent.Registries = regs
			} else {
				logger.Warn("初始化 Agent 能力注册表失败", "error", err)
			}
		}
	}
	return b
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
	if b.hasNightlyReviewAgent() {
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
	name, arg := command(m.Text)
	cmd := isCommand(name)
	cfgSnap := b.configSnapshot()

	var route string
	var routeAgent AgentSpec
	hasRouteAgent := false
	ambientDirect := false
	knownPeerReply := false

	if !cmd {
		if m.Kind == "private" {
			route = RoutePrivate
			routeAgent, hasRouteAgent = cfgSnap.ResolveAgentByRoute(route, m.ChatID)
			if !hasRouteAgent {
				if len(cfgSnap.Agents) > 0 {
					return nil
				}
				routeAgent = cfgSnap.DefaultDirectAgent()
			}
		} else if m.Mention {
			route = RouteMention
			routeAgent, hasRouteAgent = cfgSnap.ResolveAgentByRoute(route, m.ChatID)
			if !hasRouteAgent {
				if len(cfgSnap.Agents) > 0 {
					return nil
				}
				routeAgent = cfgSnap.DefaultDirectAgent()
			}
		} else {
			if m.ReplyID != "" && cfgSnap.HasAmbientDecision(m.ChatID) {
				if peer, err := b.store.KnownPeerReply(m.Key(), m.ReplyID); err == nil && peer {
					knownPeerReply = true
				}
			}
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped || b.ctx.Err() != nil {
		return context.Canceled
	}

	if !cmd {
		if m.Kind == "private" && routeAgent.Capabilities.DecisionMode {
			return b.admitDecisionLocked(m, route, routeAgent)
		}
		if m.Kind == "group" && m.Mention && routeAgent.Capabilities.DecisionMode {
			return b.admitDecisionLocked(m, route, routeAgent)
		}
		if m.Kind == "group" && !m.Mention {
			if m.ReplyID == "" || knownPeerReply {
				route = RouteAmbient
				amb, ok := cfgSnap.ResolveAgentByRoute(route, m.ChatID)
				if !ok {
					return nil
				}
				if amb.Capabilities.DecisionMode {
					return b.admitDecisionLocked(m, route, amb)
				}
				routeAgent = amb
				hasRouteAgent = true
				ambientDirect = true
			}
		}
	}

	generation, preset, err := b.store.Session(m.Key(), b.cfg.DefaultModelID)
	if err != nil {
		return err
	}
	id, accepted, err := b.store.ReceiveRouted(m, generation, route, routeAgent.Name)
	if err != nil || !accepted {
		return err
	}
	if m.Kind == "group" && m.Mention && !cmd {
		if amb, ok := cfgSnap.AmbientAgent(m.ChatID); ok {
			b.recordDailySocialLocked(amb, m)
		}
		if hasRouteAgent {
			b.recordDailySocialLocked(routeAgent, m)
		}
	}
	s := b.sessions[m.Key()]
	if s == nil {
		if len(b.sessions) >= b.cfg.Limits.Sessions {
			return b.reject(id, m, "活跃会话达到上限")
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
	if m.Mention && !cmd {
		s.socialWaiting = false
	}
	j := job{
		incoming:      m,
		taskID:        id,
		route:         route,
		agentName:     routeAgent.Name,
		ambientDirect: ambientDirect,
		generation:    s.generation,
		epoch:         s.epoch,
	}
	admin := m.Kind == "private" || contains(b.cfg.Access.Admins, m.UserID)
	if (name == "/stop" || name == "/new" || name == "/meme" || name == "/provider" && arg != "") && !admin {
		j.feedback = "此操作需要配置管理员权限"
	}
	if len(m.Text) > b.cfg.Limits.InputBytes {
		j.feedback = "输入过长，请缩短后重试"
	}
	if j.feedback == "" && (name == "/stop" || name == "/new") {
		if err = b.applyControl(s, &j, name == "/new"); err != nil {
			b.emitLog(LogEvent{Source: "command", Level: "error", Session: m.Key(), TaskID: id, Title: "执行指令 " + name + " 失败", Detail: err.Error(), Meta: map[string]any{"user": m.Name}})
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
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(30 * time.Second)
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
func (b *Bot) triggered(ctx context.Context, m Incoming, ambientDirect bool) (*QuotedMessage, bool, error) {
	name, _ := command(m.Text)
	cmd := isCommand(name)
	authorized := m.Kind == "private" || m.Mention || cmd || ambientDirect
	if m.ReplyID == "" || cmd {
		return nil, authorized, nil
	}
	if ambientDirect {
		return nil, true, nil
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
	cfg := b.configSnapshot()
	if j.social {
		spec, ok := cfg.AgentByName(j.agentName)
		if !ok {
			return
		}
		b.runDecisionJob(ctx, s, j, nil, spec)
		return
	}
	quote, accepted, quoteErr := b.triggered(ctx, j.incoming, j.ambientDirect)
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
	var spec AgentSpec
	hasSpec := false
	route := j.route
	if !accepted {
		if j.incoming.Kind == "group" && !j.incoming.Mention && ctx.Err() == nil {
			if amb, ok := cfg.ResolveAgentByRoute(RouteAmbient, j.incoming.ChatID); ok {
				route = RouteAmbient
				if amb.Capabilities.DecisionMode {
					b.record(b.store.Status(j.taskID, "ignored", nil, false), j.taskID)
					b.handleFallbackDecision(ctx, s, j, quote, route, amb)
					return
				}
				spec = amb
				hasSpec = true
				accepted = true
			}
		}
		if !accepted {
			b.record(b.store.Status(j.taskID, "ignored", nil, false), j.taskID)
			return
		}
	}

	name, arg := command(j.incoming.Text)
	if j.feedback != "" {
		var cause error
		if !j.control {
			cause = fmt.Errorf("%s", j.feedback)
		} else {
			b.emitLog(LogEvent{Source: "command", Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 " + name, Detail: j.feedback, Meta: map[string]any{"user": j.incoming.Name}})
		}
		b.record(b.store.Status(j.taskID, feedbackStatus(j.control), cause, false), j.taskID)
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
		text, err := b.memeCommand(j.incoming.Kind, j.incoming.ChatID, arg)
		level := "info"
		if err != nil {
			level = "error"
			b.logger.Warn("梗库指令失败", "error", err)
			text = "梗库操作失败，请检查配置和运行日志"
		}
		b.emitLog(LogEvent{Source: "command", Level: level, Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 /meme " + arg, Detail: text, Meta: map[string]any{"user": j.incoming.Name}})
		b.record(b.store.Status(j.taskID, "completed", nil, false), j.taskID)
		b.sendTextChunked(s, j, text, cfg.Limits.ReplyChunkChars)
		return
	}
	if name == "/provider" {
		text, changed, err := b.providerCommand(ctx, s, j.incoming, preset, arg)
		level := "info"
		if err != nil {
			level = "error"
			b.logger.Warn("供应商指令失败", "error", err)
			text = "供应商操作失败，请检查配置和运行日志"
		}
		b.emitLog(LogEvent{Source: "command", Level: level, Session: j.incoming.Key(), TaskID: j.taskID, Title: "执行指令 /provider " + arg, Detail: text, Meta: map[string]any{"user": j.incoming.Name, "changed": changed}})
		b.record(b.store.Status(j.taskID, "completed", nil, false), j.taskID)
		b.sendTextChunked(s, j, text, cfg.Limits.ReplyChunkChars)
		return
	}

	// Resolve route & AgentSpec for this message (direct or decision-mode mention reply).
	if route == "" {
		if j.incoming.Kind == "private" {
			route = RoutePrivate
		} else {
			route = RouteMention
		}
	}
	if !hasSpec {
		if j.agentName != "" {
			spec, hasSpec = cfg.AgentByName(j.agentName)
		}
		if !hasSpec {
			spec, hasSpec = cfg.ResolveAgentByRoute(route, j.incoming.ChatID)
		}
		if !hasSpec {
			if len(cfg.Agents) > 0 {
				b.record(b.store.Status(j.taskID, "ignored", nil, false), j.taskID)
				return
			}
			spec = cfg.DefaultDirectAgent()
		}
	}
	if spec.Capabilities.DecisionMode {
		b.record(b.store.Status(j.taskID, "ignored", nil, false), j.taskID)
		if ctx.Err() == nil {
			b.handleFallbackDecision(ctx, s, j, quote, route, spec)
		}
		return
	}

	var p Preset
	var ok bool
	b.mu.Lock()
	overrideID := s.agentPreset(spec.Name)
	curPresets := b.cfg.Presets
	b.mu.Unlock()
	usedPresetID := overrideID
	if overrideID != "" {
		p, ok = curPresets[overrideID]
		if !ok {
			b.record(b.store.Status(j.taskID, "failed", fmt.Errorf("Agent %s 当前切换的模型 ID %s 已从配置移除，请使用 /provider refresh 更新目录或 /provider %s reset 恢复默认", spec.Name, overrideID, spec.Name), false), j.taskID)
			b.send(s, j, fmt.Sprintf("Agent %s 当前模型已从列表移除，请使用 /provider refresh 刷新或 /provider %s reset 恢复默认", spec.Name, spec.Name), nil)
			return
		}
	} else if spec.Config.Provider != "" && spec.Config.Model != "" || spec.Preset.Model != "" {
		p, ok = spec.ResolvePreset(cfg, "")
		usedPresetID = p.ID
	} else {
		usedPresetID = preset
		if preset == "" {
			b.record(b.store.Status(j.taskID, "failed", fmt.Errorf("尚未获取可用模型"), false), j.taskID)
			b.send(s, j, "当前没有已缓存的模型，请先发送 /provider refresh，再用 /provider <ID> 选择模型", nil)
			return
		}
		p, ok = curPresets[preset]
		if !ok {
			b.record(b.store.Status(j.taskID, "failed", fmt.Errorf("模型 ID %s 已从配置移除，请使用 /provider refresh 更新目录", preset), false), j.taskID)
			b.send(s, j, "当前模型已从列表移除，请使用 /provider refresh 刷新", nil)
			return
		}
	}
	if !ok {
		b.record(b.store.Status(j.taskID, "failed", fmt.Errorf("Agent %s 未配置可用模型", spec.Name), false), j.taskID)
		b.send(s, j, "当前没有可用模型，请检查配置或刷新模型缓存", nil)
		return
	}

	select {
	case b.semaphore <- struct{}{}:
		defer func() { <-b.semaphore }()
	case <-ctx.Done():
		b.record(b.store.Status(j.taskID, "cancelled", ctx.Err(), false), j.taskID)
		return
	}
	if err := b.store.StartRouted(j.taskID, route, spec.Name, usedPresetID, p); err != nil {
		b.record(err, j.taskID)
		return
	}
	if ctx.Err() != nil {
		b.record(b.store.Status(j.taskID, "cancelled", ctx.Err(), false), j.taskID)
		return
	}

	task := &toolTask{}
	ctx = context.WithValue(ctx, taskKey{}, task)
	defer func() {
		if task.dir != "" {
			b.record(os.RemoveAll(task.dir), j.taskID)
		}
	}()

	var text string
	var attachments []Attachment
	var usable bool
	prepped, err := PrepareInputMedia(ctx, MediaPrepOptions{
		Config:    cfg,
		Spec:      spec,
		Preset:    p,
		Incoming:  j.incoming,
		Quote:     quote,
		Strict:    true,
		Transport: b.transport,
		Store:     b.store,
		Model:     b.agent.Model,
		HTTP:      b.agent.HTTP,
		Logger:    b.logger,
		EmitLog:   b.emitLog,
		TaskID:    j.taskID,
		LogSource: "task",
	})
	if err == nil {
		b.emitLog(LogEvent{Source: "task", Session: j.incoming.Key(), TaskID: j.taskID, Title: "开始任务", Detail: prepped.Incoming.Text, Meta: map[string]any{"agent": spec.Name, "route": route, "user": j.incoming.Name, "model": p.Provider + "/" + p.Model}})
		text, attachments, usable, err = b.agent.RunWithSpec(ctx, j.taskID, prepped.Incoming, j.generation, route, p, spec, &prepped)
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
		b.emitLog(LogEvent{Source: "task", Level: "error", Session: j.incoming.Key(), TaskID: j.taskID, Title: "任务" + status, Detail: err.Error(), Meta: map[string]any{"agent": spec.Name, "model": p.Provider + "/" + p.Model}})
		b.record(b.store.Status(j.taskID, status, err, usable), j.taskID)
		b.logger.Warn("执行失败", "task", j.taskID, "agent", spec.Name, "preset", usedPresetID, "error", err)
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
	b.emitLog(LogEvent{Source: "task", Session: j.incoming.Key(), TaskID: j.taskID, Title: "任务完成", Detail: text, Meta: map[string]any{"agent": spec.Name, "model": p.Provider + "/" + p.Model, "attachments": len(attachments)}})
	chunkChars := spec.EffectiveReplyChunkChars(cfg.Limits.ReplyChunkChars)
	firstMsgID, ok := b.sendTextChunked(s, j, CleanMarkdown(text), chunkChars)
	if !ok {
		return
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
	b.finalizeTaskReplyMessage(j.taskID, text, attachments, firstMsgID)
}

func (b *Bot) sendTextChunked(s *session, j job, text string, chunkSize int) (string, bool) {
	if chunkSize <= 0 {
		chunkSize = b.configSnapshot().Limits.ReplyChunkChars
	}
	if chunkSize <= 0 {
		chunkSize = 500
	}
	chunks := splitText(text, chunkSize)
	firstMsgID := ""
	for i, chunk := range chunks {
		if i > 0 {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-b.ctx.Done():
				return firstMsgID, false
			}
		}
		msgID, ok := b.sendWithID(s, j, chunk, nil)
		if !ok {
			return firstMsgID, false
		}
		if firstMsgID == "" && msgID != "" {
			firstMsgID = msgID
		}
	}
	return firstMsgID, true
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

func defaultProviderTargetAgent(cfg Config, m Incoming) string {
	if m.Kind == "private" {
		if spec, ok := cfg.PrivateAgent(); ok {
			return spec.Name
		}
	} else {
		if spec, ok := cfg.MentionAgent(m.ChatID); ok {
			return spec.Name
		}
		if spec, ok := cfg.AmbientAgent(m.ChatID); ok {
			return spec.Name
		}
	}
	if spec, ok := cfg.AgentByName("task"); ok {
		return spec.Name
	}
	if names := cfg.AgentNames(); len(names) > 0 {
		return names[0]
	}
	return ""
}

func (b *Bot) providerCommand(ctx context.Context, s *session, incoming Incoming, current, arg string) (string, bool, error) {
	arg = strings.TrimSpace(arg)
	if arg == "refresh" {
		cfg := b.configSnapshot()
		names, err := cfg.ProviderNames()
		if err != nil {
			return "", false, err
		}
		active := make(map[string]bool, len(names))
		for _, name := range names {
			active[name] = true
		}
		total := 0
		var failures []string
		refreshedProviders := make(map[string]ProviderConfig, len(names))
		for _, name := range names {
			refreshCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			_, refreshErr := cfg.RefreshProvider(refreshCtx, name, b.agent.HTTP)
			cancel()
			if refreshErr != nil {
				failures = append(failures, name+": "+refreshErr.Error())
				continue
			}
			provCfg, models, presets, loadErr := cfg.LoadCachedProviderConfig(name)
			if loadErr != nil {
				failures = append(failures, name+": "+loadErr.Error())
				continue
			}
			refreshedProviders[name] = provCfg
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
		newProviders := make(map[string]ProviderConfig, len(b.cfg.ChatProviders)+len(refreshedProviders))
		for k, v := range b.cfg.ChatProviders {
			if active[k] {
				newProviders[k] = v
			}
		}
		for k, v := range refreshedProviders {
			newProviders[k] = v
		}
		b.cfg.ChatProviders = newProviders
		b.cfg.RefreshAgentPresets()
		for id, m := range b.cfg.Models {
			if !active[m.Provider] {
				delete(b.cfg.Models, id)
				delete(b.cfg.Presets, id)
			}
		}
		b.cfg.DefaultModelID = chooseDefaultModel(b.cfg.Models, b.cfg.Default.Chat)
		needSetPreset := ""
		if _, available := b.cfg.Presets[s.preset]; !available && b.cfg.DefaultModelID != "" {
			needSetPreset = b.cfg.DefaultModelID
		}
		var staleAgents []string
		for agentName, id := range s.agentPresets {
			if _, available := b.cfg.Presets[id]; !available {
				staleAgents = append(staleAgents, agentName)
			}
		}
		chosen := s.preset
		dir := b.cfg.Directory
		var modelsCopy map[string]ModelInfo
		if dir != "" {
			modelsCopy = make(map[string]ModelInfo, len(b.cfg.Models))
			for id, m := range b.cfg.Models {
				modelsCopy[id] = m
			}
		}
		b.mu.Unlock()
		if needSetPreset != "" {
			if err = b.store.SetPreset(s.key, needSetPreset); err == nil {
				b.mu.Lock()
				s.preset = needSetPreset
				chosen = s.preset
				b.mu.Unlock()
			}
		}
		for _, agentName := range staleAgents {
			if err = b.store.SetAgentPreset(s.key, agentName, ""); err == nil {
				b.mu.Lock()
				delete(s.agentPresets, agentName)
				b.mu.Unlock()
			}
		}
		if dir != "" {
			if writeErr := writeListedModelsYAML(filepath.Join(dir, "listed_models.yaml"), modelsCopy); writeErr != nil {
				failures = append(failures, "listed_models.yaml: "+writeErr.Error())
			}
		}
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
		fields := strings.Fields(arg)
		if len(fields) > 2 {
			return "用法：/provider [Agent名] <序号|ID|reset> 或 /provider refresh", false, nil
		}
		b.mu.Lock()
		cfg := b.cfg
		defaultAgent := defaultProviderTargetAgent(cfg, incoming)
		var targetAgent, targetSpec string
		if len(fields) == 2 {
			targetAgent = fields[0]
			targetSpec = fields[1]
			if _, exists := cfg.AgentByName(targetAgent); !exists {
				agentNames := cfg.AgentNames()
				b.mu.Unlock()
				return fmt.Sprintf("未知 Agent：%s。可用 Agent：%s。", targetAgent, strings.Join(agentNames, ", ")), false, nil
			}
		} else {
			if _, isAgent := cfg.AgentByName(fields[0]); isAgent {
				_, isModelID := cfg.Presets[fields[0]]
				_, isIdx := strconv.Atoi(fields[0])
				if !isModelID && isIdx != nil {
					b.mu.Unlock()
					return fmt.Sprintf("请指定模型序号或 ID，例如：/provider %s <序号|ID>（或 /provider %s reset 恢复默认）。", fields[0], fields[0]), false, nil
				}
			}
			targetAgent = defaultAgent
			targetSpec = fields[0]
		}

		if strings.EqualFold(targetSpec, "reset") || strings.EqualFold(targetSpec, "default") {
			if targetAgent == "" {
				b.mu.Unlock()
				return "未找到可恢复默认模型的 Agent。", false, nil
			}
			spec, _ := cfg.AgentByName(targetAgent)
			if err := b.store.SetAgentPreset(s.key, targetAgent, ""); err != nil {
				b.mu.Unlock()
				return "", false, err
			}
			delete(s.agentPresets, targetAgent)
			defP, hasDef := spec.ResolvePreset(cfg, "")
			b.mu.Unlock()
			if hasDef {
				return fmt.Sprintf("已将 Agent %s 恢复默认模型（%s/%s）", targetAgent, defP.Provider, defP.Model), true, nil
			}
			return fmt.Sprintf("已清除 Agent %s 的会话模型覆盖。", targetAgent), true, nil
		}

		targetID := targetSpec
		p, ok := cfg.Presets[targetID]
		if !ok {
			if idx, convErr := strconv.Atoi(targetSpec); convErr == nil && idx >= 1 {
				displayed, dispErr := displayModelsFromConfig(cfg)
				if dispErr != nil {
					b.mu.Unlock()
					return "", false, dispErr
				}
				if idx <= len(displayed) {
					targetID = displayed[idx-1].ID
					p, ok = cfg.Presets[targetID]
				}
			}
		}
		if !ok {
			b.mu.Unlock()
			return "未知模型 ID：" + targetSpec + "。请发送 /provider 查看列表。", false, nil
		}
		if targetAgent != "" {
			if err := b.store.SetAgentPreset(s.key, targetAgent, targetID); err != nil {
				b.mu.Unlock()
				return "", false, err
			}
			if s.agentPresets == nil {
				s.agentPresets = make(map[string]string)
			}
			s.agentPresets[targetAgent] = targetID
		}
		if targetAgent == "" || targetAgent == defaultAgent {
			if err := b.store.SetPreset(s.key, targetID); err != nil {
				b.mu.Unlock()
				return "", false, err
			}
			s.preset = targetID
		}
		b.mu.Unlock()
		if targetAgent != "" {
			return fmt.Sprintf("已将 Agent %s 切换到 %s（%s/%s）", targetAgent, targetID, p.Provider, p.Model), true, nil
		}
		return fmt.Sprintf("已切换到 %s（%s/%s）", targetID, p.Provider, p.Model), true, nil
	}
	b.mu.Lock()
	cfg := b.cfg
	selected := s.preset
	selectedPreset, hasSelected := cfg.Presets[selected]
	agentOverrides := make(map[string]string, len(s.agentPresets))
	for k, v := range s.agentPresets {
		agentOverrides[k] = v
	}
	displayed, dispErr := displayModelsFromConfig(cfg)
	b.mu.Unlock()
	if dispErr != nil {
		return "", false, dispErr
	}
	if len(displayed) == 0 {
		return "暂无模型缓存。请发送 /provider refresh 获取模型列表。", false, nil
	}

	activeIDs := map[string]bool{}
	var lines []string
	agentNames := cfg.AgentNames()
	if len(agentNames) > 0 {
		lines = append(lines, "当前各 Agent 模型：")
		for _, aName := range agentNames {
			spec := cfg.Agents[aName]
			if ovID := agentOverrides[aName]; ovID != "" {
				if p, ok := cfg.Presets[ovID]; ok {
					activeIDs[ovID] = true
					lines = append(lines, fmt.Sprintf("- %s: %s/%s（已切换 %s）", aName, p.Provider, p.Model, ovID))
				} else {
					lines = append(lines, fmt.Sprintf("- %s: %s（已失效）", aName, ovID))
				}
			} else if p, ok := spec.ResolvePreset(cfg, ""); ok {
				activeIDs[p.ID] = true
				lines = append(lines, fmt.Sprintf("- %s: %s/%s（默认）", aName, p.Provider, p.Model))
			} else if hasSelected {
				activeIDs[selected] = true
				lines = append(lines, fmt.Sprintf("- %s: %s/%s（%s）", aName, selectedPreset.Provider, selectedPreset.Model, selected))
			} else {
				lines = append(lines, fmt.Sprintf("- %s: 未配置", aName))
			}
		}
	} else {
		currentLine := "当前模型 ID：" + selected
		if hasSelected {
			activeIDs[selected] = true
			currentLine = fmt.Sprintf("当前模型：%s/%s（%s）", selectedPreset.Provider, selectedPreset.Model, selected)
		}
		lines = append(lines, currentLine)
	}
	lines = append(lines, "可用模型：")
	lastProvider := ""
	for i, model := range displayed {
		if model.Provider != lastProvider {
			lines = append(lines, fmt.Sprintf("[%s]", model.Provider))
			lastProvider = model.Provider
		}
		marker := " "
		if activeIDs[model.ID] {
			marker = "*"
		}
		lines = append(lines, fmt.Sprintf("%s %d  %s", marker, i+1, model.Name))
	}
	lines = append(lines, "使用 /provider <Agent名> <序号|ID> 切换指定 Agent 模型（省略 Agent 名默认切换当前对话 Agent）；/provider <Agent名> reset 恢复默认；/provider refresh 更新缓存。")
	return strings.Join(lines, "\n"), false, nil
}

func helpText() string {
	return strings.Join([]string{
		"可用指令：",
		"/help — 查看指令说明",
		"/provider — 查看各 Agent 当前模型与可选模型列表",
		"/provider [Agent名] <序号|ID> — 切换指定或当前对话 Agent 模型（需管理员）",
		"/provider <Agent名> reset — 恢复指定 Agent 的默认模型（需管理员）",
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
