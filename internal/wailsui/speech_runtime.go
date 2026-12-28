package wailsui

import "log"

const (
	speechHotkeyCtrl uint32 = iota
	speechHotkeyShift
	speechHotkeyCtrlSpace
	speechHotkeyAlt
)

func speechHotkeyCode(key string) uint32 {
	switch key {
	case "shift":
		return speechHotkeyShift
	case "ctrl_space":
		return speechHotkeyCtrlSpace
	case "alt":
		return speechHotkeyAlt
	default:
		return speechHotkeyCtrl
	}
}

func speechHotkeyValue(key string) string {
	switch key {
	case "ctrl", "shift", "ctrl_space", "alt":
		return key
	default:
		return "ctrl"
	}
}

func speechHotkeyName(code uint32) string {
	switch code {
	case speechHotkeyShift:
		return "shift"
	case speechHotkeyCtrlSpace:
		return "ctrl_space"
	case speechHotkeyAlt:
		return "alt"
	default:
		return "ctrl"
	}
}

// syncSpeechRuntimeLocked 在持有 s.mu 时刷新供全局输入钩子线程读取的快照。
func (s *Service) syncSpeechRuntimeLocked() {
	if s.cfg == nil {
		s.speechEnabled.Store(false)
		s.speechHotkeyState.Store(speechHotkeyCtrl)
		return
	}
	s.speechEnabled.Store(s.cfg.SpeechInput)
	s.speechHotkeyState.Store(speechHotkeyCode(s.cfg.SpeechHotkey))
}

// SpeechInputEnabled 和 SpeechHotkey 是给钩子/界面读的原子快照，不获取 s.mu。
// 保存设置可能执行较慢的注册表操作；低级钩子超时被系统摘掉会导致本机输入异常。
func (s *Service) SpeechInputEnabled() bool {
	return s.speechEnabled.Load()
}

func (s *Service) SpeechHotkey() string {
	return speechHotkeyName(s.speechHotkeyState.Load())
}

// 单独抽成变量便于测试“保存不被下载阻塞”；生产实现直接调用 PrepareSpeechAssets。
var prepareSpeechAssetsFn = func(s *Service) error { return s.PrepareSpeechAssets() }

func (s *Service) scheduleSpeechAssetsPreparation() {
	if !s.speechPreparing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.speechPreparing.Store(false)
		err := prepareSpeechAssetsFn(s)
		if err != nil {
			log.Printf("语音资源准备失败: %v", err)
			s.toast("语音资源下载失败: "+err.Error(), true)
		}
		s.emitSpeechAssetsStatus(err)
	}()
}

func (s *Service) emitSpeechAssetsStatus(err error) {
	payload := map[string]any{"status": s.SpeechAssetsStatus()}
	if err != nil {
		payload["error"] = err.Error()
	}
	s.emitMu.RLock()
	fn := s.emit
	s.emitMu.RUnlock()
	if fn != nil {
		fn("cw:speech-assets", payload)
	}
}
