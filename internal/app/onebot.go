package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

type OneBot struct {
	url          string
	token        string
	mu           sync.Mutex
	conn         *websocket.Conn
	disconnected chan struct{}
	write        sync.Mutex
	pending      map[string]chan actionResponse
	seq          atomic.Uint64
	bot          *Bot
}
type actionResponse struct {
	Status  string          `json:"status"`
	RetCode int             `json:"retcode"`
	Data    json.RawMessage `json:"data"`
	Echo    string          `json:"echo"`
}
type oneBotEvent struct {
	PostType    string          `json:"post_type"`
	MessageType string          `json:"message_type"`
	SelfID      int64           `json:"self_id"`
	MessageID   int64           `json:"message_id"`
	UserID      int64           `json:"user_id"`
	GroupID     int64           `json:"group_id"`
	Message     json.RawMessage `json:"message"`
	Sender      struct {
		Nickname string `json:"nickname"`
		Card     string `json:"card"`
	} `json:"sender"`
}
type segment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

func NewOneBot(url, token string) *OneBot {
	return &OneBot{url: url, token: token, pending: make(map[string]chan actionResponse)}
}
func (o *OneBot) Attach(b *Bot) { o.bot = b }
func (o *OneBot) Start(ctx context.Context) error {
	backoff := time.Second
	for ctx.Err() == nil {
		connected, err := o.connect(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = time.Second
		}
		slog.Warn("OneBot 连接中断", "error", err, "retry_in", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, 30*time.Second)
	}
	return nil
}
func (o *OneBot) connect(ctx context.Context) (bool, error) {
	headers := http.Header{}
	if o.token != "" {
		headers.Set("Authorization", "Bearer "+o.token)
	}
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, o.url, headers)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return false, err
	}
	conn.SetReadLimit(32 * 1024 * 1024)
	disconnected := make(chan struct{})
	o.mu.Lock()
	o.conn = conn
	o.disconnected = disconnected
	o.mu.Unlock()
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() {
		stopClose()
		o.mu.Lock()
		if o.conn == conn {
			o.conn = nil
		}
		close(disconnected)
		o.mu.Unlock()
		_ = conn.Close()
	}()
	slog.Info("OneBot 已连接")
	for {
		_, payload, err := conn.ReadMessage()
		if err != nil {
			return true, err
		}
		var response actionResponse
		if json.Unmarshal(payload, &response) == nil && response.Echo != "" {
			o.mu.Lock()
			ch := o.pending[response.Echo]
			delete(o.pending, response.Echo)
			o.mu.Unlock()
			if ch != nil {
				ch <- response
			}
			continue
		}
		var event oneBotEvent
		if json.Unmarshal(payload, &event) != nil || event.PostType != "message" || event.UserID == event.SelfID {
			continue
		}
		message, err := parseOneBot(event)
		if err != nil {
			slog.Warn("忽略无法解析的消息", "message_id", event.MessageID, "error", err)
			continue
		}
		// Receive only admits work. Platform calls run on session workers so replies keep flowing.
		if err = o.bot.Receive(message); err != nil {
			slog.Error("接收消息失败", "message_id", message.ID, "error", err)
		}
	}
}
func parseOneBot(event oneBotEvent) (Incoming, error) {
	if event.MessageType != "group" && event.MessageType != "private" {
		return Incoming{}, fmt.Errorf("不支持消息类型 %q", event.MessageType)
	}
	var segments []segment
	dec := json.NewDecoder(bytes.NewReader(event.Message))
	dec.UseNumber()
	if err := dec.Decode(&segments); err != nil {
		return Incoming{}, fmt.Errorf("请将 OneBot 消息格式设为 array: %w", err)
	}
	message := Incoming{
		SelfID: strconv.FormatInt(event.SelfID, 10), ID: strconv.FormatInt(event.MessageID, 10),
		Kind: event.MessageType, ChatID: strconv.FormatInt(event.UserID, 10),
		UserID: strconv.FormatInt(event.UserID, 10), Name: event.Sender.Card,
	}
	if message.Kind == "group" {
		message.ChatID = strconv.FormatInt(event.GroupID, 10)
	}
	if message.Name == "" {
		message.Name = event.Sender.Nickname
	}
	var text strings.Builder
	for _, part := range segments {
		switch part.Type {
		case "text":
			value, _ := part.Data["text"].(string)
			text.WriteString(value)
		case "at":
			target := segmentIDString(part.Data["qq"])
			if target == message.SelfID {
				message.Mention = true
			} else {
				fmt.Fprintf(&text, " @%s ", target)
			}
		case "reply":
			message.ReplyID = segmentIDString(part.Data["id"])
		case "record":
			message.Audio, _ = part.Data["file"].(string)
			if message.Audio == "" {
				message.Audio, _ = part.Data["url"].(string)
			}
		case "image":
			value, _ := part.Data["url"].(string)
			if value == "" {
				value, _ = part.Data["file"].(string)
			}
			message.Images = append(message.Images, value)
		case "json", "share", "music", "xml", "mface":
			if card := formatCardSegment(part); card != "" {
				if text.Len() > 0 {
					text.WriteByte('\n')
				}
				text.WriteString(card)
			} else {
				fmt.Fprintf(&text, "[附件类型 %s]", part.Type)
			}
		default:
			fmt.Fprintf(&text, "[附件类型 %s]", part.Type)
		}
	}
	message.Text = strings.TrimSpace(text.String())
	return message, nil
}
func (o *OneBot) action(ctx context.Context, action string, params map[string]any) (actionResponse, error) {
	o.mu.Lock()
	conn, disconnected := o.conn, o.disconnected
	o.mu.Unlock()
	if conn == nil {
		return actionResponse{}, &DeliveryError{Err: fmt.Errorf("OneBot 未连接")}
	}
	echo := fmt.Sprintf("rds-%d", o.seq.Add(1))
	ch := make(chan actionResponse, 1)
	o.mu.Lock()
	o.pending[echo] = ch
	o.mu.Unlock()
	defer func() { o.mu.Lock(); delete(o.pending, echo); o.mu.Unlock() }()
	if err := ctx.Err(); err != nil {
		return actionResponse{}, &DeliveryError{Err: err}
	}
	o.write.Lock()
	err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err == nil {
		err = conn.WriteJSON(map[string]any{"action": action, "params": params, "echo": echo})
	}
	o.write.Unlock()
	if err != nil {
		_ = conn.Close()
		return actionResponse{}, &DeliveryError{Unknown: true, Err: err}
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	select {
	case response := <-ch:
		if response.Status != "ok" || response.RetCode != 0 {
			return response, &DeliveryError{Err: fmt.Errorf("OneBot 动作 %s 被拒绝 (%s, %d)", action, response.Status, response.RetCode)}
		}
		return response, nil
	case <-disconnected:
		return actionResponse{}, &DeliveryError{Unknown: true, Err: fmt.Errorf("OneBot 在动作确认前断开")}
	case <-callCtx.Done():
		return actionResponse{}, &DeliveryError{Unknown: true, Err: callCtx.Err()}
	}
}
func (o *OneBot) Send(ctx context.Context, message Incoming, text string, attachment *Attachment) (string, error) {
	params := map[string]any{}
	action := "send_private_msg"
	if message.Kind == "group" {
		action = "send_group_msg"
		params["group_id"] = numericID(message.ChatID)
	} else {
		params["user_id"] = numericID(message.ChatID)
	}
	parts := []segment{}
	if text != "" {
		parts = append(parts, segment{Type: "text", Data: map[string]any{"text": text}})
	}
	if attachment != nil {
		switch attachment.Type {
		case "image":
			parts = append(parts, segment{Type: "image", Data: map[string]any{"file": attachment.URL}})
		case "file":
			action = "upload_private_file"
			if message.Kind == "group" {
				action = "upload_group_file"
			}
			params["file"] = attachment.URL
			params["name"] = attachment.Name
		default:
			return "", &DeliveryError{Err: fmt.Errorf("不支持附件类型 %s", attachment.Type)}
		}
	}
	if attachment == nil || attachment.Type != "file" {
		params["message"] = parts
	}
	response, err := o.action(ctx, action, params)
	if err != nil {
		return "", err
	}
	if attachment != nil && attachment.Type == "file" {
		return "", nil
	}
	var data struct {
		MessageID json.Number `json:"message_id"`
	}
	if err = json.Unmarshal(response.Data, &data); err != nil || data.MessageID.String() == "" {
		return "", &DeliveryError{Unknown: true, Err: fmt.Errorf("平台成功回执缺少有效 message_id")}
	}
	return data.MessageID.String(), nil
}
func (o *OneBot) Quote(ctx context.Context, message Incoming) (QuotedMessage, error) {
	if message.ReplyID == "" {
		return QuotedMessage{}, nil
	}
	response, err := o.action(ctx, "get_msg", map[string]any{"message_id": numericID(message.ReplyID)})
	if err != nil {
		return QuotedMessage{}, err
	}
	var event struct {
		GroupID     json.Number     `json:"group_id"`
		MessageType string          `json:"message_type"`
		Message     json.RawMessage `json:"message"`
		UserID      json.Number     `json:"user_id"`
		Sender      struct {
			UserID   json.Number `json:"user_id"`
			Card     string      `json:"card"`
			Nickname string      `json:"nickname"`
		} `json:"sender"`
	}
	if err = json.Unmarshal(response.Data, &event); err != nil {
		return QuotedMessage{}, err
	}
	if event.MessageType != "" && event.MessageType != message.Kind || message.Kind == "group" && event.GroupID.String() != "" && event.GroupID.String() != message.ChatID {
		return QuotedMessage{}, fmt.Errorf("引用消息不属于当前聊天")
	}
	var parts []segment
	if err = json.Unmarshal(event.Message, &parts); err != nil {
		return QuotedMessage{}, err
	}
	var text strings.Builder
	var images []string
	var audio string
	for _, part := range parts {
		switch part.Type {
		case "text":
			value, _ := part.Data["text"].(string)
			text.WriteString(value)
		case "record":
			audio, _ = part.Data["file"].(string)
			if audio == "" {
				audio, _ = part.Data["url"].(string)
			}
			if audio == "" {
				return QuotedMessage{}, fmt.Errorf("引用语音缺少 file/url")
			}
		case "image":
			source, _ := part.Data["url"].(string)
			file, _ := part.Data["file"].(string)
			if source == "" {
				source = file
			}
			if source == "" {
				return QuotedMessage{}, fmt.Errorf("引用图片缺少 file/url")
			}
			images = append(images, source)
		case "json", "share", "music", "xml", "mface":
			if card := formatCardSegment(part); card != "" {
				if text.Len() > 0 {
					text.WriteByte('\n')
				}
				text.WriteString(card)
			}
		}
	}
	userID := event.Sender.UserID.String()
	if userID == "" || userID == "0" {
		userID = event.UserID.String()
	}
	if userID == "0" {
		userID = ""
	}
	name := event.Sender.Card
	if strings.TrimSpace(name) == "" {
		name = event.Sender.Nickname
	}
	own := userID != "" && userID == message.SelfID
	if message.Kind == "group" {
		own = own && event.GroupID.String() == message.ChatID
	}
	return QuotedMessage{UserID: userID, Name: name, Audio: audio, Text: clip(text.String(), 4000), Images: images, IsBot: own}, nil
}

// ResolveImages leaves URL downloads to the Agent and resolves OneBot file IDs.
func (o *OneBot) ResolveImages(ctx context.Context, images []string) ([]string, error) {
	if len(images) > 4 {
		return nil, fmt.Errorf("当前消息与引用消息合计最多支持 4 张图片")
	}
	resolved := make([]string, len(images))
	for i, source := range images {
		value, err := o.resolveImage(ctx, source)
		if err != nil {
			return nil, fmt.Errorf("解析第 %d 张图片: %w", i+1, err)
		}
		resolved[i] = value
	}
	return resolved, nil
}
func modelImageSource(s string) bool {
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "data:image/")
}
func (o *OneBot) resolveImage(ctx context.Context, source string) (string, error) {
	source = strings.TrimSpace(source)
	if modelImageSource(source) {
		return source, nil
	}
	if strings.HasPrefix(source, "base64://") {
		return imageDataURI(strings.TrimPrefix(source, "base64://"))
	}
	if source == "" {
		return "", fmt.Errorf("图片缺少 URL 或文件标识")
	}
	response, err := o.action(ctx, "get_image", map[string]any{"file": source})
	if err != nil {
		return "", fmt.Errorf("get_image: %w", err)
	}
	var resource struct {
		URL    string `json:"url"`
		File   string `json:"file"`
		Base64 string `json:"base64"`
	}
	if err = json.Unmarshal(response.Data, &resource); err != nil {
		return "", err
	}
	if modelImageSource(resource.URL) {
		return resource.URL, nil
	}
	if resource.Base64 != "" {
		return imageDataURI(resource.Base64)
	}
	if modelImageSource(resource.File) {
		return resource.File, nil
	}
	if strings.HasPrefix(resource.File, "base64://") {
		return imageDataURI(strings.TrimPrefix(resource.File, "base64://"))
	}
	if path, ok := localImagePath(resource.File); ok {
		return readLocalImage(path)
	}
	return "", fmt.Errorf("OneBot 未返回可访问的图片 URL 或 Base64 数据")
}

func localImagePath(value string) (string, bool) {
	if strings.HasPrefix(value, "file://") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "file" || parsed.Host != "" && parsed.Host != "localhost" {
			return "", false
		}
		path := filepath.FromSlash(parsed.Path)
		// file:///C:/... is parsed with a leading slash on Windows.
		if len(path) >= 3 && path[0] == filepath.Separator && path[2] == ':' {
			path = path[1:]
		}
		return path, path != ""
	}
	return value, filepath.IsAbs(value)
}

func readLocalImage(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("读取 Napcat 图片文件: %w", err)
	}
	defer file.Close()
	data, mime, err := readImageBytes(file)
	if err != nil {
		return "", fmt.Errorf("读取 Napcat 图片文件: %w", err)
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func imageDataURI(encoded string) (string, error) {
	if encoded == "" {
		return "", fmt.Errorf("图片为空")
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(maxGIFImageBytes) {
		return "", fmt.Errorf("图片超过 20 MiB")
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(maxImageBytes) {
		if len(encoded) < 8 {
			return "", fmt.Errorf("图片超过 5 MiB")
		}
		head, err := base64.StdEncoding.DecodeString(encoded[:8])
		if err != nil || http.DetectContentType(head) != "image/gif" {
			return "", fmt.Errorf("图片超过 5 MiB")
		}
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("图片 Base64 无效: %w", err)
	}
	if len(data) == 0 {
		return "", fmt.Errorf("图片为空")
	}
	mime := http.DetectContentType(data)
	if !strings.HasPrefix(mime, "image/") {
		return "", fmt.Errorf("数据不是图片")
	}
	limit, label := imageByteLimit(mime)
	if len(data) > limit {
		return "", fmt.Errorf("图片超过 %s", label)
	}
	return "data:" + mime + ";base64," + encoded, nil
}

func segmentIDString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	default:
		return fmt.Sprint(x)
	}
}

func numericID(value string) any {
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return value
	}
	return parsed
}

var (
	xmlAttrBriefRe = regexp.MustCompile(`brief="([^"]+)"`)
	xmlAttrURLRe   = regexp.MustCompile(`url="(https?://[^"]+)"`)
	xmlTitleRe     = regexp.MustCompile(`(?s)<title[^>]*>(.*?)</title>`)
	xmlSummaryRe   = regexp.MustCompile(`(?s)<summary[^>]*>(.*?)</summary>`)
)

func formatCardSegment(part segment) string {
	switch part.Type {
	case "json":
		return formatJSONCard(part.Data["data"])
	case "share":
		return buildCardText("[链接分享]",
			"",
			stringField(part.Data, "title"),
			stringField(part.Data, "content"),
			"",
			"",
			"",
			collectHTTPURLs(stringField(part.Data, "url")),
		)
	case "music":
		return buildCardText("[音乐分享]",
			stringField(part.Data, "type"),
			stringField(part.Data, "title"),
			stringField(part.Data, "content"),
			"",
			"",
			"",
			collectHTTPURLs(stringField(part.Data, "url"), stringField(part.Data, "audio")),
		)
	case "xml":
		raw := stringField(part.Data, "data")
		if raw == "" {
			return ""
		}
		unescaped := html.UnescapeString(raw)
		brief := firstSubmatch(xmlAttrBriefRe, unescaped)
		title := firstSubmatch(xmlTitleRe, unescaped)
		summary := firstSubmatch(xmlSummaryRe, unescaped)
		link := firstSubmatch(xmlAttrURLRe, unescaped)
		return buildCardText("[卡片分享]", "", title, summary, "", "", brief, collectHTTPURLs(link))
	case "mface":
		summary := strings.TrimSpace(stringField(part.Data, "summary"))
		if summary == "" {
			return ""
		}
		return "[表情 " + summary + "]"
	default:
		return ""
	}
}

func formatJSONCard(raw any) string {
	var root map[string]any
	switch v := raw.(type) {
	case map[string]any:
		root = v
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return ""
		}
		if json.Unmarshal([]byte(s), &root) != nil {
			unescaped := strings.TrimSpace(html.UnescapeString(s))
			if json.Unmarshal([]byte(unescaped), &root) != nil {
				return ""
			}
		}
	default:
		return ""
	}
	if len(root) == 0 {
		return ""
	}

	prompt := stringField(root, "prompt")
	topDesc := stringField(root, "desc")

	var source, title, desc, author, sharer string
	var urls []string
	if meta, ok := root["meta"].(map[string]any); ok {
		keys := make([]string, 0, len(meta))
		for k := range meta {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			obj, ok := meta[k].(map[string]any)
			if !ok {
				continue
			}
			// QQ miniapp detail_1 often puts app name in title ("哔哩哔哩") and content title in desc.
			if tag := firstNonEmpty(stringField(obj, "tag"), stringField(obj, "source")); tag != "" && source == "" {
				source = tag
			}
			t := stringField(obj, "title")
			d := firstNonEmpty(stringField(obj, "desc"), stringField(obj, "summary"), stringField(obj, "subTitle"))
			if k == "detail_1" && source == "" && t != "" && d != "" {
				source = t
				if title == "" {
					title = d
				}
			} else {
				if title == "" && t != "" {
					title = t
				}
				if desc == "" && d != "" && d != title {
					desc = d
				}
			}
			if author == "" {
				author = stringField(obj, "author")
			}
			// QQ miniapp detail_1 host.nick is the QQ user who shared the card, not the content author.
			if sharer == "" {
				if host, ok := obj["host"].(map[string]any); ok {
					sharer = stringField(host, "nick")
				}
			}
			urls = append(urls, collectHTTPURLs(
				stringField(obj, "qqdocurl"),
				stringField(obj, "jumpUrl"),
				stringField(obj, "pcJumpUrl"),
				stringField(obj, "contentJumpUrl"),
				stringField(obj, "url"),
				stringField(obj, "musicUrl"),
			)...)
		}
	}
	if desc == "" && topDesc != "" && topDesc != title && topDesc != source {
		desc = topDesc
	}
	return buildCardText("[卡片分享]", source, title, desc, author, sharer, prompt, collectHTTPURLs(urls...))
}

func buildCardText(header, source, title, desc, author, sharer, prompt string, urls []string) string {
	var lines []string
	if source != "" {
		lines = append(lines, "来源: "+source)
	}
	if title != "" {
		lines = append(lines, "标题: "+title)
	}
	if desc != "" && desc != title {
		lines = append(lines, "简介: "+desc)
	}
	if author != "" {
		lines = append(lines, "作者: "+author)
	}
	if sharer != "" {
		lines = append(lines, "分享者: "+sharer)
	}
	if prompt != "" && !strings.Contains(title, prompt) && !strings.Contains(desc, prompt) && (title == "" || !strings.Contains(prompt, title)) {
		lines = append(lines, "摘要: "+prompt)
	}
	for _, u := range urls {
		lines = append(lines, "链接: "+u)
	}
	if len(lines) == 0 {
		return ""
	}
	return clip(header+"\n"+strings.Join(lines, "\n"), 1500)
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, ok := m[key].(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstSubmatch(re *regexp.Regexp, s string) string {
	m := re.FindStringSubmatch(s)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func collectHTTPURLs(raw ...string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, s := range raw {
		s = strings.TrimSpace(html.UnescapeString(s))
		if s == "" || seen[s] {
			continue
		}
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			continue
		}
		seen[s] = true
		out = append(out, s)
		if len(out) >= 3 {
			break
		}
	}
	return out
}
