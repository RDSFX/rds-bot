package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

type GroupRouteOverride struct {
	Mention *string `json:"mention,omitempty"`
	Ambient *string `json:"ambient,omitempty"`
}

type AgentRouting struct {
	Private string                        `json:"private"`
	Mention string                        `json:"mention"`
	Ambient string                        `json:"ambient"`
	Groups  map[string]GroupRouteOverride `json:"groups,omitempty"`
}

type AgentBasicConfig struct {
	Description         string `json:"description,omitempty"`
	Provider            string `json:"provider"`
	Model               string `json:"model"`
	RequestSeconds      int    `json:"request_seconds"`
	MaxSteps            int    `json:"max_steps"`
	ContextBytes        int    `json:"context_bytes"`
	WindowMessages      int    `json:"window_messages"`
	ReplyChunkChars     int    `json:"reply_chunk_chars"`
	MaxReplyChars       int    `json:"max_reply_chars"`
	MaxRepliesPerMinute int    `json:"max_replies_per_minute"`
	ShadowMode          bool   `json:"shadow_mode"`
}

type AgentCapabilities struct {
	DecisionMode     bool `json:"decision_mode"`
	Quote            bool `json:"quote"`
	Audio            bool `json:"audio"`
	Vision           bool `json:"vision"`
	WebSearch        bool `json:"web_search"`
	WebFetch         bool `json:"web_fetch"`
	MoegirlSearch    bool `json:"moegirl_search"`
	CurrentTime      bool `json:"current_time"`
	ShortURL         bool `json:"short_url"`
	RecallToolResult bool `json:"recall_tool_result"`
	ReadSkill        bool `json:"read_skill"`
	FileTools        bool `json:"file_tools"`
	AttachFile       bool `json:"attach_file"`
	RunSkill         bool `json:"run_skill"`
	Shell            bool `json:"shell"`
	Memes            bool `json:"memes"`
	MemeLookupGate   bool `json:"meme_lookup_gate"`
}

type AgentSpec struct {
	Name             string
	Dir              string
	Config           AgentBasicConfig
	Capabilities     AgentCapabilities
	Prompt           string
	MemesPath        string
	ReviewPromptPath string
	Preset           Preset
}

func (s AgentSpec) EffectiveRequestSeconds(fallback int) int {
	if s.Config.RequestSeconds > 0 {
		return s.Config.RequestSeconds
	}
	if fallback > 0 {
		return fallback
	}
	return 60
}

func (s AgentSpec) EffectiveMaxSteps(fallback int) int {
	if s.Config.MaxSteps > 0 {
		return s.Config.MaxSteps
	}
	if fallback > 0 {
		return fallback
	}
	return 8
}

func (s AgentSpec) EffectiveContextBytes(fallback int) int {
	if s.Config.ContextBytes > 0 {
		return s.Config.ContextBytes
	}
	if fallback > 0 {
		return fallback
	}
	return 128 * 1024
}

func (s AgentSpec) EffectiveWindowMessages() int {
	if s.Config.WindowMessages > 0 {
		return s.Config.WindowMessages
	}
	return 100
}

func (s AgentSpec) EffectiveReplyChunkChars(fallback int) int {
	if s.Config.ReplyChunkChars > 0 {
		return s.Config.ReplyChunkChars
	}
	if fallback > 0 {
		return fallback
	}
	return 500
}

func (s AgentSpec) EffectiveMaxReplyChars() int {
	if s.Config.MaxReplyChars > 0 {
		return s.Config.MaxReplyChars
	}
	return 100
}

func (s AgentSpec) EffectiveRateLimit() int {
	if s.Config.MaxRepliesPerMinute > 0 {
		return s.Config.MaxRepliesPerMinute
	}
	return 10
}

func (s AgentSpec) HasWorkspaceTools() bool {
	cap := s.Capabilities
	return cap.FileTools || cap.AttachFile || cap.RunSkill || cap.Shell
}

func (s AgentSpec) ResolvePreset(cfg Config, sessionPresetID string) (Preset, bool) {
	if s.Config.Provider != "" && s.Config.Model != "" {
		if p, ok := cfg.ChatProviders[s.Config.Provider]; ok {
			return presetFor(p, ModelInfo{
				Provider: s.Config.Provider,
				Name:     s.Config.Model,
				ID:       stableModelID(s.Config.Provider, s.Config.Model),
			}), true
		}
		if s.Preset.Model != "" {
			return s.Preset, true
		}
		return Preset{}, false
	}
	if s.Preset.Model != "" {
		return s.Preset, true
	}
	if sessionPresetID != "" {
		if p, ok := cfg.Presets[sessionPresetID]; ok {
			return p, true
		}
		return Preset{}, false
	}
	if cfg.DefaultModelID != "" {
		if p, ok := cfg.Presets[cfg.DefaultModelID]; ok {
			return p, true
		}
	}
	return Preset{}, false
}

func (c *Config) loadAgents() error {
	agentRoot := filepath.Join(c.Directory, ".agent")
	entries, err := os.ReadDir(agentRoot)
	if err != nil {
		return fmt.Errorf("读取多 Agent 目录 %s: %w", agentRoot, err)
	}
	c.Agents = make(map[string]AgentSpec)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		spec, err := c.loadSingleAgent(name, filepath.Join(agentRoot, name))
		if err != nil {
			return err
		}
		c.Agents[name] = spec
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("%s 下没有可用的 Agent 文件夹", agentRoot)
	}
	var routing AgentRouting
	routingPath := filepath.Join(agentRoot, "routing.json")
	if err := decodeFile(routingPath, &routing); err != nil {
		return err
	}
	routing.Private = strings.TrimSpace(routing.Private)
	routing.Mention = strings.TrimSpace(routing.Mention)
	routing.Ambient = strings.TrimSpace(routing.Ambient)
	if err := c.validateAgentRef("routing.json private", routing.Private); err != nil {
		return err
	}
	if err := c.validateAgentRef("routing.json mention", routing.Mention); err != nil {
		return err
	}
	if err := c.validateAgentRef("routing.json ambient", routing.Ambient); err != nil {
		return err
	}
	for gid, ov := range routing.Groups {
		if gid == "" || !contains(c.Access.Groups, gid) {
			return fmt.Errorf("routing.json 中的群 %q 必须在 access.json 的 groups 中", gid)
		}
		if ov.Mention != nil {
			val := strings.TrimSpace(*ov.Mention)
			*ov.Mention = val
			if err := c.validateAgentRef(fmt.Sprintf("routing.json groups[%s].mention", gid), val); err != nil {
				return err
			}
		}
		if ov.Ambient != nil {
			val := strings.TrimSpace(*ov.Ambient)
			*ov.Ambient = val
			if err := c.validateAgentRef(fmt.Sprintf("routing.json groups[%s].ambient", gid), val); err != nil {
				return err
			}
		}
		routing.Groups[gid] = ov
	}
	c.Routing = routing
	return nil
}

func (c *Config) validateAgentRef(field, name string) error {
	if name == "" {
		return nil
	}
	if _, ok := c.Agents[name]; !ok {
		return fmt.Errorf("%s 引用了未知的 Agent %q", field, name)
	}
	return nil
}

func (c *Config) loadSingleAgent(name, dir string) (AgentSpec, error) {
	spec := AgentSpec{Name: name, Dir: dir}
	if err := decodeFile(filepath.Join(dir, "config.json"), &spec.Config); err != nil {
		return spec, fmt.Errorf("Agent %s: %w", name, err)
	}
	if err := decodeFile(filepath.Join(dir, "capabilities.json"), &spec.Capabilities); err != nil {
		return spec, fmt.Errorf("Agent %s: %w", name, err)
	}
	cfg := spec.Config
	if cfg.RequestSeconds < 0 || cfg.RequestSeconds > 300 ||
		cfg.MaxSteps < 0 || cfg.MaxSteps > 20 ||
		(cfg.ContextBytes != 0 && (cfg.ContextBytes < 1024 || cfg.ContextBytes > 1048576)) ||
		cfg.WindowMessages < 0 || cfg.WindowMessages > 500 ||
		cfg.ReplyChunkChars < 0 || cfg.ReplyChunkChars > 10000 ||
		cfg.MaxReplyChars < 0 || cfg.MaxReplyChars > 500 ||
		cfg.MaxRepliesPerMinute < 0 || cfg.MaxRepliesPerMinute > 60 {
		return spec, fmt.Errorf("Agent %s config.json 参数范围不正确", name)
	}
	if cfg.Provider != "" || cfg.Model != "" {
		p, ok := c.ChatProviders[cfg.Provider]
		if !ok || strings.TrimSpace(cfg.Model) == "" {
			return spec, fmt.Errorf("Agent %s 需要有效的 provider 和 model（或同时留空以跟随会话模型）", name)
		}
		spec.Preset = presetFor(p, ModelInfo{
			Provider: cfg.Provider,
			Name:     cfg.Model,
			ID:       stableModelID(cfg.Provider, cfg.Model),
		})
	}
	promptPath := filepath.Join(dir, "prompt.md")
	rawPrompt, err := os.ReadFile(promptPath)
	if err != nil {
		return spec, fmt.Errorf("Agent %s 读取 prompt.md: %w", name, err)
	}
	if !utf8.Valid(rawPrompt) {
		return spec, fmt.Errorf("Agent %s prompt.md 必须为 UTF-8", name)
	}
	spec.Prompt = strings.TrimSpace(strings.TrimPrefix(string(rawPrompt), "\ufeff"))
	if spec.Prompt == "" {
		return spec, fmt.Errorf("Agent %s prompt.md 不能为空", name)
	}
	if len(spec.Prompt) > c.Limits.InputBytes {
		return spec, fmt.Errorf("Agent %s prompt.md 超过 limits.input_bytes", name)
	}
	if spec.Capabilities.Memes {
		memesPath := filepath.Join(dir, "memes.json")
		if rawMemes, statErr := os.ReadFile(memesPath); statErr == nil {
			if !utf8.Valid(rawMemes) {
				return spec, fmt.Errorf("Agent %s memes.json 必须为 UTF-8", name)
			}
			trimmed := strings.TrimSpace(strings.TrimPrefix(string(rawMemes), "\ufeff"))
			if trimmed != "" {
				var entries []memeEntry
				if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
					return spec, fmt.Errorf("Agent %s memes.json 格式错误: %w", name, err)
				}
			}
			spec.MemesPath = memesPath
		} else if !os.IsNotExist(statErr) {
			return spec, statErr
		}
		reviewPath := filepath.Join(dir, "02_nightly_review_prompt.md")
		if rawRev, statErr := os.ReadFile(reviewPath); statErr == nil {
			if !utf8.Valid(rawRev) {
				return spec, fmt.Errorf("Agent %s 02_nightly_review_prompt.md 必须为 UTF-8", name)
			}
			spec.ReviewPromptPath = reviewPath
		} else if !os.IsNotExist(statErr) {
			return spec, statErr
		}
	}
	if spec.Capabilities.DecisionMode {
		budget := spec.EffectiveContextBytes(c.Limits.ContextBytes)
		if len(spec.DecisionSystemPrompt(nil))+256 > budget {
			return spec, fmt.Errorf("Agent %s prompt.md 超过其 context_bytes 预算", name)
		}
	}
	return spec, nil
}

func (c Config) AgentByName(name string) (AgentSpec, bool) {
	if name == "" || len(c.Agents) == 0 {
		return AgentSpec{}, false
	}
	spec, ok := c.Agents[name]
	return spec, ok
}

func (c Config) AgentNames() []string {
	names := make([]string, 0, len(c.Agents))
	for name := range c.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

const (
	RoutePrivate = "private"
	RouteMention = "mention"
	RouteAmbient = "ambient"
)

func (c Config) ResolveAgentByRoute(route, groupID string) (AgentSpec, bool) {
	switch route {
	case RoutePrivate:
		return c.PrivateAgent()
	case RouteMention:
		return c.MentionAgent(groupID)
	case RouteAmbient:
		return c.AmbientAgent(groupID)
	default:
		return AgentSpec{}, false
	}
}

func (c Config) PrivateAgent() (AgentSpec, bool) {
	return c.AgentByName(c.Routing.Private)
}

func (c Config) MentionAgent(groupID string) (AgentSpec, bool) {
	name := c.Routing.Mention
	if ov, ok := c.Routing.Groups[groupID]; ok && ov.Mention != nil {
		name = *ov.Mention
	}
	return c.AgentByName(name)
}

func (c Config) AmbientAgent(groupID string) (AgentSpec, bool) {
	name := c.Routing.Ambient
	if ov, ok := c.Routing.Groups[groupID]; ok && ov.Ambient != nil {
		name = *ov.Ambient
	}
	return c.AgentByName(name)
}

func (c Config) HasAmbientDecision(groupID string) bool {
	spec, ok := c.AmbientAgent(groupID)
	return ok && spec.Capabilities.DecisionMode
}

func (c Config) MemeAgents() []AgentSpec {
	var out []AgentSpec
	for _, name := range c.AgentNames() {
		spec := c.Agents[name]
		if spec.Capabilities.Memes && spec.MemesPath != "" {
			out = append(out, spec)
		}
	}
	return out
}

func (c Config) ResolveMemeAgent(kind, chatID string) (AgentSpec, bool) {
	if kind == "group" {
		if spec, ok := c.AmbientAgent(chatID); ok && spec.Capabilities.Memes && spec.MemesPath != "" {
			return spec, true
		}
		if spec, ok := c.MentionAgent(chatID); ok && spec.Capabilities.Memes && spec.MemesPath != "" {
			return spec, true
		}
	} else if kind == "private" {
		if spec, ok := c.PrivateAgent(); ok && spec.Capabilities.Memes && spec.MemesPath != "" {
			return spec, true
		}
	}
	if spec, ok := c.AgentByName("social"); ok && spec.Capabilities.Memes && spec.MemesPath != "" {
		return spec, true
	}
	if list := c.MemeAgents(); len(list) > 0 {
		return list[0], true
	}
	return AgentSpec{}, false
}

func (c *Config) RefreshAgentPresets() {
	for name, spec := range c.Agents {
		if spec.Config.Provider != "" && spec.Config.Model != "" {
			if p, ok := c.ChatProviders[spec.Config.Provider]; ok {
				spec.Preset = presetFor(p, ModelInfo{
					Provider: spec.Config.Provider,
					Name:     spec.Config.Model,
					ID:       stableModelID(spec.Config.Provider, spec.Config.Model),
				})
				c.Agents[name] = spec
			}
		}
	}
}

func (c Config) DefaultDirectAgent() AgentSpec {
	if spec, ok := c.PrivateAgent(); ok {
		return spec
	}
	if spec, ok := c.AgentByName("task"); ok {
		return spec
	}
	return AgentSpec{
		Name: "task",
		Capabilities: AgentCapabilities{
			Quote:            true,
			Audio:            true,
			Vision:           true,
			WebSearch:        true,
			WebFetch:         true,
			CurrentTime:      true,
			ShortURL:         true,
			RecallToolResult: true,
			ReadSkill:        true,
			FileTools:        true,
			AttachFile:       true,
			RunSkill:         true,
			Shell:            true,
		},
	}
}
