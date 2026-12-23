package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

type CapabilityDeps struct {
	HTTP   *http.Client
	Config func() Config
	Log    func(LogEvent)
}

func (d CapabilityDeps) currentConfig(fallback Config) Config {
	if d.Config != nil {
		return d.Config()
	}
	return fallback
}

func (d CapabilityDeps) emitLog(ev LogEvent) {
	if d.Log != nil {
		d.Log(ev)
	}
}

// BuildAgentRegistries loads shared skills once and builds a capability-scoped
// tool registry for every configured AgentSpec.
func BuildAgentRegistries(cfg Config, deps CapabilityDeps) (map[string]*Registry, map[string]skill, error) {
	skills, err := loadSkills(cfg.Tools.SkillsDir)
	if err != nil {
		return nil, nil, err
	}
	out := make(map[string]*Registry, len(cfg.Agents))
	for _, name := range cfg.AgentNames() {
		spec := cfg.Agents[name]
		reg, err := BuildAgentRegistry(cfg, spec, skills, deps)
		if err != nil {
			return nil, nil, fmt.Errorf("Agent %s 注册能力失败: %w", name, err)
		}
		out[name] = reg
	}
	return out, skills, nil
}

// BuildAgentRegistry assembles the shared capabilities enabled by spec.Capabilities.
func BuildAgentRegistry(cfg Config, spec AgentSpec, skills map[string]skill, deps CapabilityDeps) (*Registry, error) {
	r := NewRegistry()
	cap := spec.Capabilities

	if cap.RecallToolResult && !cap.DecisionMode {
		if err := registerRecall(r); err != nil {
			return nil, err
		}
	}
	if cap.ShortURL {
		if err := registerShortURL(r); err != nil {
			return nil, err
		}
	}
	if cap.CurrentTime {
		if err := registerCurrentTime(r); err != nil {
			return nil, err
		}
	}

	if cfg.Tools.WebProvider != "" {
		if cap.WebSearch {
			desc := "联网搜索，返回搜索结果"
			if cap.DecisionMode {
				desc = "联网搜索未知网络热梗、黑话、缩写或实时信息（只读）。"
			}
			if err := addTool(r, "web_search", desc, `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
				var args map[string]string
				if json.Unmarshal(b, &args) != nil || len(args) != 1 || strings.TrimSpace(args["query"]) == "" {
					return ToolResult{}, fmt.Errorf("需要 query")
				}
				cur := deps.currentConfig(cfg)
				res, err := cur.toolRequest(ctx, "/tools/search", "application/json", bytes.NewReader(b))
				if err == nil && cap.ShortURL {
					res = enrichSearchWithShortCodes(ctx, res)
				}
				return textResult(res, err)
			}); err != nil {
				return nil, err
			}
		}
		if cap.WebFetch {
			if err := addTool(r, "web_fetch", "读取指定网页正文", `{"type":"object","properties":{"url":{"type":"string"}},"required":["url"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
				var args map[string]string
				if json.Unmarshal(b, &args) != nil || len(args) != 1 || strings.TrimSpace(args["url"]) == "" {
					return ToolResult{}, fmt.Errorf("需要 url")
				}
				cur := deps.currentConfig(cfg)
				res, err := cur.toolRequest(ctx, "/tools/fetch", "application/json", bytes.NewReader(b))
				return textResult(res, err)
			}); err != nil {
				return nil, err
			}
		}
		if cap.Audio && (!cap.DecisionMode || cap.FileTools) {
			if err := addTool(r, "transcribe_audio", "转写任务目录内 WAV 或 Ogg 文件，省略 path 则取本轮语音转录结果", `{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
				var args struct{ Path string }
				if err := json.Unmarshal(b, &args); err != nil {
					return ToolResult{}, err
				}
				cur := deps.currentConfig(cfg)
				if args.Path != "" {
					if t.dir == "" || !filepath.IsLocal(args.Path) {
						return ToolResult{}, fmt.Errorf("需要任务目录内的音频文件")
					}
					file, err := os.OpenInRoot(t.dir, args.Path)
					if err != nil {
						return ToolResult{}, err
					}
					defer file.Close()
					return textResult(cur.transcribeReader(ctx, file))
				}
				if t.audio == "" {
					return ToolResult{}, fmt.Errorf("本轮没有语音")
				}
				return textResult(t.audio, nil)
			}); err != nil {
				return nil, err
			}
		}
	}

	if cap.Vision && cfg.Default.Vision.Enabled() && !cap.DecisionMode {
		if err := addToolWithTimeout(r, "understand_image", "根据问题分析当前消息和引用中的图片", `{"type":"object","properties":{"question":{"type":"string"}},"required":["question"],"additionalProperties":false}`, cfg.visionTimeout(), func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			var q struct{ Question string }
			if json.Unmarshal(b, &q) != nil || q.Question == "" {
				return ToolResult{}, fmt.Errorf("缺少 question")
			}
			if t.vision == nil {
				return ToolResult{}, fmt.Errorf("当前未启用图片解读")
			}
			return textResult(t.vision(ctx, q.Question))
		}); err != nil {
			return nil, err
		}
	}

	if cap.MoegirlSearch {
		if err := addToolWithTimeout(r, socialMoegirlToolName, "在萌娘百科查询二次元、ACGN、人物、抽象或网络热梗词条的含义（只读）。", `{"type":"object","properties":{"query":{"type":"string","description":"要查询的词条或梗名称，例如：MJ宇宙、鼠鼠我啊"}},"required":["query"],"additionalProperties":false}`, 15*time.Second, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			var q struct {
				Query string `json:"query"`
			}
			if json.Unmarshal(b, &q) != nil || strings.TrimSpace(q.Query) == "" {
				return ToolResult{}, fmt.Errorf("需要非空 query 参数")
			}
			query := strings.TrimSpace(q.Query)
			res, err := searchMoegirl(ctx, deps.HTTP, "", query)
			src := t.logSource
			if src == "" {
				src = "tool"
			}
			if err != nil {
				deps.emitLog(LogEvent{
					Source:  src,
					Level:   "warn",
					Session: t.session,
					TaskID:  t.id,
					Title:   "萌娘百科查询失败",
					Detail:  err.Error(),
					Meta:    map[string]any{"agent": spec.Name, "query": query},
				})
				return ToolResult{}, err
			}
			deps.emitLog(LogEvent{
				Source:  src,
				Session: t.session,
				TaskID:  t.id,
				Title:   "萌娘百科查询",
				Detail:  clip(res, 200),
				Meta:    map[string]any{"agent": spec.Name, "query": query},
			})
			return ToolResult{Content: res}, nil
		}); err != nil {
			return nil, err
		}
	}

	if cap.Memes {
		if err := addToolWithTimeout(r, socialSaveMemeToolName, "将查明的词条或新梗录入数据库梗库（memes 表）。只要触发了查询并查明含义，无论是否具备群聊复用价值，都默认调用此工具入库。", `{"type":"object","properties":{"keyword":{"type":"string","description":"触发词或梗的核心名称（2-12字）"},"meaning":{"type":"string","description":"一句话说清含义、出处或本群背景（群内部梗标注【群梗】）"},"reply_style":{"type":"string","description":"1到2个地道幽默的群聊接话示范，用 / 分隔"}},"required":["keyword","meaning","reply_style"],"additionalProperties":false}`, 5*time.Second, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			if t.store == nil {
				return ToolResult{}, fmt.Errorf("数据库未初始化，无法录入梗库")
			}
			var op struct {
				Keyword    string `json:"keyword"`
				Meaning    string `json:"meaning"`
				ReplyStyle string `json:"reply_style"`
			}
			if json.Unmarshal(b, &op) != nil || strings.TrimSpace(op.Keyword) == "" || strings.TrimSpace(op.Meaning) == "" || strings.TrimSpace(op.ReplyStyle) == "" {
				return ToolResult{}, fmt.Errorf("keyword、meaning、reply_style 均不能为空")
			}
			added, updated, _, err := t.store.MergeMemes(spec.Name, []memeOp{{
				Action:     "ADD",
				Keyword:    op.Keyword,
				Meaning:    op.Meaning,
				ReplyStyle: op.ReplyStyle,
			}}, maxMemeEntries)
			if err != nil {
				return ToolResult{}, err
			}
			src := t.logSource
			if src == "" {
				src = "social"
			}
			deps.emitLog(LogEvent{
				Source:  src,
				Session: t.session,
				TaskID:  t.id,
				Title:   fmt.Sprintf("录入梗库 (+%d / ~%d)", added, updated),
				Detail:  fmt.Sprintf("%s — %s", op.Keyword, op.Meaning),
				Meta:    map[string]any{"agent": spec.Name, "keyword": op.Keyword},
			})
			return ToolResult{Content: fmt.Sprintf("已录入梗库: %s（新增 %d / 更新 %d）", op.Keyword, added, updated)}, nil
		}); err != nil {
			return nil, err
		}
	}

	stageAssets := spec.HasWorkspaceTools()
	if cap.ReadSkill && len(skills) > 0 {
		if err := addTool(r, "read_skill", buildReadSkillDescription(skills), `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			return executeReadSkillWithStage(deps.currentConfig(cfg), t, skills, b, stageAssets)
		}); err != nil {
			return nil, err
		}
	}

	allowSkill := cap.RunSkill && len(skills) > 0
	allowShell := cap.Shell
	needListDir := cap.FileTools || cap.AttachFile || allowSkill || allowShell

	if needListDir {
		if err := addTool(r, "list_dir", "列出任务目录，根目录用 .", `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			return executeListDir(deps.currentConfig(cfg), t, b)
		}); err != nil {
			return nil, err
		}
	}

	if cap.FileTools {
		if err := addTool(r, "read_file", "读取任务目录的 UTF-8 文本", `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			cur := deps.currentConfig(cfg)
			if err := t.workspace(cur); err != nil {
				return ToolResult{}, err
			}
			root, err := os.OpenRoot(t.dir)
			if err != nil {
				return ToolResult{}, err
			}
			defer root.Close()
			var a struct{ Path string }
			if json.Unmarshal(b, &a) != nil || !filepath.IsLocal(a.Path) {
				return ToolResult{}, fmt.Errorf("需要任务目录相对路径")
			}
			f, err := root.Open(a.Path)
			if err != nil {
				return ToolResult{}, err
			}
			defer f.Close()
			data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
			if len(data) > 1<<20 || !utf8.Valid(data) {
				return ToolResult{}, fmt.Errorf("仅支持 1 MiB 内 UTF-8 文件")
			}
			return textResult(string(data), err)
		}); err != nil {
			return nil, err
		}
		if err := addTool(r, "write_file", "写入任务目录的 UTF-8 文本，attach 为 true 时发送文件", `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"},"attach":{"type":"boolean"}},"required":["path","content"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			cur := deps.currentConfig(cfg)
			if err := t.workspace(cur); err != nil {
				return ToolResult{}, err
			}
			root, err := os.OpenRoot(t.dir)
			if err != nil {
				return ToolResult{}, err
			}
			defer root.Close()
			var a struct {
				Path    string
				Content *string
				Attach  bool
			}
			if json.Unmarshal(b, &a) != nil || !filepath.IsLocal(a.Path) {
				return ToolResult{}, fmt.Errorf("需要任务目录相对路径")
			}
			if a.Content == nil {
				return ToolResult{}, fmt.Errorf("缺少 content")
			}
			if err := root.MkdirAll(filepath.Dir(a.Path), 0700); err != nil {
				return ToolResult{}, err
			}
			if err := root.WriteFile(a.Path, []byte(*a.Content), 0600); err != nil {
				return ToolResult{}, err
			}
			result := ToolResult{Content: "已写入 " + a.Path}
			if a.Attach {
				err = attachFiles(&result, t.dir, root, []string{a.Path})
			}
			return result, err
		}); err != nil {
			return nil, err
		}
	}

	if cap.AttachFile {
		if err := addTool(r, "attach_file", "将当前任务目录内已存在的图片或文件作为附件发送给用户（最多 8 个相对路径，例如 assets/liang_zi.png）。", `{"type":"object","properties":{"paths":{"type":"array","items":{"type":"string"},"minItems":1,"maxItems":8}},"required":["paths"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			return executeAttachFile(deps.currentConfig(cfg), t, b)
		}); err != nil {
			return nil, err
		}
	}

	if allowSkill || allowShell {
		var descParts []string
		var propParts []string
		var required string
		if allowSkill {
			descParts = append(descParts, "运行技能，skill 填技能名，args 只填脚本名之后的参数。当前图片可用 input-1.png 等（先 list_dir）。可用 attach 指定任务目录内要发送的文件列表。")
			propParts = append(propParts, `"skill":{"type":"string"}`, `"args":{"type":"array","items":{"type":"string"}}`)
		}
		propParts = append(propParts, `"attach":{"type":"array","items":{"type":"string"}}`)
		if allowShell {
			if runtime.GOOS == "windows" {
				descParts = append(descParts, "用 command 执行 Windows PowerShell 命令（非 bash，请勿使用 ls -la、find /、/dev/null 等 Linux 语法；禁止全盘递归扫描）。")
			} else {
				descParts = append(descParts, "用 command 执行主机 sh 命令。")
			}
			propParts = append(propParts, `"command":{"type":"string"}`)
		}
		if allowSkill && !allowShell {
			required = `,"required":["skill"]`
		} else if !allowSkill && allowShell {
			required = `,"required":["command"]`
		}
		schema := `{"type":"object","properties":{` + strings.Join(propParts, ",") + `}` + required + `,"additionalProperties":false}`
		timeout := max(120*time.Second, time.Duration(cfg.Limits.TurnSeconds)*time.Second)
		if err := addToolWithTimeout(r, "run_command", strings.Join(descParts, " 或"), schema, timeout, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			cur := deps.currentConfig(cfg)
			if err := t.workspace(cur); err != nil {
				return ToolResult{}, err
			}
			root, err := os.OpenRoot(t.dir)
			if err != nil {
				return ToolResult{}, err
			}
			defer root.Close()
			return runLocalWithPolicy(ctx, cur, t, root, b, skills, allowSkill, allowShell)
		}); err != nil {
			return nil, err
		}
	}

	return r, nil
}

type MediaPrepOptions struct {
	Config    Config
	Spec      AgentSpec
	Preset    Preset
	Incoming  Incoming
	Quote     *QuotedMessage
	Strict    bool
	Transport Transport
	Store     *Store
	Model     ModelClient
	HTTP      *http.Client
	Logger    *slog.Logger
	EmitLog   func(LogEvent)
	TaskID    int64
	LogSource string
}

type MediaPrepResult struct {
	Incoming        Incoming
	DirectImages    []string
	ResolvedImages  []string
	KeepHasImage    bool
	AudioTranscript string
	VisionFn        func(context.Context, string) (string, error)
}

func resolveAudioViaTransport(ctx context.Context, transport Transport, source string) (string, error) {
	if resolver, ok := transport.(interface {
		ResolveAudio(context.Context, string) (string, error)
	}); ok {
		return resolver.ResolveAudio(ctx, source)
	}
	return source, nil
}

// PrepareInputMedia provides unified quote restoration, audio transcription, and
// vision routing shared across all Agents according to AgentSpec.Capabilities.
func PrepareInputMedia(ctx context.Context, opt MediaPrepOptions) (MediaPrepResult, error) {
	cfg := opt.Config
	spec := opt.Spec
	cap := spec.Capabilities
	m := opt.Incoming
	m.Images = append([]string(nil), m.Images...)
	logSource := opt.LogSource
	if logSource == "" {
		logSource = "task"
	}
	emit := func(ev LogEvent) {
		if opt.EmitLog != nil {
			if ev.Meta == nil {
				ev.Meta = map[string]any{}
			}
			if spec.Name != "" {
				ev.Meta["agent"] = spec.Name
			}
			opt.EmitLog(ev)
		}
	}
	warn := func(msg string, args ...any) {
		if opt.Logger != nil {
			opt.Logger.Warn(msg, args...)
		}
	}

	// 1. Quote restoration
	if cap.Quote && m.ReplyID != "" {
		quote := opt.Quote
		if quote == nil && opt.Transport != nil {
			q, err := opt.Transport.Quote(ctx, m)
			if err != nil {
				if opt.Strict {
					return MediaPrepResult{}, fmt.Errorf("读取引用消息: %w", err)
				}
				warn("引用消息获取失败", "agent", spec.Name, "session", m.Key(), "reply_id", m.ReplyID, "error", err)
				emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "引用消息获取失败", Detail: err.Error(), Meta: map[string]any{"reply_id": m.ReplyID}})
			} else {
				quote = &q
			}
		}
		if quote != nil {
			var combined []string
			var quotedImageCount int
			if cap.Vision {
				combined = append(append([]string(nil), quote.Images...), m.Images...)
				if len(combined) > 4 {
					if opt.Strict {
						return MediaPrepResult{}, &UserError{Message: "当前消息与引用消息合计最多支持 4 张图片"}
					}
					warn("消息与引用图片超过 4 张，仅保留前 4 张", "agent", spec.Name, "session", m.Key(), "total", len(combined))
					combined = combined[:4]
				}
				quotedImageCount = min(len(quote.Images), len(combined))
			}
			hasSender := quote.UserID != "" || quote.Name != ""
			if hasSender || quote.Text != "" || quote.Audio != "" || quotedImageCount > 0 {
				label := quote.Text
				if hasSender {
					label = "原发言者 " + senderIdentity(quote.Name, quote.UserID)
					if quote.Text != "" {
						label += "\n" + quote.Text
					}
				}
				if quote.Audio != "" {
					if cap.Audio && cfg.Tools.WebProvider != "" {
						src, err := resolveAudioViaTransport(ctx, opt.Transport, quote.Audio)
						if err != nil {
							if opt.Strict {
								return MediaPrepResult{}, &UserError{Message: "无法读取引用语音，请重新发送", Cause: err}
							}
							warn("引用语音解析失败", "agent", spec.Name, "session", m.Key(), "error", err)
							emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "引用语音解析失败", Detail: err.Error()})
							label += "\n[引用语音]"
						} else if transcript, trErr := cfg.transcribe(ctx, src); trErr != nil {
							if opt.Strict {
								return MediaPrepResult{}, &UserError{Message: "引用语音转写失败，请改发文字", Cause: trErr}
							}
							warn("引用语音转写失败", "agent", spec.Name, "session", m.Key(), "error", trErr)
							emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "引用语音转写失败", Detail: trErr.Error()})
							label += "\n[引用语音]"
						} else {
							emit(LogEvent{Source: logSource, Session: m.Key(), TaskID: opt.TaskID, Title: "引用语音转写", Detail: clip(transcript, 300)})
							label += "\n[引用语音转写]\n" + transcript
						}
					} else if opt.Strict && cap.Audio {
						return MediaPrepResult{}, &UserError{Message: "引用语音转写失败，请改发文字"}
					} else {
						label += "\n[引用语音]"
					}
				}
				if quotedImageCount > 0 {
					label += fmt.Sprintf("\n[引用图片 %d 张，附在本轮图片列表开头]", quotedImageCount)
				}
				m.Text = "[引用内容]\n" + label + "\n[当前发言]\n" + m.Text
			}
			if cap.Vision {
				m.Images = combined
			}
		}
	}

	var res MediaPrepResult

	// 2. Current audio transcription
	if m.Audio != "" {
		if cap.Audio {
			if cfg.Tools.WebProvider == "" {
				if opt.Strict {
					return MediaPrepResult{}, &UserError{Message: "语音转写失败，请改发文字"}
				}
				m.Text = appendSocialBlock(m.Text, "[语音]")
			} else {
				src, err := resolveAudioViaTransport(ctx, opt.Transport, m.Audio)
				if err != nil {
					if opt.Strict {
						return MediaPrepResult{}, &UserError{Message: "无法读取语音", Cause: err}
					}
					warn("语音解析失败", "agent", spec.Name, "session", m.Key(), "error", err)
					emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "语音解析失败", Detail: err.Error()})
					m.Text = appendSocialBlock(m.Text, "[语音]")
				} else if transcript, trErr := cfg.transcribe(ctx, src); trErr != nil {
					if opt.Strict {
						return MediaPrepResult{}, &UserError{Message: "语音转写失败，请改发文字", Cause: trErr}
					}
					warn("语音转写失败", "agent", spec.Name, "session", m.Key(), "error", trErr)
					emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "语音转写失败", Detail: trErr.Error()})
					m.Text = appendSocialBlock(m.Text, "[语音]")
				} else {
					res.AudioTranscript = transcript
					if !opt.Strict {
						emit(LogEvent{Source: logSource, Session: m.Key(), TaskID: opt.TaskID, Title: "语音转写", Detail: clip(transcript, 300)})
					}
					m.Text = appendSocialBlock(m.Text, "[语音转写]\n"+transcript)
				}
			}
		} else if !opt.Strict {
			m.Text = appendSocialBlock(m.Text, "[语音]")
		}
	}

	// 3. Vision / image resolution & routing
	if !cap.Vision {
		m.Images = nil
		res.Incoming = m
		return res, nil
	}

	if len(m.Images) > 0 {
		imgs := append([]string(nil), m.Images...)
		if len(imgs) > 4 {
			if opt.Strict {
				return MediaPrepResult{}, fmt.Errorf("每条消息最多支持 4 张图片")
			}
			imgs = imgs[:4]
		}
		if resolver, ok := opt.Transport.(ImageResolver); ok {
			var err error
			imgs, err = resolver.ResolveImages(ctx, imgs)
			if err != nil {
				if opt.Strict {
					return MediaPrepResult{}, fmt.Errorf("获取消息图片: %w", err)
				}
				warn("图片解析失败", "agent", spec.Name, "session", m.Key(), "error", err)
				emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "图片解析失败", Detail: err.Error()})
				m.Images = nil
				res.KeepHasImage = true
				res.Incoming = m
				return res, nil
			}
		}
		httpClient := opt.HTTP
		if httpClient == nil {
			httpClient = &http.Client{Timeout: 35 * time.Second}
		}
		prepared, err := prepareImageDataURIs(ctx, httpClient, imgs)
		if err != nil {
			if opt.Strict {
				return MediaPrepResult{}, err
			}
			warn("图片下载失败", "agent", spec.Name, "session", m.Key(), "error", err)
			emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "图片解析失败", Detail: err.Error()})
			m.Images = nil
			res.KeepHasImage = true
			res.Incoming = m
			return res, nil
		}
		res.ResolvedImages = prepared
	}

	runVision := func(vctx context.Context, trigger, question string) (string, error) {
		if len(res.ResolvedImages) == 0 {
			return "", fmt.Errorf("本轮没有图片")
		}
		v, ok := cfg.ChatProviders[cfg.Default.Vision.Provider]
		if !ok || strings.TrimSpace(cfg.Default.Vision.Model) == "" {
			return "", fmt.Errorf("未配置图片解读渠道")
		}
		if opt.Model == nil {
			return "", fmt.Errorf("缺少模型客户端")
		}
		vp := presetFor(v, ModelInfo{
			Provider: cfg.Default.Vision.Provider,
			Name:     cfg.Default.Vision.Model,
			ID:       stableModelID(cfg.Default.Vision.Provider, cfg.Default.Vision.Model),
		})
		mimes, totalBytes := describeImagesForLog(res.ResolvedImages)
		title := "触发识图（" + trigger + "）"
		if logSource == "social" {
			title = "触发社交识图"
		}
		emit(LogEvent{
			Source:  logSource,
			Session: m.Key(),
			TaskID:  opt.TaskID,
			Title:   title,
			Detail:  clip(question, 300),
			Meta: map[string]any{
				"trigger": trigger,
				"model":   vp.Provider + "/" + vp.Model,
				"images":  len(res.ResolvedImages),
				"mimes":   mimes,
				"bytes":   totalBytes,
			},
		})
		started := time.Now()
		visionCtx, cancel := context.WithTimeout(vctx, cfg.visionTimeout())
		text, hit, err := cachedVisionComplete(visionCtx, opt.Store, opt.Model, vp, cfg.VisionPrompt, question, res.ResolvedImages)
		cancel()
		elapsed := time.Since(started)
		if err != nil {
			lvl := "error"
			failTitle := "识图失败"
			if logSource == "social" {
				lvl = "warn"
				failTitle = "社交识图失败"
			}
			emit(LogEvent{
				Source:  logSource,
				Level:   lvl,
				Session: m.Key(),
				TaskID:  opt.TaskID,
				Title:   failTitle,
				Detail:  err.Error(),
				Meta: map[string]any{
					"trigger":    trigger,
					"model":      vp.Provider + "/" + vp.Model,
					"images":     len(res.ResolvedImages),
					"mimes":      mimes,
					"bytes":      totalBytes,
					"elapsed_ms": elapsed.Milliseconds(),
				},
			})
			return "", err
		}
		doneTitle := "识图完成"
		if logSource == "social" {
			doneTitle = "社交识图"
		}
		emit(LogEvent{
			Source:  logSource,
			Session: m.Key(),
			TaskID:  opt.TaskID,
			Title:   doneTitle,
			Detail:  text,
			Meta: map[string]any{
				"trigger":    trigger,
				"model":      vp.Provider + "/" + vp.Model,
				"images":     len(res.ResolvedImages),
				"mimes":      mimes,
				"bytes":      totalBytes,
				"cache_hit":  hit,
				"elapsed_ms": elapsed.Milliseconds(),
			},
		})
		return text, nil
	}
	res.VisionFn = func(vctx context.Context, question string) (string, error) {
		return runVision(vctx, "understand_image", question)
	}

	if len(res.ResolvedImages) > 0 {
		if cfg.UsesImageInterpreter(opt.Preset) {
			if !cfg.Default.Vision.Enabled() {
				if opt.Strict {
					if !spec.HasWorkspaceTools() || cfg.Tools.GenerationProvider == "" || cfg.Tools.SkillsDir == "" {
						return MediaPrepResult{}, &UserError{Message: "当前模型不支持图片，请切换视觉模型或配置图片解读渠道"}
					}
					m.Text = appendSocialBlock(m.Text, fmt.Sprintf("[本轮有 %d 张图片，未解读，不能推断图片内容。若用户要求编辑图片，使用 list_dir 查找 input-*，再调用 image-create-support；若要求识图，请提示切换视觉模型。]", len(res.ResolvedImages)))
					m.Images = nil
					res.KeepHasImage = true
				} else {
					emit(LogEvent{Source: logSource, Level: "warn", Session: m.Key(), TaskID: opt.TaskID, Title: "跳过识图（未配置 vision 渠道）", Meta: map[string]any{"images": len(res.ResolvedImages)}})
					m.Images = nil
					res.KeepHasImage = true
				}
			} else {
				desc, err := runVision(ctx, "auto", "请识别图片中的具体人物/角色/IP/地点/事件梗，完整提取画面文字，并结合用户问题提供高辨识度的视觉细节："+m.Text)
				if err != nil {
					if opt.Strict {
						return MediaPrepResult{}, &UserError{Message: "图片解读失败，请检查图片渠道或切换视觉模型", Cause: err}
					}
					warn("识图模型失败", "agent", spec.Name, "session", m.Key(), "error", err)
					m.Images = nil
					res.KeepHasImage = true
				} else {
					m.Text = appendSocialBlock(m.Text, "[图片解读]\n"+desc)
					m.Images = nil
					res.KeepHasImage = false
				}
			}
		} else {
			mimes, totalBytes := describeImagesForLog(res.ResolvedImages)
			title := "触发图片直传"
			if logSource == "social" {
				title = "触发社交图片直传"
			}
			emit(LogEvent{
				Source:  logSource,
				Session: m.Key(),
				TaskID:  opt.TaskID,
				Title:   title,
				Meta: map[string]any{
					"model":  opt.Preset.Provider + "/" + opt.Preset.Model,
					"images": len(res.ResolvedImages),
					"mimes":  mimes,
					"bytes":  totalBytes,
				},
			})
			m.Images = res.ResolvedImages
			res.DirectImages = res.ResolvedImages
			res.KeepHasImage = true
		}
	}

	res.Incoming = m
	return res, nil
}
