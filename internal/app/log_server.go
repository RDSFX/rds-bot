package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type LogEvent struct {
	ID      int64          `json:"id"`
	Time    string         `json:"time"`
	Source  string         `json:"source"`
	Level   string         `json:"level"`
	Session string         `json:"session,omitempty"`
	TaskID  int64          `json:"task_id,omitempty"`
	Title   string         `json:"title"`
	Detail  string         `json:"detail,omitempty"`
	Meta    map[string]any `json:"meta,omitempty"`
}

type LogHub struct {
	mu       sync.RWMutex
	capacity int
	nextID   int64
	events   []LogEvent
	subs     map[chan LogEvent]struct{}
}

func NewLogHub(capacity int) *LogHub {
	if capacity <= 0 {
		capacity = 500
	}
	return &LogHub{
		capacity: capacity,
		events:   make([]LogEvent, 0, capacity),
		subs:     make(map[chan LogEvent]struct{}),
	}
}

func (h *LogHub) Emit(ev LogEvent) {
	if h == nil {
		return
	}
	if ev.Level == "" {
		ev.Level = "info"
	}
	if ev.Source == "" {
		ev.Source = "system"
	}
	if len(ev.Detail) > 4000 {
		ev.Detail = clip(ev.Detail, 4000)
	}

	h.mu.Lock()
	h.nextID++
	ev.ID = h.nextID
	if ev.Time == "" {
		ev.Time = time.Now().Format("15:04:05.000")
	}
	if len(h.events) >= h.capacity {
		copy(h.events, h.events[1:])
		h.events[len(h.events)-1] = ev
	} else {
		h.events = append(h.events, ev)
	}
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	h.mu.Unlock()
}

func (h *LogHub) Snapshot(afterID int64) []LogEvent {
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := make([]LogEvent, 0, len(h.events))
	for _, ev := range h.events {
		if ev.ID > afterID {
			out = append(out, ev)
		}
	}
	return out
}

func (h *LogHub) subscribe() (chan LogEvent, func()) {
	ch := make(chan LogEvent, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		close(ch)
		h.mu.Unlock()
	}
}

func (h *LogHub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(logPageHTML))
	})
	mux.HandleFunc("/api/logs", func(w http.ResponseWriter, r *http.Request) {
		afterID, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(h.Snapshot(afterID))
	})
	mux.HandleFunc("/api/logs/stream", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		afterID, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
		ch, unsub := h.subscribe()
		defer unsub()

		var lastSent int64
		for _, ev := range h.Snapshot(afterID) {
			if writeSSE(w, ev) != nil {
				return
			}
			lastSent = ev.ID
		}
		flusher.Flush()

		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				if ev.ID <= lastSent {
					continue
				}
				if writeSSE(w, ev) != nil {
					return
				}
				lastSent = ev.ID
				flusher.Flush()
			case <-ticker.C:
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	})
	return mux
}

func writeSSE(w http.ResponseWriter, ev LogEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "data: %s\n\n", b)
	return err
}

func StartLogServer(ctx context.Context, addr string, hub *LogHub) (string, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", err
	}
	srv := &http.Server{
		Handler:           hub.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	go func() {
		_ = srv.Serve(ln)
	}()
	return ln.Addr().String(), nil
}

const logPageHTML = `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>rds-bot 运行日志</title>
<style>
  :root {
    --bg: #0f1419; --panel: #161d24; --border: #26313d;
    --text: #e6edf3; --muted: #8b98a5;
    --task: #3b82f6; --tool: #a855f7; --social: #10b981;
    --command: #f59e0b; --error: #ef4444; --warn: #eab308;
  }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, "PingFang SC", "Microsoft YaHei", monospace; background: var(--bg); color: var(--text); }
  header { position: sticky; top: 0; z-index: 10; background: var(--panel); border-bottom: 1px solid var(--border); padding: 10px 16px; display: flex; flex-wrap: wrap; gap: 10px; align-items: center; }
  .brand { font-weight: 700; font-size: 15px; margin-right: 8px; }
  .status { font-size: 12px; padding: 2px 8px; border-radius: 999px; background: #1f2937; color: var(--muted); }
  .status.ok { background: rgba(16,185,129,.15); color: #34d399; }
  .tabs { display: flex; gap: 6px; flex-wrap: wrap; }
  button { background: #1f2937; color: var(--text); border: 1px solid var(--border); border-radius: 6px; padding: 5px 10px; font-size: 12px; cursor: pointer; }
  button.active { background: #2563eb; border-color: #3b82f6; }
  input { background: #0d1117; color: var(--text); border: 1px solid var(--border); border-radius: 6px; padding: 5px 10px; font-size: 12px; min-width: 190px; }
  .spacer { flex: 1; }
  main { padding: 12px 16px 40px; max-width: 1200px; margin: 0 auto; display: flex; flex-direction: column; gap: 8px; }
  .item { background: var(--panel); border: 1px solid var(--border); border-left: 3px solid var(--muted); border-radius: 6px; padding: 8px 12px; }
  .item.src-task { border-left-color: var(--task); }
  .item.src-tool { border-left-color: var(--tool); }
  .item.src-social { border-left-color: var(--social); }
  .item.src-command { border-left-color: var(--command); }
  .item.lvl-error { border-left-color: var(--error); background: rgba(239,68,68,.06); }
  .item.lvl-warn { border-left-color: var(--warn); }
  .head { display: flex; flex-wrap: wrap; gap: 8px; align-items: center; font-size: 12px; }
  .time { color: var(--muted); }
  .badge { font-size: 11px; padding: 1px 6px; border-radius: 4px; font-weight: 600; text-transform: uppercase; }
  .b-task { background: rgba(59,130,246,.2); color: #93c5fd; }
  .b-tool { background: rgba(168,85,247,.2); color: #d8b4fe; }
  .b-social { background: rgba(16,185,129,.2); color: #6ee7b7; }
  .b-command { background: rgba(245,158,11,.2); color: #fcd34d; }
  .b-system { background: rgba(139,152,165,.2); color: #cbd5e1; }
  .title { font-weight: 600; font-size: 13px; }
  .meta { color: var(--muted); font-size: 11px; }
  pre { margin: 6px 0 0; padding: 8px; background: #0b0f14; border: 1px solid #1f2937; border-radius: 4px; white-space: pre-wrap; word-break: break-word; font-size: 12px; line-height: 1.45; max-height: 260px; overflow: auto; color: #d1d5db; }
  .empty { text-align: center; color: var(--muted); padding: 40px 0; font-size: 13px; }
</style>
</head>
<body>
<header>
  <span class="brand">rds-bot 日志</span>
  <span id="conn" class="status">连接中...</span>
  <div class="tabs">
    <button class="active" data-filter="all">全部</button>
    <button data-filter="task">任务 Agent</button>
    <button data-filter="tool">工具/命令</button>
    <button data-filter="social">社交 Agent</button>
    <button data-filter="command">指令</button>
    <button data-filter="error">仅错误</button>
  </div>
  <input id="q" type="search" placeholder="搜索会话 / 模型 / 关键词...">
  <div class="spacer"></div>
  <button id="pause">暂停滚动</button>
  <button id="clear">清屏</button>
</header>
<main id="list"><div class="empty">等待日志事件...</div></main>
<script>
const list = document.getElementById('list');
const conn = document.getElementById('conn');
const qInput = document.getElementById('q');
const pauseBtn = document.getElementById('pause');
let events = [], filter = 'all', paused = false, lastID = 0;

function esc(s) {
  return String(s).replace(/[&<>"]/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c]));
}
function matches(ev) {
  if (filter === 'error' && ev.level !== 'error') return false;
  if (filter === 'task' && ev.source !== 'task' && ev.source !== 'tool') return false;
  if (filter !== 'all' && filter !== 'error' && filter !== 'task' && ev.source !== filter) return false;
  const kw = qInput.value.trim().toLowerCase();
  if (!kw) return true;
  const hay = [ev.session, ev.title, ev.detail, JSON.stringify(ev.meta || {})].join(' ').toLowerCase();
  return hay.includes(kw);
}
function render() {
  const shown = events.filter(matches);
  if (!shown.length) { list.innerHTML = '<div class="empty">暂无匹配日志</div>'; return; }
  list.innerHTML = shown.map(ev => {
    const metaParts = [];
    if (ev.task_id) metaParts.push('task=' + ev.task_id);
    if (ev.session) metaParts.push(ev.session);
    if (ev.meta) {
      for (const [k, v] of Object.entries(ev.meta)) {
        if (v !== '' && v !== null && v !== undefined) metaParts.push(k + '=' + v);
      }
    }
    return '<div class="item src-' + esc(ev.source) + ' lvl-' + esc(ev.level) + '">' +
      '<div class="head">' +
        '<span class="time">' + esc(ev.time) + '</span>' +
        '<span class="badge b-' + esc(ev.source) + '">' + esc(ev.source) + '</span>' +
        '<span class="title">' + esc(ev.title) + '</span>' +
        '<span class="meta">' + esc(metaParts.join(' · ')) + '</span>' +
      '</div>' +
      (ev.detail ? '<pre>' + esc(ev.detail) + '</pre>' : '') +
    '</div>';
  }).join('');
  if (!paused) window.scrollTo(0, document.body.scrollHeight);
}
document.querySelectorAll('.tabs button').forEach(btn => {
  btn.onclick = () => {
    document.querySelectorAll('.tabs button').forEach(b => b.classList.remove('active'));
    btn.classList.add('active');
    filter = btn.dataset.filter;
    render();
  };
});
qInput.oninput = render;
pauseBtn.onclick = () => { paused = !paused; pauseBtn.textContent = paused ? '恢复滚动' : '暂停滚动'; };
document.getElementById('clear').onclick = () => { events = []; render(); };

function connect() {
  const es = new EventSource('/api/logs/stream?after=' + lastID);
  es.onopen = () => { conn.textContent = '实时连接'; conn.className = 'status ok'; };
  es.onmessage = e => {
    const ev = JSON.parse(e.data);
    if (ev.id <= lastID) return;
    lastID = ev.id;
    events.push(ev);
    if (events.length > 500) events.shift();
    render();
  };
  es.onerror = () => {
    conn.textContent = '重连中...';
    conn.className = 'status';
    es.close();
    setTimeout(connect, 2000);
  };
}
connect();
</script>
</body>
</html>`
