package config

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Config 是 copywhere 的持久化配置。
// 注意：已无共享 token 字段——传输鉴权只认配对令牌（peers.json）。
type Config struct {
	LayoutMu         sync.Mutex `json:"-"`                               // 序列化本机和对端对跨屏布局的修改
	NodeName         string     `json:"node_name"`                       // 本节点显示名，默认主机名
	DiscoveryPort    int        `json:"discovery_port"`                  // UDP 发现端口
	TransferPort     int        `json:"transfer_port"`                   // TCP 传输端口
	MaxAutoCopyMB    int64      `json:"max_auto_copy_mb"`                // 剪贴板自动同步的容量阈值（MB），0 表示不限制
	ReceiveDir       string     `json:"receive_dir"`                     // 接收文件保存目录
	AutoPaste        bool       `json:"auto_paste"`                      // 收到文件后自动写入本机剪贴板
	TextSync         bool       `json:"text_sync"`                       // 同步剪贴板文本
	SpeechInput      bool       `json:"speech_input"`                    // 全局语音输入，默认关闭
	SpeechHotkey     string     `json:"speech_hotkey"`                   // ctrl / shift / ctrl_space / alt
	SpeechPreprocess *bool      `json:"speech_preprocess,omitempty"`     // 识别前音频预处理（去直流/抗混叠/响度归一），缺省开启
	SpeechSpatial    *bool      `json:"speech_spatial,omitempty"`        // 双麦空间近场（实验性，需双声道麦克风，缺省关闭）
	ShellMenu        *bool      `json:"shell_menu,omitempty"`            // 资源管理器右键菜单「用 copywhere 发送」（缺省开启）
	AnnounceSec      int        `json:"announce_interval_sec"`           // 可被发现窗口内的广播间隔（秒）
	PeerTTLSec       int        `json:"peer_ttl_sec"`                    // 节点存活时长（秒）
	DiscoverWinSec   int        `json:"discovery_window_sec"`            // 「可被发现 / 搜索节点」窗口时长（秒），默认 30
	KeepaliveSec     int        `json:"paired_keepalive_sec"`            // 已配对节点单播保活间隔（秒），默认 5
	KVMEnabled       *bool      `json:"kvm_enabled,omitempty"`           // 鼠标键盘跨屏开关（缺省开启）
	KVMPort          int        `json:"kvm_port"`                        // KVM 监听端口
	KVMLeft          string     `json:"kvm_left"`                        // 左边缘邻居节点名（光标推向左边缘时控制它）
	KVMRight         string     `json:"kvm_right"`                       // 右边缘邻居节点名
	KVMEntryMon      *int       `json:"kvm_entry_monitor,omitempty"`     // 被控入口显示器下标（缺省 -1=主显示器）
	KVMMoveMs        int        `json:"kvm_move_interval_ms"`            // 主控移动合拍间隔（ms）；0=默认(8)，>0 自定义
	KVMReflowMs      int        `json:"kvm_reflow_step_ms"`              // 被控重排注入节拍（ms）；0=默认(4)，-1=关闭直注，>0 自定义
	KVMSpeedPct      int        `json:"kvm_speed_percent"`               // 本机作为主控的位移速度调节百分比（100=1.0x；<=0 视为 100）
	KVMEdgeDZ        *int       `json:"kvm_edge_dead_zone,omitempty"`    // 边缘死区高度（逻辑像素，按屏缩放比换算）：缺省 48，0=关闭
	KVMTouchpad      *bool      `json:"kvm_touchpad_gestures,omitempty"` // 实验性：触控板双指滚动跨屏识别（缺省关闭）
	KVMTouchSpd      int        `json:"kvm_touchpad_speed"`              // 触控板滚动输出倍率百分比（100=基准；<=0 视为 100）
	Path             string     `json:"-"`                               // 配置文件实际路径（Load 时填充；信任库等派生文件放在同目录）
}

// KVMEntryMonitorIdx 返回被控入口显示器下标（未配置 → -1 = 主显示器）。
func (c *Config) KVMEntryMonitorIdx() int {
	if c.KVMEntryMon == nil {
		return -1
	}
	return *c.KVMEntryMon
}

// KVMMoveInterval 返回主控移动合拍间隔：<=0 交 kvm 层用默认值。
func (c *Config) KVMMoveInterval() time.Duration {
	if c.KVMMoveMs <= 0 {
		return 0 // 0 → NewService 落 DefaultMoveInterval
	}
	return time.Duration(c.KVMMoveMs) * time.Millisecond
}

// KVMReflowStep 返回被控重排节拍：0 交 kvm 层用默认值，-1 关闭重排（逐包直注），
// >0 为自定义毫秒。注意与 MoveInterval 区分：这里 -1 是有意义的"关闭"哨兵。
func (c *Config) KVMReflowStep() time.Duration {
	if c.KVMReflowMs == 0 {
		return 0
	}
	return time.Duration(c.KVMReflowMs) * time.Millisecond
}

// KVMSpeedFactor 返回本机作为主控的位移速度手调百分比（100=1.0x；<=0 视为 100）。
func (c *Config) KVMSpeedFactor() int {
	if c.KVMSpeedPct <= 0 {
		return 100
	}
	return c.KVMSpeedPct
}

// KVMEdgeDeadZone 返回边缘死区高度（逻辑像素，kvm 层按显示器缩放比换算成物理
// 像素）。屏幕上下两端是系统 UI 热区——窗口关闭按钮、右下角"显示桌面"、任务栏
// ——光标推到那里属于日常操作，不应触发跨屏或切回。
// 老配置没有该字段 → 返回 -1，由 kvm 层落默认值（48）；显式 0 = 关闭死区。
func (c *Config) KVMEdgeDeadZone() int {
	if c.KVMEdgeDZ == nil {
		return -1
	}
	return *c.KVMEdgeDZ
}

// Default 返回默认配置。
func Default() (*Config, error) {
	host, _ := os.Hostname()
	if host == "" {
		host = "node"
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	// 边缘死区默认值写进新配置，便于用户在 config.json 里发现这个开关
	edgeDeadZone := 48
	speechPreprocess := true
	return &Config{
		NodeName:         host,
		DiscoveryPort:    47830,
		TransferPort:     47831,
		MaxAutoCopyMB:    10,
		ReceiveDir:       filepath.Join(home, ".copywhere", "files"),
		AutoPaste:        true,
		TextSync:         true,
		SpeechHotkey:     "ctrl",
		SpeechPreprocess: &speechPreprocess,
		AnnounceSec:      2,
		PeerTTLSec:       12,
		DiscoverWinSec:   30,
		KeepaliveSec:     5,
		KVMPort:          47832,
		KVMSpeedPct:      100,
		KVMEdgeDZ:        &edgeDeadZone,
	}, nil
}

// SpeechPreprocessOn 返回识别前音频预处理是否启用。字段缺省即启用：
// 旧版 config.json 没有该字段时升级后默认享受增强链路；显式 false = 回到旧版。
func (c *Config) SpeechPreprocessOn() bool {
	return c.SpeechPreprocess == nil || *c.SpeechPreprocess
}

// SpeechSpatialOn 返回实验性双麦空间近场模式是否启用，字段缺省即关闭。
func (c *Config) SpeechSpatialOn() bool {
	return c.SpeechSpatial != nil && *c.SpeechSpatial
}

// DefaultPath 返回默认配置文件路径：~/.copywhere/config.json。
func DefaultPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".copywhere", "config.json")
}

// Load 读取配置；文件不存在时自动生成默认配置并保存。
func Load(path string) (*Config, error) {
	if path == "" {
		path = DefaultPath()
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg, derr := Default()
		if derr != nil {
			return nil, derr
		}
		cfg.Path = path
		if serr := cfg.Save(path); serr != nil {
			return nil, fmt.Errorf("写入默认配置失败: %w", serr)
		}
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("解析配置 %s 失败: %w", path, err)
	}
	cfg.Path = path
	if cfg.DiscoveryPort <= 0 {
		cfg.DiscoveryPort = 47830
	}
	if cfg.TransferPort <= 0 {
		cfg.TransferPort = 47831
	}
	if cfg.MaxAutoCopyMB < 0 {
		cfg.MaxAutoCopyMB = 10
	}
	if cfg.ReceiveDir == "" {
		home, _ := os.UserHomeDir()
		cfg.ReceiveDir = filepath.Join(home, ".copywhere", "files")
	}
	if !validSpeechHotkey(cfg.SpeechHotkey) {
		cfg.SpeechHotkey = "ctrl"
	}
	if cfg.AnnounceSec <= 0 {
		cfg.AnnounceSec = 2
	}
	if cfg.PeerTTLSec <= 0 {
		cfg.PeerTTLSec = 12
	}
	if cfg.DiscoverWinSec <= 0 {
		cfg.DiscoverWinSec = 30
	}
	if cfg.KeepaliveSec <= 0 {
		cfg.KeepaliveSec = 5
	}
	if cfg.KVMPort <= 0 {
		cfg.KVMPort = 47832
	}
	return &cfg, nil
}

func validSpeechHotkey(key string) bool {
	switch key {
	case "ctrl", "shift", "ctrl_space", "alt":
		return true
	default:
		return false
	}
}

// KVMOn 返回 KVM 是否启用（字段缺省即启用）。
func (c *Config) KVMOn() bool {
	return c.KVMEnabled == nil || *c.KVMEnabled
}

// ShellMenuOn 返回资源管理器右键菜单（「用 copywhere 发送」）是否启用。
// 字段缺省即启用：右键发送是本机的核心投送入口，用户升级后无需额外配置；
// 面板「设置 → 通用」可随时关闭（同时移除已注册的菜单项）。
func (c *Config) ShellMenuOn() bool {
	return c.ShellMenu == nil || *c.ShellMenu
}

// KVMTouchpadOn 返回触控板手势识别是否启用（实验性，缺省关闭）。
// 见 docs/touchpad-gesture-rawinput-plan.md：影子监听方案，本机窗口仍会滚动。
func (c *Config) KVMTouchpadOn() bool {
	return c.KVMTouchpad != nil && *c.KVMTouchpad
}

// KVMTouchpadSpeedPct 返回触控板滚动输出倍率百分比（<=0 视为 100 基准）。
func (c *Config) KVMTouchpadSpeedPct() int {
	if c.KVMTouchSpd <= 0 {
		return 100
	}
	return c.KVMTouchSpd
}

// Save 将配置写入指定路径（0600 权限）。
func (c *Config) Save(path string) error {
	if path == "" {
		path = DefaultPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// Threshold 返回自动同步阈值（字节）；0 表示不限制。
func (c *Config) Threshold() int64 {
	return c.MaxAutoCopyMB << 20
}

// DiscoverWindow 返回「可被发现 / 搜索节点」窗口时长（默认 30s）。
// 窗口内本机会广播并应答搜索；窗口一过立即安静，不再打扰同网段其他设备。
func (c *Config) DiscoverWindow() time.Duration {
	if c.DiscoverWinSec <= 0 {
		return 30 * time.Second
	}
	return time.Duration(c.DiscoverWinSec) * time.Second
}

// KeepaliveInterval 返回已配对节点之间的单播保活间隔（默认 5s）。
// 已配对设备不需要再进发现窗口：靠这条低频单播维持在线状态。
func (c *Config) KeepaliveInterval() time.Duration {
	if c.KeepaliveSec <= 0 {
		return 5 * time.Second
	}
	return time.Duration(c.KeepaliveSec) * time.Second
}

// RandomHex 返回 n 字节的十六进制随机串。
func RandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
