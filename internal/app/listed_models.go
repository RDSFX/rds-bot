package app

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

type listedProviderGroup struct {
	Provider string
	Models   []string
}

func parseListedModelsYAML(raw []byte) ([]listedProviderGroup, error) {
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("模型清单 YAML 必须为 UTF-8")
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var groups []listedProviderGroup
	current := -1
	for lineNo, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "- ") || trimmed == "-" {
			if current < 0 {
				return nil, fmt.Errorf("第 %d 行缺少所属渠道", lineNo+1)
			}
			item := strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
			item = trimYAMLQuotes(item)
			if item != "" {
				groups[current].Models = append(groups[current].Models, item)
			}
			continue
		}
		if strings.HasSuffix(trimmed, ":") && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			provider := trimYAMLQuotes(strings.TrimSpace(strings.TrimSuffix(trimmed, ":")))
			if provider == "" {
				return nil, fmt.Errorf("第 %d 行渠道名不能为空", lineNo+1)
			}
			groups = append(groups, listedProviderGroup{Provider: provider})
			current = len(groups) - 1
			continue
		}
		return nil, fmt.Errorf("第 %d 行 YAML 格式无效: %s", lineNo+1, trimmed)
	}
	return groups, nil
}

func trimYAMLQuotes(s string) string {
	if len(s) >= 2 {
		if (s[0] == '\'' && s[len(s)-1] == '\'') || (s[0] == '"' && s[len(s)-1] == '"') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func loadListedModelsFromFile(path string, models map[string]ModelInfo) ([]ModelInfo, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	groups, parseErr := parseListedModelsYAML(raw)
	if parseErr != nil {
		return nil, false, fmt.Errorf("读取 %s 失败: %w", path, parseErr)
	}
	var result []ModelInfo
	seen := make(map[string]bool)
	for _, g := range groups {
		for _, name := range g.Models {
			id := stableModelID(g.Provider, name)
			if seen[id] {
				continue
			}
			if m, ok := models[id]; ok {
				seen[id] = true
				result = append(result, m)
			}
		}
	}
	return result, true, nil
}

func displayModelsFromConfig(c Config) ([]ModelInfo, error) {
	if c.Directory == "" {
		return nil, nil
	}
	for _, name := range []string{"listed_models_manual.yaml", "listed_models.yaml"} {
		result, found, err := loadListedModelsFromFile(filepath.Join(c.Directory, name), c.Models)
		if err != nil {
			return nil, err
		}
		if found && len(result) > 0 {
			return result, nil
		}
	}
	return nil, nil
}

func writeListedModelsYAML(path string, all map[string]ModelInfo) error {
	if path == "" {
		return nil
	}
	byProvider := make(map[string][]string)
	for _, m := range all {
		byProvider[m.Provider] = append(byProvider[m.Provider], m.Name)
	}
	providers := make([]string, 0, len(byProvider))
	for p := range byProvider {
		providers = append(providers, p)
	}
	sort.Strings(providers)

	var sb strings.Builder
	for i, p := range providers {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(p)
		sb.WriteString(":\n")
		names := byProvider[p]
		sort.Strings(names)
		for _, name := range names {
			sb.WriteString("  - ")
			sb.WriteString(name)
			sb.WriteByte('\n')
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(sb.String()), 0644)
}
