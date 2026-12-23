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

type skill struct {
	description string
	body        string
	script      string
	dir         string
	assets      []string
}

const (
	maxSkillAssetFiles = 64
	maxSkillAssetBytes = 20 * 1024 * 1024
)

func collectSkillAssets(skillDir string) ([]string, error) {
	assetsDir := filepath.Join(skillDir, "assets")
	info, err := os.Stat(assetsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, nil
	}
	var out []string
	err = filepath.WalkDir(assetsDir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if len(out) >= maxSkillAssetFiles {
			return nil
		}
		fi, err := d.Info()
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxSkillAssetBytes {
			return nil
		}
		rel, err := filepath.Rel(skillDir, p)
		if err != nil || !filepath.IsLocal(rel) {
			return nil
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

func discoverSkillScript(skillDir, name string) (string, error) {
	known := map[string]string{
		"amap-usage":           "pipeline.py",
		"bili-video-reader":    "bili_reader.py",
		"image-create-support": "pipeline.py",
		"tea-master":           "tea_master.py",
	}[name]
	if known != "" {
		script := filepath.Join(skillDir, "scripts", known)
		if _, err := os.Stat(script); err != nil {
			return "", err
		}
		return script, nil
	}
	scriptsDir := filepath.Join(skillDir, "scripts")
	entries, err := os.ReadDir(scriptsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	var candidates []string
	byBase := make(map[string]string)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		fn := entry.Name()
		lower := strings.ToLower(fn)
		if strings.HasSuffix(lower, ".py") && !strings.HasPrefix(fn, "_") {
			full := filepath.Join(scriptsDir, fn)
			candidates = append(candidates, full)
			byBase[lower] = full
		}
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	if len(candidates) > 1 {
		underscored := strings.ToLower(strings.ReplaceAll(name, "-", "_")) + ".py"
		for _, preferred := range []string{"pipeline.py", "main.py", "run.py", underscored} {
			if full, ok := byBase[preferred]; ok {
				return full, nil
			}
		}
	}
	return "", nil
}

func stageSkillAssets(c Config, t *toolTask, s skill) ([]string, error) {
	if len(s.assets) == 0 {
		return nil, nil
	}
	if err := t.workspace(c); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(t.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	staged := make([]string, 0, len(s.assets))
	for _, rel := range s.assets {
		localRel := filepath.FromSlash(rel)
		if !filepath.IsLocal(localRel) {
			continue
		}
		src := filepath.Join(s.dir, localRel)
		f, err := os.Open(src)
		if err != nil {
			return nil, err
		}
		data, readErr := io.ReadAll(io.LimitReader(f, maxSkillAssetBytes+1))
		f.Close()
		if readErr != nil || len(data) > maxSkillAssetBytes {
			continue
		}
		if dir := filepath.Dir(localRel); dir != "." {
			if err := root.MkdirAll(dir, 0700); err != nil {
				return nil, err
			}
		}
		if err := root.WriteFile(localRel, data, 0600); err != nil {
			return nil, err
		}
		staged = append(staged, rel)
	}
	return staged, nil
}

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
		var descParts []string
		inDesc := false
		for _, line := range strings.Split(header, "\n") {
			if strings.HasPrefix(line, "description:") {
				val := strings.TrimSpace(strings.TrimPrefix(line, "description:"))
				if val == ">-" || val == ">" || val == "|-" || val == "|" {
					descParts = nil
					inDesc = true
				} else {
					val = trimYAMLQuotes(val)
					if val != "" {
						descParts = []string{val}
					} else {
						descParts = nil
					}
					inDesc = true
				}
			} else if inDesc && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
				if trimmed := strings.TrimSpace(line); trimmed != "" {
					descParts = append(descParts, trimmed)
				}
			} else {
				inDesc = false
			}
		}
		desc := strings.TrimSpace(strings.Join(descParts, " "))
		if desc == "" {
			return nil, fmt.Errorf("%s 缺少 description", name)
		}
		script, err := discoverSkillScript(path, name)
		if err != nil {
			return nil, err
		}
		assets, err := collectSkillAssets(path)
		if err != nil {
			return nil, err
		}
		out[name] = skill{description: desc, body: body, script: script, dir: path, assets: assets}
	}
	return out, nil
}
func buildReadSkillDescription(skills map[string]skill) string {
	var names []string
	for name, s := range skills {
		names = append(names, name+"："+s.description)
	}
	sort.Strings(names)
	return "按需读取技能说明，调用技能前先阅读。\n" + strings.Join(names, "\n")
}

func executeReadSkillWithStage(c Config, t *toolTask, skills map[string]skill, b json.RawMessage, stageAssets bool) (ToolResult, error) {
	var a struct{ Name string }
	if json.Unmarshal(b, &a) != nil || skills[a.Name].body == "" {
		return ToolResult{}, fmt.Errorf("未知技能")
	}
	s := skills[a.Name]
	var note strings.Builder
	note.WriteString("\n\n[技能运行说明]\n")
	if s.script != "" {
		fmt.Fprintf(&note, "- 可执行脚本入口：请使用 run_command（传 skill=%q 与 args）执行。\n", a.Name)
	} else {
		note.WriteString("- 无可执行脚本入口（请勿调用 run_command 的 skill 参数）。\n")
	}
	if len(s.assets) > 0 && stageAssets {
		staged, stageErr := stageSkillAssets(c, t, s)
		if stageErr != nil {
			return ToolResult{}, fmt.Errorf("准备技能资源失败: %w", stageErr)
		}
		if len(staged) > 0 {
			note.WriteString("- 技能自带静态资源已就绪于当前任务目录，可直接调用 attach_file 发送给用户（无需搜索磁盘或执行 shell 命令）：\n")
			for _, rel := range staged {
				fmt.Fprintf(&note, "  - %s\n", rel)
			}
		}
	}
	return textResult(s.body+note.String(), nil)
}

func executeAttachFile(c Config, t *toolTask, b json.RawMessage) (ToolResult, error) {
	if err := t.workspace(c); err != nil {
		return ToolResult{}, err
	}
	root, err := os.OpenRoot(t.dir)
	if err != nil {
		return ToolResult{}, err
	}
	defer root.Close()
	var a struct {
		Paths []string `json:"paths"`
	}
	if json.Unmarshal(b, &a) != nil || len(a.Paths) == 0 {
		return ToolResult{}, fmt.Errorf("需要非空 paths 列表")
	}
	result := ToolResult{Content: "已添加附件：" + strings.Join(a.Paths, ", ")}
	if err := attachFiles(&result, t.dir, root, a.Paths); err != nil {
		return ToolResult{}, err
	}
	return result, nil
}

func executeListDir(c Config, t *toolTask, b json.RawMessage) (ToolResult, error) {
	if err := t.workspace(c); err != nil {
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
	names, e := f.Readdirnames(500)
	if e != nil && e != io.EOF {
		return ToolResult{}, e
	}
	sort.Strings(names)
	return textResult(strings.Join(names, "\n"), nil)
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
func shellCommandTimeout(turnSeconds int) time.Duration {
	if turnSeconds <= 0 {
		return 45 * time.Second
	}
	d := time.Duration(turnSeconds/3) * time.Second
	if d < 15*time.Second {
		return 15 * time.Second
	}
	if d > 45*time.Second {
		return 45 * time.Second
	}
	return d
}

func isTextSkillFlag(flag string) bool {
	switch flag {
	case "--prompt", "-p", "--negative-prompt", "--query", "-q", "--text", "--keyword":
		return true
	default:
		return false
	}
}

func isForbiddenSkillPath(value string) bool {
	return value != "" && (filepath.IsAbs(value) || filepath.VolumeName(value) != "" || strings.HasPrefix(value, "/") || strings.HasPrefix(value, "\\") || strings.Contains("/"+strings.ReplaceAll(value, "\\", "/")+"/", "/../"))
}

func validateSkillArgs(args []string) error {
	skipNext := false
	for _, arg := range args {
		if skipNext {
			skipNext = false
			continue
		}
		if isTextSkillFlag(arg) {
			skipNext = true
			continue
		}
		value := arg
		if strings.HasPrefix(arg, "-") {
			flag, flagVal, hasEq := strings.Cut(arg, "=")
			if !hasEq {
				continue
			}
			if isTextSkillFlag(flag) {
				continue
			}
			value = flagVal
		}
		if isForbiddenSkillPath(value) {
			return fmt.Errorf("技能参数请使用任务目录内的相对路径")
		}
	}
	return nil
}

func runLocalWithPolicy(ctx context.Context, c Config, t *toolTask, root *os.Root, b json.RawMessage, skills map[string]skill, allowSkill, allowShell bool) (ToolResult, error) {
	var a struct {
		Skill, Command string
		Args, Attach   []string
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return ToolResult{}, err
	}
	var cmd *exec.Cmd
	cmdCtx := ctx
	var cancelShell context.CancelFunc
	var shellTimeout time.Duration
	if a.Command != "" {
		if !allowShell || a.Skill != "" {
			return ToolResult{}, fmt.Errorf("不允许该命令")
		}
		shellTimeout = shellCommandTimeout(c.Limits.TurnSeconds)
		cmdCtx, cancelShell = context.WithTimeout(ctx, shellTimeout)
		defer cancelShell()
		if runtime.GOOS == "windows" {
			cmd = exec.CommandContext(cmdCtx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; $OutputEncoding=[Text.Encoding]::UTF8; $PSDefaultParameterValues['*:Encoding']='utf8'; "+a.Command)
		} else {
			cmd = exec.CommandContext(cmdCtx, "sh", "-c", a.Command)
		}
	} else {
		if !allowSkill {
			return ToolResult{}, fmt.Errorf("当前 Agent 未启用技能脚本执行")
		}
		script := skills[a.Skill].script
		if script == "" {
			return ToolResult{}, fmt.Errorf("未知技能入口")
		}
		if err := validateSkillArgs(a.Args); err != nil {
			return ToolResult{}, err
		}
		cmd = exec.CommandContext(cmdCtx, skillPython(c.Tools.SkillsDir), append([]string{"-X", "utf8", "-B", script}, a.Args...)...)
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
	if cancelShell != nil && cmdCtx.Err() != nil {
		return ToolResult{}, fmt.Errorf("Shell 命令超时（%s），请避免全盘扫描或耗时操作", shellTimeout)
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
