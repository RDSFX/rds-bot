package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const shortURLToolName = "short_url"

var urlExtractRe = regexp.MustCompile(`https?://[^\s"'<>\]\)]+`)

var fallbackShortURLs = struct {
	mu     sync.Mutex
	byCode map[string]string
	byURL  map[string]string
}{
	byCode: make(map[string]string),
	byURL:  make(map[string]string),
}

func registerShortURL(r *Registry) error {
	return r.Register(Tool{
		Definition: ToolFunction{
			Name:        shortURLToolName,
			Description: "URL 与短码双向转换工具。encode 支持单个 url 或批量 urls 转为短码（用于展示检索来源）；decode 将用户提供的短码还原为原始 URL。",
			Parameters: json.RawMessage(`{
  "type": "object",
  "properties": {
    "action": {
      "type": "string",
      "enum": ["encode", "decode"],
      "description": "encode：将 http/https 链接转为短码；decode：将短码还原为原始链接"
    },
    "url": {
      "type": "string",
      "description": "action 为 encode 时的单个 http/https URL"
    },
    "urls": {
      "type": "array",
      "items": {"type": "string"},
      "description": "action 为 encode 时的批量 http/https URL 列表（最多 20 个）"
    },
    "code": {
      "type": "string",
      "description": "action 为 decode 时必填，需还原的短码（如 u3f8a1c）"
    }
  },
  "required": ["action"],
  "additionalProperties": false
}`),
		},
		Timeout: 5 * time.Second,
		Execute: executeShortURL,
	})
}

func executeShortURL(ctx context.Context, b json.RawMessage) (ToolResult, error) {
	var args struct {
		Action string   `json:"action"`
		URL    string   `json:"url"`
		URLs   []string `json:"urls"`
		Code   string   `json:"code"`
	}
	if err := json.Unmarshal(b, &args); err != nil {
		return ToolResult{}, fmt.Errorf("short_url 参数必须是合法 JSON")
	}
	scope, hasScope := ctx.Value(recallKey{}).(recallScope)
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "encode":
		inputs := make([]string, 0, 1+len(args.URLs))
		if u := strings.TrimSpace(args.URL); u != "" {
			inputs = append(inputs, u)
		}
		for _, u := range args.URLs {
			if trimmed := strings.TrimSpace(u); trimmed != "" {
				inputs = append(inputs, trimmed)
			}
		}
		if len(inputs) == 0 {
			return ToolResult{}, fmt.Errorf("请提供有效的 http/https URL")
		}
		if len(inputs) > 20 {
			return ToolResult{}, fmt.Errorf("单次批量转换最多支持 20 个 URL")
		}
		seen := make(map[string]bool, len(inputs))
		lines := make([]string, 0, len(inputs))
		for _, rawURL := range inputs {
			if seen[rawURL] {
				continue
			}
			seen[rawURL] = true
			code, err := shortenURLWithScope(ctx, scope, hasScope, rawURL)
			if err != nil {
				return ToolResult{}, err
			}
			if len(inputs) == 1 {
				return ToolResult{Content: fmt.Sprintf("短码: %s\n原链接: %s", code, rawURL)}, nil
			}
			lines = append(lines, fmt.Sprintf("%s -> %s", code, rawURL))
		}
		return ToolResult{Content: strings.Join(lines, "\n")}, nil
	case "decode":
		code := strings.TrimSpace(args.Code)
		code = strings.TrimPrefix(code, "#")
		code = strings.TrimSpace(code)
		if code == "" {
			return ToolResult{}, fmt.Errorf("请提供需要还原的短码")
		}
		var rawURL string
		var err error
		if hasScope && scope.store != nil {
			rawURL, err = scope.store.ResolveShortCode(ctx, code)
		} else {
			rawURL, err = resolveShortCodeMemory(code)
		}
		if err != nil {
			return ToolResult{}, err
		}
		return ToolResult{Content: fmt.Sprintf("短码 %s 对应的原链接: %s", code, rawURL)}, nil
	default:
		return ToolResult{}, fmt.Errorf("action 必须是 encode 或 decode")
	}
}

func shortenURLWithScope(ctx context.Context, scope recallScope, hasScope bool, rawURL string) (string, error) {
	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return "", fmt.Errorf("请提供有效的 http/https URL: %s", rawURL)
	}
	if hasScope && scope.store != nil {
		return scope.store.ShortenURL(ctx, rawURL)
	}
	return shortenURLMemory(rawURL)
}

func enrichSearchWithShortCodes(ctx context.Context, result string) string {
	matches := urlExtractRe.FindAllString(result, -1)
	if len(matches) == 0 {
		return result
	}
	scope, hasScope := ctx.Value(recallKey{}).(recallScope)
	seen := make(map[string]bool, len(matches))
	var lines []string
	for _, m := range matches {
		u := strings.TrimRight(m, `.,;:!?'"`)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		code, err := shortenURLWithScope(ctx, scope, hasScope, u)
		if err != nil {
			continue
		}
		lines = append(lines, fmt.Sprintf("%s -> %s", code, u))
		if len(lines) >= 15 {
			break
		}
	}
	if len(lines) == 0 {
		return result
	}
	return result + "\n\n[可用短码]\n" + strings.Join(lines, "\n")
}

func shortenURLMemory(rawURL string) (string, error) {
	fallbackShortURLs.mu.Lock()
	defer fallbackShortURLs.mu.Unlock()
	if code, ok := fallbackShortURLs.byURL[rawURL]; ok {
		return code, nil
	}
	for attempt := 0; attempt < 8; attempt++ {
		input := rawURL
		if attempt > 0 {
			input = fmt.Sprintf("%s#%d", rawURL, attempt)
		}
		sum := sha256.Sum256([]byte(input))
		code := fmt.Sprintf("u%x", sum[:3])
		if prev, exists := fallbackShortURLs.byCode[code]; !exists || prev == rawURL {
			fallbackShortURLs.byCode[code] = rawURL
			fallbackShortURLs.byURL[rawURL] = code
			return code, nil
		}
	}
	return "", fmt.Errorf("生成短码冲突，请重试")
}

func resolveShortCodeMemory(code string) (string, error) {
	fallbackShortURLs.mu.Lock()
	defer fallbackShortURLs.mu.Unlock()
	rawURL, ok := fallbackShortURLs.byCode[code]
	if !ok {
		return "", fmt.Errorf("未找到短码 %s 对应的链接", code)
	}
	return rawURL, nil
}
