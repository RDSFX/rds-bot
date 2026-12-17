package app

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Conservative byte-based budgeting includes JSON overhead and extra image allowance.
func messageCost(m Message) int {
	b, _ := json.Marshal(m)
	cost := len(b) + 16
	var parts []Part
	raw, _ := json.Marshal(m.Content)
	if json.Unmarshal(raw, &parts) == nil {
		for _, part := range parts {
			if part.ImageURL != nil {
				cost -= len(part.ImageURL.URL)
				cost += 2048
			}
		}
	}
	return cost
}

// projectHistory keeps the transcript intact in PostgreSQL. Only paired results
// are indexed, so cancelled calls that never ran have no recall handle.
func projectHistory(rounds []storedRound) [][]Message {
	var out [][]Message
	for _, round := range rounds {
		messages := round.messages
		if len(messages) < 2 {
			continue
		}
		user, final := messages[0], messages[len(messages)-1]
		if user.Role != "user" || final.Role != "assistant" || len(final.ToolCalls) != 0 {
			continue
		}
		if _, ok := user.Content.(string); !ok {
			raw, _ := json.Marshal(user.Content)
			var parts []Part
			if json.Unmarshal(raw, &parts) == nil {
				var text []string
				for _, part := range parts {
					switch part.Type {
					case "text":
						text = append(text, part.Text)
					case "image_url":
						text = append(text, "[历史图片]")
					}
				}
				user.Content = strings.Join(text, "\n")
			}
		}
		var refs []string
		for _, m := range messages {
			for _, call := range m.ToolCalls {
				if call.Function.Name != recallName && round.recorded[call.ID] {
					refs = append(refs, fmt.Sprintf("%s=%q", call.Function.Name, call.ID))
				}
			}
		}
		if len(refs) > 0 {
			final.Content = fmt.Sprintf("%s\n[可回溯 task_id=%d 工具=call_id %s]", textContent(final.Content), round.id, strings.Join(refs, " "))
		}
		out = append(out, []Message{user, final})
	}
	return out
}

func buildContext(system string, history [][]Message, current []Message, tools []ToolDefinition, byteBudget int) ([]Message, error) {
	base := Message{Role: "system", Content: system}
	budget := byteBudget
	definition, _ := json.Marshal(tools)
	cost := messageCost(base) + len(definition) + 64
	for _, m := range current {
		cost += messageCost(m)
	}
	if cost > budget {
		return nil, &UserError{Message: "当前轮次超过本地 context_bytes 上限，请缩短输入或调整 limits.json"}
	}
	start := len(history)
	for start > 0 {
		next := 0
		for _, m := range history[start-1] {
			next += messageCost(m)
		}
		if cost+next > budget {
			break
		}
		cost += next
		start--
	}
	out := []Message{base}
	for _, round := range history[start:] {
		out = append(out, round...)
	}
	out = append(out, current...)
	return out, nil
}
