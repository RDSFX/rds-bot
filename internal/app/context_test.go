package app

import (
	"context"
	"encoding/json"
	"fmt"

	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestCompactHistoryRecallAndCost(t *testing.T) {
	cfg := testConfig()
	cfg.DataDir = t.TempDir()
	cfg.Limits.ToolBytes = 5000
	s, err := OpenStore(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	newTask := func(m Incoming) int64 {
		g, _, err := s.Session(m.Key(), "one")
		if err != nil {
			t.Fatal(err)
		}
		id, ok, err := s.Receive(m, g)
		if !ok || err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := input("1", "first")
	id := newTask(first)
	tools := NewRegistry()
	if err := RegisterBuiltinTools(tools); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("图", 2100) + "END"
	if err := tools.Register(Tool{Definition: ToolFunction{Name: "sample", Parameters: json.RawMessage("{}")}, Timeout: time.Second, Execute: func(context.Context, json.RawMessage) (ToolResult, error) {
		return ToolResult{Content: body}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	args := fmt.Sprintf("{\"task_id\":%d,\"call_id\":\"a\"}", id)
	call := func(name, key, params string) Message {
		return Message{Role: "assistant", ToolCalls: []ToolCall{{Type: "function", ID: key, Function: FunctionCall{Name: name, Arguments: params}}}}
	}
	step := 0
	a := Agent{Config: cfg, Store: s, Tools: tools, Model: fakeModel{fn: func(_ context.Context, _ Preset, msg []Message) (Message, error) {
		step++
		switch step {
		case 1:
			return call("sample", "a", "{}"), nil
		case 2:
			if len(msg) != 4 || msg[3].Role != "tool" || !strings.Contains(textContent(msg[3].Content), "完整 UTF-8") {
				t.Fatal("current tool missing")
			}
		case 3:
			if len(msg) != 4 || !strings.Contains(textContent(msg[2].Content), "sample=\"a\"") || strings.Contains(textContent(msg[2].Content), "图") {
				t.Fatal("history not compact")
			}
			return call(recallName, "b", args), nil
		case 4:
			got := textContent(msg[len(msg)-1].Content)
			if !strings.Contains(got, "next_offset=4095") || !strings.HasSuffix(got, body[:4095]) || !utf8.ValidString(got) {
				t.Fatal("bad first page", clip(got, 100))
			}
		}
		return Message{Role: "assistant", Content: "answer"}, nil
	}}}
	run := func(id int64, m Incoming) {
		_, _, usable, err := a.Run(context.Background(), id, m, 1, Preset{})
		if err != nil || !usable {
			t.Fatal(err)
		}
		if err = s.Status(id, "completed", nil, true); err != nil {
			t.Fatal(err)
		}
	}
	run(id, first)
	second := input("2", "more")
	next := newTask(second)
	run(next, second)
	if step != 4 {
		t.Fatal(step)
	}
	var elapsed, arguments, output, budget int
	var archived bool
	if err := s.db.QueryRow("SELECT elapsed_us,argument_bytes,output_bytes,result_context_bytes,archived FROM tool_calls WHERE task_id=$1", id).Scan(&elapsed, &arguments, &output, &budget, &archived); err != nil || elapsed < 0 || arguments != 2 || output != len(body) || budget < 5000 || budget >= output || !archived {
		t.Fatal("wrong cost", err)
	}
	recall := func(current int64, offset int) (ToolResult, error) {
		ctx := context.WithValue(context.Background(), recallKey{}, recallScope{s, current, cfg.DataDir, 5000})
		return recallResult(ctx, []byte(fmt.Sprintf("{\"task_id\":%d,\"call_id\":\"a\",\"offset\":%d}", id, offset)))
	}
	tail, err := recall(next, 4095)
	if err != nil || tail.Content != "status=completed next_offset=-1\n"+body[4095:] {
		t.Fatal("bad last page", err)
	}
	if _, err = recall(next, 1); err == nil {
		t.Fatal("split rune")
	}
	other := input("3", "other")
	other.ChatID = "other"
	if _, err = recall(newTask(other), 0); err == nil {
		t.Fatal("cross chat")
	}
	if _, err = s.Reset(first.Key()); err != nil {
		t.Fatal(err)
	}
	if _, err = recall(next, 0); err == nil {
		t.Fatal("stale generation")
	}
	if _, err = recall(newTask(input("4", "new")), 0); err == nil {
		t.Fatal("cross generation")
	}
}

func TestContextBudgetWithLargeToolResults(t *testing.T) {
	limits := testConfig().Limits
	tools := NewRegistry()
	if err := RegisterBuiltinTools(tools); err != nil {
		t.Fatal(err)
	}
	current := []Message{{Role: "user", Content: strings.Repeat("u", limits.InputBytes)}}
	for i := 0; i < 6; i++ {
		id := fmt.Sprintf("call_%d", i)
		call := ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: "sample", Arguments: "{}"}}
		current = append(current, Message{Role: "assistant", ToolCalls: []ToolCall{call}}, Message{Role: "tool", ToolCallID: id, Content: strings.Repeat("a", limits.ToolBytes)})
	}
	history := [][]Message{{{Role: "user", Content: "previous"}, {Role: "assistant", Content: strings.Repeat("b", 8192)}}}
	msgs, err := buildContext("system", history, current, tools.Definitions(), limits.ContextBytes)
	if err != nil || len(msgs) != 1+2+len(current) {
		t.Fatalf("expected prior round and all calls, got %d messages: %v", len(msgs), err)
	}
}
