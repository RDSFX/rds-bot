package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

type Preset struct {
	pool     *keyPool
	ID       string `json:"id"`
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
	APIKey   string `json:"api_key"`
	Model    string `json:"model"`
}
type ModelInfo struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Name     string `json:"name"`
	Object   string `json:"object,omitempty"`
	OwnedBy  string `json:"owned_by,omitempty"`
}
type ProviderConfig struct {
	BaseURL string   `json:"base_url"`
	APIKey  string   `json:"api_key"`
	APIKeys []string `json:"api_keys,omitempty"`
	pool    *keyPool
}
type ImageProviderConfig struct {
	ProviderConfig
	Model string `json:"model"`
}

type keyPool struct {
	keys   []string
	cursor *atomic.Uint64
}

func (pool *keyPool) next(single string) string {
	if pool == nil {
		return single
	}
	return pool.keys[(pool.cursor.Add(1)-1)%uint64(len(pool.keys))]
}

type DefaultImage struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

func (d DefaultImage) Enabled() bool {
	return d.Provider != "" || d.Model != ""
}

type DefaultChannels struct {
	Chat   string       `json:"chat"`
	Vision DefaultImage `json:"vision"`
}
type NoVisionModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}
type ToolSettings struct {
	WebProvider        string `json:"web_provider"`
	SkillsDir          string `json:"skills_dir"`
	HostTools          bool   `json:"host_tools"`
	AllowShell         bool   `json:"allow_shell"`
	GenerationProvider string `json:"-"`
}
type Config struct {
	Interaction    InteractionConfig `json:"-"`
	Tools          ToolSettings      `json:"-"`
	chatCursors    *sync.Map         // 渠道名 -> *atomic.Uint64，刷新配置时保留轮询位置
	Directory      string
	Database       string `json:"database"`
	PasswordFile   string `json:"password_file"`
	DataDir        string `json:"data_dir"`
	LogAddr        string `json:"log_addr"`
	SystemPrompt   string `json:"-"`
	VisionPrompt   string `json:"-"`
	DefaultModelID string `json:"-"`
	ProvidersDir   string
	ChatProviders  map[string]ProviderConfig
	ImageProviders map[string]ImageProviderConfig
	NoVisionModels []NoVisionModel
	Default        DefaultChannels
	Models         map[string]ModelInfo
	Presets        map[string]Preset
	OneBot         struct {
		URL         string `json:"url"`
		AccessToken string `json:"access_token"`
	} `json:"onebot"`
	Access struct {
		Private bool     `json:"private"`
		Groups  []string `json:"groups"`
		Users   []string `json:"users"`
		Admins  []string `json:"admins"`
	} `json:"access"`
	Limits struct {
		Concurrency     int `json:"concurrency"`
		Queue           int `json:"queue_per_session"`
		Pending         int `json:"pending"`
		Sessions        int `json:"sessions"`
		TurnSeconds     int `json:"turn_seconds"`
		RequestSeconds  int `json:"request_seconds"`
		VisionSeconds   int `json:"vision_seconds"`
		Steps           int `json:"steps"`
		InputBytes      int `json:"input_bytes"`
		ToolBytes       int `json:"tool_bytes"`
		ContextBytes    int `json:"context_bytes"`
		ReplyChunkChars int `json:"reply_chunk_chars"`
	} `json:"limits"`
}
type providerCache struct {
	FetchedAt time.Time   `json:"fetched_at"`
	Models    []ModelInfo `json:"models"`
}

func decodeFile(path string, target any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !utf8.Valid(b) {
		return fmt.Errorf("%s 必须为 UTF-8", path)
	}
	d := json.NewDecoder(strings.NewReader(strings.TrimPrefix(string(b), "\ufeff")))
	d.DisallowUnknownFields()
	if err = d.Decode(target); err != nil {
		return fmt.Errorf("读取 %s: %w", path, err)
	}
	if err = d.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s 包含多余 JSON 内容", path)
	}
	return nil
}
func LoadConfig(directory string) (Config, error) {
	var c Config
	c.chatCursors = new(sync.Map)
	absolute, err := filepath.Abs(directory)
	if err != nil {
		return c, err
	}
	c.Directory = absolute
	c.ProvidersDir = filepath.Join(absolute, ".provider")
	chatDir := filepath.Join(c.ProvidersDir, ".chat")
	imageDir := filepath.Join(c.ProvidersDir, ".image")
	c.Models = map[string]ModelInfo{}
	c.Presets = map[string]Preset{}
	c.ChatProviders = map[string]ProviderConfig{}
	c.ImageProviders = map[string]ImageProviderConfig{}
	if err = os.MkdirAll(filepath.Join(c.ProvidersDir, ".cache"), 0700); err != nil {
		return c, err
	}
	if err = decodeFile(filepath.Join(absolute, "app.json"), &c); err != nil {
		return c, err
	}
	if err = decodeFile(filepath.Join(absolute, "onebot.json"), &c.OneBot); err != nil {
		return c, err
	}
	if err = decodeFile(filepath.Join(absolute, "access.json"), &c.Access); err != nil {
		return c, err
	}
	if err = decodeFile(filepath.Join(absolute, "limits.json"), &c.Limits); err != nil {
		return c, err
	}
	promptPath := filepath.Join(absolute, "system_prompt.md")
	if data, e := os.ReadFile(promptPath); e == nil {
		if !utf8.Valid(data) {
			return c, fmt.Errorf("%s 必须为 UTF-8", promptPath)
		}
		c.SystemPrompt = strings.TrimPrefix(string(data), "\ufeff")
	} else if !os.IsNotExist(e) {
		return c, e
	}
	visionPromptPath := filepath.Join(absolute, "vision_prompt.md")
	if data, e := os.ReadFile(visionPromptPath); e == nil {
		if !utf8.Valid(data) {
			return c, fmt.Errorf("%s 必须为 UTF-8", visionPromptPath)
		}
		c.VisionPrompt = strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff"))
	} else if !os.IsNotExist(e) {
		return c, e
	}
	if c.DataDir == "" {
		c.DataDir = "data"
	}
	if !filepath.IsAbs(c.DataDir) {
		c.DataDir = filepath.Join(absolute, c.DataDir)
	}
	c.LogAddr = strings.TrimSpace(c.LogAddr)
	if c.LogAddr == "" {
		c.LogAddr = "127.0.0.1:18080"
	}
	if c.LogAddr != "off" {
		if _, _, err := net.SplitHostPort(c.LogAddr); err != nil {
			return c, fmt.Errorf("app.json log_addr 需要 host:port 或 off: %w", err)
		}
	}
	u, err := url.Parse(c.Database)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() == "" || len(u.Path) < 2 || u.User.Username() == "" {
		return c, fmt.Errorf("app.json database 需要 PostgreSQL 连接 URL（包含用户名、主机和库名）")
	}
	if c.PasswordFile != "" {
		path := c.PasswordFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(absolute, path)
		}
		raw, e := os.ReadFile(path)
		if e != nil {
			return c, e
		}
		password := strings.TrimSpace(strings.TrimPrefix(string(raw), "\ufeff"))
		if !utf8.Valid(raw) || password == "" {
			return c, fmt.Errorf("数据库密码文件需要非空 UTF-8 文本")
		}
		u.User = url.UserPassword(u.User.Username(), password)
		c.Database = u.String()
	}
	defaultPath := filepath.Join(c.ProvidersDir, "default.json")
	if err = decodeFile(defaultPath, &c.Default); err != nil {
		return c, err
	}
	noVisionPath := filepath.Join(c.ProvidersDir, "no_vision_models.json")
	if err = decodeFile(noVisionPath, &c.NoVisionModels); err != nil && !os.IsNotExist(err) {
		return c, err
	}
	seenNoVision := make(map[string]bool, len(c.NoVisionModels))
	for _, item := range c.NoVisionModels {
		if item.Provider == "" || item.Model == "" {
			return c, fmt.Errorf("no_vision_models.json 中 provider 和 model 必须非空")
		}
		key := item.Provider + "\n" + item.Model
		if seenNoVision[key] {
			return c, fmt.Errorf("no_vision_models.json 中模型重复 %s/%s", item.Provider, item.Model)
		}
		seenNoVision[key] = true
	}
	entries, err := os.ReadDir(chatDir)
	if err != nil {
		return c, err
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.ToLower(filepath.Ext(entry.Name())) != ".json" {
			continue
		}
		var p ProviderConfig
		path := filepath.Join(chatDir, entry.Name())
		if err = decodeFile(path, &p); err != nil {
			return c, err
		}
		name := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if err = p.prepare(name, c.chatCursors); err != nil {
			return c, fmt.Errorf("供应商 %s: %w", name, err)
		}
		if _, exists := c.ChatProviders[name]; exists {
			return c, fmt.Errorf("供应商重复 %s", name)
		}
		c.ChatProviders[name] = p
	}
	imageEntries, err := os.ReadDir(imageDir)
	if err != nil && !os.IsNotExist(err) {
		return c, err
	}
	if os.IsNotExist(err) {
		imageEntries = nil
	}
	for _, entry := range imageEntries {
		if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			continue
		}
		var p ImageProviderConfig
		path := filepath.Join(imageDir, entry.Name())
		if err = decodeFile(path, &p); err != nil {
			return c, err
		}
		name := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		if err = p.prepare(name, nil); err != nil {
			return c, fmt.Errorf("图片解读渠道 %s: %w", name, err)
		}
		if p.Model == "" {
			return c, fmt.Errorf("图片解读渠道 %s 必须配置 model", name)
		}
		c.ImageProviders[name] = p
	}
	if c.Default.Chat != "" {
		if _, ok := c.ChatProviders[c.Default.Chat]; !ok {
			return c, fmt.Errorf("default.json 的 chat 未找到聊天渠道 %s", c.Default.Chat)
		}
	}
	if c.Default.Vision.Enabled() {
		if _, ok := c.ChatProviders[c.Default.Vision.Provider]; !ok || strings.TrimSpace(c.Default.Vision.Model) == "" {
			return c, fmt.Errorf("default.json 的 vision 需要有效的聊天渠道 provider 和 model")
		}
	}
	for _, item := range c.NoVisionModels {
		if _, ok := c.ChatProviders[item.Provider]; !ok {
			return c, fmt.Errorf("no_vision_models.json 引用了未知聊天渠道 %s", item.Provider)
		}
	}
	names := make([]string, 0, len(c.ChatProviders))
	for name := range c.ChatProviders {
		names = append(names, name)
	}
	sort.Strings(names)
	modelNamesByID := map[string]string{}
	for _, name := range names {
		provider := c.ChatProviders[name]
		cache, cacheErr := loadProviderCache(c.ProvidersDir, "chat-"+name)
		if cacheErr == nil {
			for _, model := range cache.Models {
				if model.Provider != name || model.Name == "" || model.ID != stableModelID(name, model.Name) {
					continue
				}
				if prior, exists := modelNamesByID[model.ID]; exists && prior != model.Name {
					return c, fmt.Errorf("供应商 %s 存在模型 ID 冲突", name)
				}
				modelNamesByID[model.ID] = model.Name
				c.Models[model.ID] = model
				c.Presets[model.ID] = presetFor(provider, model)
			}
		}
	}
	if len(c.ChatProviders) == 0 {
		return c, fmt.Errorf("%s 下没有聊天渠道 JSON 配置", chatDir)
	}

	if c.OneBot.URL != "" {
		u, e := url.Parse(c.OneBot.URL)
		if e != nil || u.Host == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
			return c, fmt.Errorf("onebot.json url 必须是 WebSocket 地址")
		}
	}
	defaults := []struct {
		value    *int
		fallback int
	}{{&c.Limits.Concurrency, 4}, {&c.Limits.Queue, 8}, {&c.Limits.Pending, 128}, {&c.Limits.Sessions, 64}, {&c.Limits.TurnSeconds, 180}, {&c.Limits.RequestSeconds, 60}, {&c.Limits.VisionSeconds, 90}, {&c.Limits.Steps, 8}, {&c.Limits.InputBytes, 16000}, {&c.Limits.ToolBytes, 16000}, {&c.Limits.ContextBytes, 128 * 1024}, {&c.Limits.ReplyChunkChars, 500}}
	for _, d := range defaults {
		if *d.value == 0 {
			*d.value = d.fallback
		}
		if *d.value < 1 {
			return c, fmt.Errorf("limits 中所有值必须为正整数")
		}
	}
	if err = decodeFile(filepath.Join(absolute, "tools.json"), &c.Tools); err != nil && !os.IsNotExist(err) {
		return c, err
	}
	if name := c.Tools.WebProvider; name != "" {
		if _, ok := c.ChatProviders[name]; !ok {
			return c, fmt.Errorf("未知 web_provider %s", name)
		}
	}
	var imageSkill struct {
		Provider string `json:"provider"`
	}
	skillPath := filepath.Join(absolute, ".skills", "gpt_image_api.json")
	if err = decodeFile(skillPath, &imageSkill); err == nil {
		if _, ok := c.ImageProviders[imageSkill.Provider]; !ok {
			return c, fmt.Errorf("%s 引用了未知的生图渠道 %q", skillPath, imageSkill.Provider)
		}
		c.Tools.GenerationProvider = imageSkill.Provider
	} else if !os.IsNotExist(err) {
		return c, err
	}
	if dir := c.Tools.SkillsDir; dir != "" && !filepath.IsAbs(dir) {
		c.Tools.SkillsDir = filepath.Join(absolute, dir)
	}
	c.DefaultModelID = chooseDefaultModel(c.Models, c.Default.Chat)
	if len(c.SystemPrompt) > c.Limits.InputBytes {
		return c, fmt.Errorf("系统提示词过长")
	}
	err = c.loadInteraction()
	return c, err
}
func (p *ProviderConfig) prepare(name string, cursors *sync.Map) error {
	if name == "" {
		return fmt.Errorf("渠道文件名不能为空")
	}
	u, e := url.Parse(p.BaseURL)
	if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("base_url 必须是 HTTP(S) URL")
	}
	if p.APIKeys == nil {
		return nil
	}
	if p.APIKey != "" || len(p.APIKeys) == 0 {
		return fmt.Errorf("api_keys 必须为非空数组，且不能与 api_key 同时使用")
	}
	seen := map[string]bool{}
	for i, key := range p.APIKeys {
		key = strings.TrimSpace(key)
		if key == "" || seen[key] || strings.ContainsAny(key, "\r\n") {
			return fmt.Errorf("api_keys[%d] 为空、重复或包含换行", i)
		}
		seen[key] = true
		p.APIKeys[i] = key
	}
	cursor := new(atomic.Uint64)
	if cursors != nil {
		value, _ := cursors.LoadOrStore(name, cursor)
		cursor = value.(*atomic.Uint64)
	}
	p.pool = &keyPool{keys: p.APIKeys, cursor: cursor}
	return nil
}
func stableModelID(provider, name string) string {
	sum := sha256.Sum256([]byte(provider + "\n" + name))
	return hex.EncodeToString(sum[:8])
}
func presetFor(p ProviderConfig, m ModelInfo) Preset {
	return Preset{ID: m.ID, Provider: m.Provider, BaseURL: p.BaseURL, APIKey: p.APIKey, pool: p.pool, Model: m.Name}
}
func loadProviderCache(dir, name string) (providerCache, error) {
	var cache providerCache
	err := decodeFile(filepath.Join(dir, ".cache", name+".json"), &cache)
	return cache, err
}
func (c Config) RefreshProvider(ctx context.Context, name string, client *http.Client) (int, error) {
	path := filepath.Join(c.ProvidersDir, ".chat", name+".json")
	var p ProviderConfig
	if err := decodeFile(path, &p); err != nil {
		return 0, err
	}
	if err := p.prepare(name, c.chatCursors); err != nil {
		return 0, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.BaseURL, "/")+"/models", nil)
	if err != nil {
		return 0, err
	}
	if key := p.pool.next(p.APIKey); key != "" {
		request.Header.Set("Authorization", "Bearer "+key)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4*1024*1024+1))
	if err != nil {
		return 0, err
	}
	if len(body) > 4*1024*1024 {
		return 0, fmt.Errorf("模型列表超过 4 MiB")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return 0, fmt.Errorf("供应商 %s 返回 HTTP %d: %s", name, response.StatusCode, string(body))
	}
	var result struct {
		Data []struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err = json.Unmarshal(body, &result); err != nil {
		return 0, err
	}
	models := make([]ModelInfo, 0, len(result.Data))
	seen := map[string]bool{}
	for _, item := range result.Data {
		if item.ID == "" || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		models = append(models, ModelInfo{ID: stableModelID(name, item.ID), Provider: name, Name: item.ID, Object: item.Object, OwnedBy: item.OwnedBy})
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Name < models[j].Name })
	if len(models) == 0 {
		return 0, fmt.Errorf("供应商 %s 没有返回模型", name)
	}
	cache := providerCache{FetchedAt: time.Now().UTC(), Models: models}
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return 0, err
	}
	cacheDir := filepath.Join(c.ProvidersDir, ".cache")
	if err = os.MkdirAll(cacheDir, 0700); err != nil {
		return 0, err
	}
	temp, err := os.CreateTemp(cacheDir, name+"-*.tmp")
	if err != nil {
		return 0, err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if _, err = temp.Write(append(data, '\n')); err != nil {
		temp.Close()
		return 0, err
	}
	if err = temp.Sync(); err != nil {
		temp.Close()
		return 0, err
	}
	if err = temp.Close(); err != nil {
		return 0, err
	}
	if err = replaceCacheFile(tempName, filepath.Join(cacheDir, "chat-"+name+".json")); err != nil {
		return 0, err
	}
	return len(models), nil
}

func (c Config) ProviderNames() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(c.ProvidersDir, ".chat"))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0)
	for _, entry := range entries {
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			names = append(names, strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name())))
		}
	}
	sort.Strings(names)
	return names, nil
}
func (c Config) LoadCachedProviderConfig(name string) (ProviderConfig, map[string]ModelInfo, map[string]Preset, error) {
	var p ProviderConfig
	if err := decodeFile(filepath.Join(c.ProvidersDir, ".chat", name+".json"), &p); err != nil {
		return p, nil, nil, err
	}
	if err := p.prepare(name, c.chatCursors); err != nil {
		return p, nil, nil, err
	}
	cache, err := loadProviderCache(c.ProvidersDir, "chat-"+name)
	if err != nil {
		return p, nil, nil, err
	}
	models := map[string]ModelInfo{}
	presets := map[string]Preset{}
	for _, model := range cache.Models {
		if model.Provider != name || model.Name == "" || model.ID != stableModelID(name, model.Name) {
			continue
		}
		models[model.ID] = model
		presets[model.ID] = presetFor(p, model)
	}
	return p, models, presets, nil
}
func (c Config) LoadCachedProvider(name string) (map[string]ModelInfo, map[string]Preset, error) {
	_, models, presets, err := c.LoadCachedProviderConfig(name)
	return models, presets, err
}

func chooseDefaultModel(models map[string]ModelInfo, provider ...string) string {
	ids := make([]string, 0, len(models))
	for id := range models {
		if len(provider) > 0 && provider[0] != "" && models[id].Provider != provider[0] {
			continue
		}
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := models[ids[i]], models[ids[j]]
		if a.Provider == b.Provider {
			return a.Name < b.Name
		}
		return a.Provider < b.Provider
	})
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

func (c Config) visionTimeout() time.Duration {
	if c.Limits.VisionSeconds > 0 {
		return time.Duration(c.Limits.VisionSeconds) * time.Second
	}
	return 90 * time.Second
}

func (c Config) UsesImageInterpreter(p Preset) bool {
	for _, model := range c.NoVisionModels {
		if model.Provider == p.Provider && model.Model == p.Model {
			return true
		}
	}
	return false
}
