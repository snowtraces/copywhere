// Package panel 提供与 UI 载体无关的运行事件总线与记录视图。
//
// Wails 桌面窗口通过 app.Options.Sink 接入 Bus，把日志 / 传输记录 / 进度 /
// 配对请求转成窗口事件；这里不做网络暴露，也不依赖具体前端。
package panel

import (
	"crypto/sha256"
	"fmt"
	"sync"

	"copywhere/internal/app"
	"copywhere/internal/record"
)

const (
	maxLogLines = 1000
	maxFileRecs = 500
	chBuffer    = 256
)

// Event 是推送给前端的一条事件；Data 为已定义的 JSON 视图结构。
type Event struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// 事件类型常量。
const (
	EvLog      = "log"
	EvFile     = "file"
	EvProgress = "progress"
	EvPeers    = "peers"
	EvState    = "state"
	EvPairReq  = "pair_request"
)

// FileView 是 record.File 的 JSON 视图。
// 导出供其它前端（Wails 桌面窗口）复用同一份记录视图，避免两套字段定义漂移。
type FileView struct {
	ID           string `json:"id"`
	TS           int64  `json:"ts"` // 绝对时间（Unix 毫秒）：消息库排序与清屏基线按它比较
	Time         string `json:"time"`
	Date         string `json:"date"` // 日期（2006-01-02），供前端做日期分组
	In           bool   `json:"in"`
	Peer         string `json:"peer"`
	Name         string `json:"name"`
	Size         int64  `json:"size"`
	Status       string `json:"status"`
	Detail       string `json:"detail"`
	Path         string `json:"path"`                   // 本机路径：接收=落盘路径，发送=源文件路径
	Text         bool   `json:"text"`                   // true=文本同步记录（name 为内容预览）
	Fav          bool   `json:"fav,omitempty"`          // true=已收藏
	FavoritePath string `json:"favoritePath,omitempty"` // 收藏副本的本机路径（收藏区）
}

// EnsureRecordID 保证消息拥有独立唯一标识；若已有则直接返回，为空时基于属性派生确定性标识。
func EnsureRecordID(r *FileView) string {
	if r.ID != "" {
		return r.ID
	}
	h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%t|%s|%s|%d|%t|%s",
		r.Date, r.Time, r.In, r.Peer, r.Name, r.Size, r.Text, r.Detail)))
	r.ID = fmt.Sprintf("msg_%x", h[:8])
	return r.ID
}

// Bus 收集运行事件：缓存日志与文件记录供前端补齐历史，
// 并向所有已连接的 SSE 订阅者实时推送。实现 app.EventSink。
type Bus struct {
	mu    sync.Mutex
	logs  []string
	files []record.File
	subs  map[chan Event]struct{}
}

// NewBus 创建事件总线。
func NewBus() *Bus {
	return &Bus{subs: map[chan Event]struct{}{}}
}

// Log 实现 app.EventSink：缓存一行日志并推送。
func (b *Bus) Log(line string) {
	b.mu.Lock()
	b.logs = append(b.logs, line)
	if len(b.logs) > maxLogLines {
		b.logs = b.logs[len(b.logs)-maxLogLines:]
	}
	b.mu.Unlock()
	b.publish(Event{Type: EvLog, Data: map[string]string{"line": line}})
}

// AddFile 实现 app.EventSink：缓存一条文件记录并推送。
func (b *Bus) AddFile(r record.File) {
	b.mu.Lock()
	b.files = append(b.files, r)
	if len(b.files) > maxFileRecs {
		b.files = b.files[len(b.files)-maxFileRecs:]
	}
	b.mu.Unlock()
	b.publish(Event{Type: EvFile, Data: fileToJSON(r)})
}

// Progress 实现 app.EventSink：推送发送进度（不缓存）。
func (b *Bus) Progress(p app.Progress) {
	b.publish(Event{Type: EvProgress, Data: p})
}

// PairRequest 实现 app.EventSink：推送配对请求（前端弹出确认框）。
func (b *Bus) PairRequest(id, name string) {
	b.publish(Event{Type: EvPairReq, Data: map[string]string{"id": id, "name": name}})
}

// Logs 返回缓存日志的副本。
func (b *Bus) Logs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, len(b.logs))
	copy(out, b.logs)
	return out
}

// Files 返回缓存文件记录的副本（旧在前）。
func (b *Bus) Files() []FileView {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]FileView, len(b.files))
	for i, r := range b.files {
		out[i] = fileToJSON(r)
	}
	return out
}

// ClearFiles 清空缓存的文件记录。
func (b *Bus) ClearFiles() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.files = nil
}

// Subscribers 返回当前 SSE 订阅者数量（0 时服务端可跳过周期快照构建）。
func (b *Bus) Subscribers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// Subscribe 注册一个订阅者，返回事件通道与取消函数。
func (b *Bus) Subscribe() (chan Event, func()) {
	ch := make(chan Event, chBuffer)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}

// publish 非阻塞推送；某个订阅者消费不过来时对其丢弃，绝不阻塞业务日志。
func (b *Bus) publish(ev Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.publishLocked(ev, b.subs)
}

// publishTo 非阻塞推送给指定订阅者集合（用于 SSE 建立连接时的定向快照）。
func (b *Bus) publishTo(targets map[chan Event]struct{}, ev Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.publishLocked(ev, targets)
}

func (b *Bus) publishLocked(ev Event, targets map[chan Event]struct{}) {
	for ch := range targets {
		select {
		case ch <- ev:
		default:
		}
	}
}

func fileToJSON(r record.File) FileView {
	fv := FileView{
		TS:     r.Time.UnixMilli(),
		Time:   r.Time.Format("15:04:05"),
		Date:   r.Time.Format("2006-01-02"),
		In:     r.In,
		Peer:   r.Peer,
		Name:   r.Name,
		Size:   r.Size,
		Status: r.Status,
		Detail: r.Detail,
		Path:   r.Path,
		Text:   r.Text,
	}
	EnsureRecordID(&fv)
	return fv
}
