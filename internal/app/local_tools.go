package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

type skill struct{ description, body, script string }

func loadSkills(dir string) (map[string]skill, error) {
	out := map[string]skill{}
	if dir == "" {
		return out, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(filepath.Join(path, "SKILL.md"))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		body := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n")
		header, _, ok := strings.Cut(strings.TrimPrefix(body, "---\n"), "\n---\n")
		if !ok || !utf8.Valid(data) || !strings.HasPrefix(body, "---\n") {
			return nil, fmt.Errorf("%s/SKILL.md 需要 UTF-8 和元数据", name)
		}
		var desc string
		for _, line := range strings.Split(header, "\n") {
			if strings.HasPrefix(line, "description:") {
				desc = strings.TrimSpace(strings.TrimPrefix(line, "description:"))
				if desc == ">-" {
					desc = ""
				}
			} else if strings.HasPrefix(line, "  ") {
				desc += strings.TrimSpace(line)
			}
		}
		if desc == "" {
			return nil, fmt.Errorf("%s 缺少 description", name)
		}
		script := map[string]string{"amap-usage": "pipeline.py", "bili-video-reader": "bili_reader.py", "image-create-support": "pipeline.py", "tea-master": "tea_master.py"}[name]
		if script != "" {
			script = filepath.Join(path, "scripts", script)
			if _, err = os.Stat(script); err != nil {
				return nil, err
			}
		}
		out[name] = skill{desc, body, script}
	}
	return out, nil
}
func registerLocal(r *Registry, c Config) error {
	skills, err := loadSkills(c.Tools.SkillsDir)
	if err != nil {
		return err
	}
	if len(skills) > 0 {
		var names []string
		for name, s := range skills {
			names = append(names, name+"："+s.description)
		}
		sort.Strings(names)
		err = addTool(r, "read_skill", "按需读取技能说明，调用技能前先阅读。\n"+strings.Join(names, "\n"), `{"type":"object","properties":{"name":{"type":"string"}},"required":["name"],"additionalProperties":false}`, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			var a struct{ Name string }
			if json.Unmarshal(b, &a) != nil || skills[a.Name].body == "" {
				return ToolResult{}, fmt.Errorf("未知技能")
			}
			return textResult(skills[a.Name].body, nil)
		})
		if err != nil {
			return err
		}
	}
	if !c.Tools.HostTools {
		return nil
	}
	for _, name := range []string{"list_dir", "read_file", "write_file", "run_command"} {
		desc := map[string]string{"list_dir": "列出任务目录，根目录用 .", "read_file": "读取任务目录的 UTF-8 文本", "write_file": "写入任务目录的 UTF-8 文本，attach 为 true 时发送文件", "run_command": "运行技能，skill 填技能名，args 只填脚本名之后的参数。当前图片可用 input-1.png 等（先 list_dir）。可用 attach 指定任务目录内要发送的文件列表。"}[name]
		schema := `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`
		if name == "write_file" {
			schema = `{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"},"attach":{"type":"boolean"}},"required":["path","content"],"additionalProperties":false}`
		}
		if name == "run_command" {
			properties := `"skill":{"type":"string"},"args":{"type":"array","items":{"type":"string"}},"attach":{"type":"array","items":{"type":"string"}}`
			if c.Tools.AllowShell {
				desc += " 或用 command 执行主机命令。"
				properties += `,"command":{"type":"string"}`
			}
			schema = `{"type":"object","properties":{` + properties + `},"additionalProperties":false}`
		}
		timeout := 120 * time.Second
		if name == "run_command" {
			// 生图等长耗时技能可能经历 120s 回源超时（HTTP 524）并触发缩图重试，
			// 将工具上限放宽至不低于本轮 turn_seconds（仍受整轮上下文时限约束）。
			timeout = max(timeout, time.Duration(c.Limits.TurnSeconds)*time.Second)
		}
		err = addToolWithTimeout(r, name, desc, schema, timeout, func(ctx context.Context, t *toolTask, b json.RawMessage) (ToolResult, error) {
			if err := t.workspace(c); err != nil {
				return ToolResult{}, err
			}
			root, err := os.OpenRoot(t.dir)
			if err != nil {
				return ToolResult{}, err
			}
			defer root.Close()
			if name == "run_command" {
				return runLocal(ctx, c, t, root, b, skills)
			}
			var a struct {
				Path    string
				Content *string
				Attach  bool
			}
			if json.Unmarshal(b, &a) != nil || !filepath.IsLocal(a.Path) {
				return ToolResult{}, fmt.Errorf("需要任务目录相对路径")
			}
			if name == "write_file" {
				if a.Content == nil {
					return ToolResult{}, fmt.Errorf("缺少 content")
				}
				if err = root.MkdirAll(filepath.Dir(a.Path), 0700); err != nil {
					return ToolResult{}, err
				}
				if err = root.WriteFile(a.Path, []byte(*a.Content), 0600); err != nil {
					return ToolResult{}, err
				}
				result := ToolResult{Content: "已写入 " + a.Path}
				if a.Attach {
					err = attachFiles(&result, t.dir, root, []string{a.Path})
				}
				return result, err
			}
			f, err := root.Open(a.Path)
			if err != nil {
				return ToolResult{}, err
			}
			defer f.Close()
			if name == "list_dir" {
				names, e := f.Readdirnames(500)
				if e != nil && e != io.EOF {
					return ToolResult{}, e
				}
				sort.Strings(names)
				return textResult(strings.Join(names, "\n"), nil)
			}
			data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
			if len(data) > 1<<20 || !utf8.Valid(data) {
				return ToolResult{}, fmt.Errorf("仅支持 1 MiB 内 UTF-8 文件")
			}
			return textResult(string(data), err)
		})
		if err != nil {
			return err
		}
	}
	return nil
}
func (t *toolTask) workspace(c Config) error {
	if t.dir != "" {
		return nil
	}
	parent := filepath.Join(c.DataDir, "workspaces")
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(parent, "task-*")
	if err != nil {
		return err
	}
	t.dir = dir
	for i, uri := range t.images {
		_, raw, ok := strings.Cut(uri, ",")
		if !ok {
			continue
		}
		data, e := base64.StdEncoding.DecodeString(raw)
		if e != nil {
			continue
		}
		ext := map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp", "image/gif": "gif"}[http.DetectContentType(data)]
		if ext == "" {
			continue
		}
		if err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("input-%d.%s", i+1, ext)), data, 0600); err != nil {
			return err
		}
	}
	return nil
}
func attachFiles(result *ToolResult, dir string, root *os.Root, paths []string) error {
	if len(paths) > 8 {
		return fmt.Errorf("附件最多 8 个")
	}
	for _, path := range paths {
		if filepath.IsAbs(path) {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			path = rel
		}
		if !filepath.IsLocal(path) {
			return fmt.Errorf("附件必须在任务目录内")
		}
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("仅允许普通文件")
		}
		kind := "file"
		switch strings.ToLower(filepath.Ext(path)) {
		case ".png", ".jpg", ".jpeg", ".gif", ".webp":
			kind = "image"
		}
		result.Attachments = append(result.Attachments, Attachment{Type: kind, URL: filepath.Join(dir, path), Name: filepath.Base(path)})
	}
	return nil
}

type boundedOutput struct{ buf bytes.Buffer }

func (w *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if left := 1<<20 - w.buf.Len(); left > 0 {
		w.buf.Write(p[:min(left, n)])
	}
	return n, nil
}
func runLocal(ctx context.Context, c Config, t *toolTask, root *os.Root, b json.RawMessage, skills map[string]skill) (ToolResult, error) {
	var a struct {
		Skill, Command string
		Args, Attach   []string
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return ToolResult{}, err
	}
	var cmd *exec.Cmd
	if a.Command != "" {
		if !c.Tools.AllowShell || a.Skill != "" {
			return ToolResult{}, fmt.Errorf("不允许该命令")
		}
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; $OutputEncoding=[Text.Encoding]::UTF8; $PSDefaultParameterValues['*:Encoding']='utf8'; "+a.Command)
		} else {
			cmd = exec.CommandContext(ctx, "sh", "-c", a.Command)
		}
	} else {
		script := skills[a.Skill].script
		if script == "" {
			return ToolResult{}, fmt.Errorf("未知技能入口")
		}
		for _, arg := range a.Args {
			_, value, hasValue := strings.Cut(arg, "=")
			if !hasValue || !strings.HasPrefix(arg, "--") {
				value = arg
			}
			if value != "" && (filepath.IsAbs(value) || filepath.VolumeName(value) != "" || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "\\") || strings.Contains("/"+strings.ReplaceAll(value, "\\", "/")+"/", "/../")) {
				return ToolResult{}, fmt.Errorf("技能参数请使用任务目录内的相对路径")
			}
		}
		cmd = exec.CommandContext(ctx, skillPython(c.Tools.SkillsDir), append([]string{"-X", "utf8", "-B", script}, a.Args...)...)
		cmd.Env = append(os.Environ(), "RDS_SKILLS_CONFIG="+filepath.Join(c.Directory, ".skills"))
		if a.Skill == "image-create-support" {
			if c.Tools.GenerationProvider == "" {
				return ToolResult{}, fmt.Errorf("请在 .skills/gpt_image_api.json 配置生图渠道")
			}
			p := c.ImageProviders[c.Tools.GenerationProvider]
			cmd.Env = append(cmd.Env, "RDS_IMAGE_URL="+p.BaseURL, "RDS_IMAGE_KEY="+p.pool.next(p.APIKey), "RDS_IMAGE_MODEL="+p.Model)
		}
	}
	cmd.Dir = t.dir
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr boundedOutput
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return ToolResult{}, ctx.Err()
	}
	output := strings.ToValidUTF8(stdout.buf.String(), "\uFFFD")
	if err != nil {
		return ToolResult{}, fmt.Errorf("%w %s", err, clip(strings.ToValidUTF8(stderr.buf.String()+output, "\uFFFD"), 2000))
	}
	if a.Skill == "image-create-support" && len(a.Attach) == 0 {
		var response struct{ Files []string }
		if json.Unmarshal(stdout.buf.Bytes(), &response) == nil {
			a.Attach = response.Files
		}
	}
	result := ToolResult{Content: output}
	if result.Content == "" {
		result.Content = "执行成功"
	}
	err = attachFiles(&result, t.dir, root, a.Attach)
	return result, err
}

func skillPython(dir string) string {
	executable := filepath.Join(dir, ".venv", "bin", "python")
	if runtime.GOOS == "windows" {
		executable = filepath.Join(dir, ".venv", "Scripts", "python.exe")
	}
	if info, err := os.Stat(executable); err == nil && !info.IsDir() {
		return executable
	}
	return "python"
}
