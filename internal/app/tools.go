package app

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"
)

type ToolDefinition struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}
type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}
type Tool struct {
	Definition ToolFunction
	Timeout    time.Duration
	Execute    func(context.Context, json.RawMessage) (ToolResult, error)
}

// Registry is configured before the bot starts. Tools validate their own arguments.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

func NewRegistry() *Registry { return &Registry{tools: make(map[string]Tool)} }
func (r *Registry) Register(t Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.Definition.Name == "" || t.Execute == nil || t.Timeout <= 0 || !json.Valid(t.Definition.Parameters) {
		return fmt.Errorf("工具定义不完整")
	}
	if _, ok := r.tools[t.Definition.Name]; ok {
		return fmt.Errorf("工具名称重复 %s", t.Definition.Name)
	}
	r.tools[t.Definition.Name] = t
	return nil
}
func (r *Registry) Definitions() []ToolDefinition {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.tools))
	for name := range r.tools {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ToolDefinition, 0, len(names))
	for _, name := range names {
		out = append(out, ToolDefinition{Type: "function", Function: r.tools[name].Definition})
	}
	return out
}
func (r *Registry) Execute(ctx context.Context, c ToolCall) (result ToolResult, err error) {
	r.mu.RLock()
	t, ok := r.tools[c.Function.Name]
	r.mu.RUnlock()
	if !ok {
		return result, fmt.Errorf("未知工具 %s", c.Function.Name)
	}
	if !json.Valid([]byte(c.Function.Arguments)) {
		return result, fmt.Errorf("工具参数必须是 JSON")
	}
	callCtx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()
	// Tools must honor context cancellation. Keeping execution synchronous prevents detached side effects.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("工具异常 %v", p)
		}
	}()
	result, err = t.Execute(callCtx, json.RawMessage(c.Function.Arguments))
	if err == nil && callCtx.Err() != nil {
		err = callCtx.Err()
	}
	return result, err
}
func registerCurrentTime(r *Registry) error {
	return r.Register(Tool{
		Definition: ToolFunction{Name: "current_time", Description: "查询指定 IANA 时区的当前日期和时间。", Parameters: json.RawMessage(`{"type":"object","properties":{"timezone":{"type":"string","description":"IANA 时区，例如 Asia/Shanghai"}},"required":["timezone"],"additionalProperties":false}`)},
		Timeout:    time.Second,
		Execute: func(ctx context.Context, args json.RawMessage) (ToolResult, error) {
			var v struct {
				Timezone string `json:"timezone"`
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal(args, &object); err != nil || len(object) != 1 {
				return ToolResult{}, fmt.Errorf("只接受 timezone 参数")
			}
			if err := json.Unmarshal(args, &v); err != nil || v.Timezone == "" {
				return ToolResult{}, fmt.Errorf("timezone 必须是非空字符串")
			}
			location, err := time.LoadLocation(v.Timezone)
			if err != nil {
				return ToolResult{}, err
			}
			return ToolResult{Content: time.Now().In(location).Format(time.RFC3339)}, ctx.Err()
		},
	})
}

func RegisterBuiltinTools(r *Registry) error {
	if err := registerRecall(r); err != nil {
		return err
	}
	if err := registerShortURL(r); err != nil {
		return err
	}
	return registerCurrentTime(r)
}
