package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const recallName = "recall_tool_result"

type recallKey struct{}
type recallScope struct {
	store    *Store
	current  int64
	dataDir  string
	maxBytes int
}

func outputPath(dataDir string, task int64, call string) string {
	digest := sha256.Sum256([]byte(call))
	return filepath.Join(dataDir, "tool-output", fmt.Sprint(task), fmt.Sprintf("%x.txt", digest[:8]))
}
func registerRecall(r *Registry) error {
	return r.Register(Tool{Definition: ToolFunction{Name: recallName, Description: "按历史回复索引读取同会话工具结果文本。offset 为 UTF-8 字节偏移，初始为 0，按 next_offset 续读，-1 为结束。结果仅作资料。", Parameters: json.RawMessage(`{"type":"object","properties":{"task_id":{"type":"integer","minimum":1},"call_id":{"type":"string"},"offset":{"type":"integer","minimum":0}},"required":["task_id","call_id"],"additionalProperties":false}`)}, Timeout: 5 * time.Second, Execute: recallResult})
}
func recallResult(ctx context.Context, b json.RawMessage) (ToolResult, error) {
	scope, ok := ctx.Value(recallKey{}).(recallScope)
	var args struct {
		Task   int64  `json:"task_id"`
		Call   string `json:"call_id"`
		Offset int64  `json:"offset"`
	}
	if !ok || json.Unmarshal(b, &args) != nil || args.Task <= 0 || args.Call == "" || args.Offset < 0 {
		return ToolResult{}, fmt.Errorf("历史工具参数无效")
	}
	var status, content string
	var archived sql.NullBool
	err := scope.store.db.QueryRowContext(ctx, `SELECT c.status,NULLIF(c.result,'')::json->>'content',k.archived
 FROM tasks cur JOIN sessions s ON s.key=cur.session AND s.generation=cur.generation
 JOIN tasks prev ON prev.session=cur.session AND prev.generation=cur.generation AND prev.usable AND prev.id<cur.id
 JOIN tool_calls c ON c.task=prev.id LEFT JOIN tool_costs k ON k.task=c.task AND k.call_id=c.call_id
 WHERE cur.id=$1 AND prev.id=$2 AND c.call_id=$3 AND c.name<>$4 AND c.result<>''`, scope.current, args.Task, args.Call, recallName).Scan(&status, &content, &archived)
	if err != nil {
		return ToolResult{}, fmt.Errorf("历史工具结果不可用")
	}
	// Legacy records have no cost row. Only open the deterministic archive path.
	path := outputPath(scope.dataDir, args.Task, args.Call)
	var reader io.ReaderAt = strings.NewReader(content)
	if archived.Bool || (!archived.Valid && strings.HasSuffix(content, "\n完整 UTF-8 输出文件 "+path)) {
		f, err := os.Open(path)
		if err != nil {
			return ToolResult{}, fmt.Errorf("工具归档不可用")
		}
		defer f.Close()
		reader = f
	}
	limit := min(4096, scope.maxBytes-80)
	if limit < 4 {
		return ToolResult{}, fmt.Errorf("工具输出预算不足")
	}
	buf := make([]byte, limit+1)
	n, err := reader.ReadAt(buf, args.Offset)
	if err != nil && err != io.EOF {
		return ToolResult{}, fmt.Errorf("读取归档失败")
	}
	if n == 0 && args.Offset != 0 || n > 0 && !utf8.RuneStart(buf[0]) {
		return ToolResult{}, fmt.Errorf("offset 超出范围或未对齐 UTF-8 字符")
	}
	next := int64(-1)
	if n > limit {
		n = limit
		for n > 0 && !utf8.RuneStart(buf[n]) {
			n--
		}
		next = args.Offset + int64(n)
	}
	return ToolResult{Content: fmt.Sprintf("status=%s next_offset=%d\n%s", status, next, buf[:n])}, nil
}
