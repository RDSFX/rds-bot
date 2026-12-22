package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

type Incoming struct {
	SelfID  string   `json:"self_id"`
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	ChatID  string   `json:"chat_id"`
	UserID  string   `json:"user_id"`
	Name    string   `json:"name"`
	Text    string   `json:"text"`
	Audio   string   `json:"audio,omitempty"`
	Images  []string `json:"images,omitempty"`
	Mention bool     `json:"mention"`
	ReplyID string   `json:"reply_id,omitempty"`
}

func (m Incoming) Key() string    { return m.SelfID + ":" + m.Kind + ":" + m.ChatID }
func (m Incoming) Dedupe() string { return m.Key() + ":" + m.ID }

type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}
type Part struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}
type Message struct {
	Role       string     `json:"role"`
	Content    any        `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}
type Attachment struct {
	Type string `json:"type"`
	URL  string `json:"url"`
	Name string `json:"name,omitempty"`
}
type ToolResult struct {
	Content     string       `json:"content"`
	Attachments []Attachment `json:"attachments,omitempty"`
}
type QuotedMessage struct {
	UserID string
	Name   string
	Audio  string
	Text   string
	Images []string
	IsBot  bool
}
type Transport interface {
	Send(context.Context, Incoming, string, *Attachment) (string, error)
	Quote(context.Context, Incoming) (QuotedMessage, error)
}
type ImageResolver interface {
	ResolveImages(context.Context, []string) ([]string, error)
}
type DeliveryError struct {
	Unknown bool
	Err     error
}

func (e *DeliveryError) Error() string { return e.Err.Error() }
func (e *DeliveryError) Unwrap() error { return e.Err }
func textContent(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}
func contains(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}
func senderIdentity(name, userID string) string {
	identity, _ := json.Marshal(map[string]string{"name": name, "user_id": userID})
	return string(identity)
}
func userMessage(m Incoming) Message {
	text := fmt.Sprintf("发言者 %s\n%s", senderIdentity(m.Name, m.UserID), m.Text)
	if len(m.Images) == 0 {
		return Message{Role: "user", Content: text}
	}
	parts := []Part{{Type: "text", Text: text}}
	for _, u := range m.Images {
		parts = append(parts, Part{Type: "image_url", ImageURL: &ImageURL{URL: u, Detail: "low"}})
	}
	return Message{Role: "user", Content: parts}
}
func clip(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const suffix = "\n[内容已截取]"
	limit := maxBytes - len(suffix)
	if limit <= 0 {
		end := maxBytes
		for end > 0 && (s[end]&0xc0) == 0x80 {
			end--
		}
		return s[:end]
	}
	end := limit
	for end > 0 && (s[end]&0xc0) == 0x80 {
		end--
	}
	return s[:end] + suffix
}
func command(text string) (string, string) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return "", ""
	}
	return fields[0], strings.Join(fields[1:], " ")
}

type UserError struct {
	Message string
	Cause   error
}

func (e *UserError) Error() string {
	if e.Cause != nil {
		return e.Message + ": " + e.Cause.Error()
	}
	return e.Message
}
func (e *UserError) Unwrap() error { return e.Cause }
