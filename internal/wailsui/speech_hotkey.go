package wailsui

import "sync"

// speechKeyAction 是语音快捷键状态机交给界面协程的动作。
type speechKeyAction uint8

const (
	speechKeyNone speechKeyAction = iota
	speechKeyStart
	speechKeyStop
	speechKeyCancel
)

// speechHotkeyTracker 把物理键盘/鼠标事件转换为语音浮层动作。
//
// Ctrl / Shift / Alt 这些纯修饰键必须原样交给系统和当前应用，不能吞掉，
// 否则 Shift+C、Ctrl+C 之类的组合快捷键会失灵。按下修饰键时先开始录音；
// 若期间按下其他键或点击鼠标，则取消这次录音并丢弃结果。Ctrl+Space 是
// 显式组合键，只拦截需要的那一下空格。
type speechHotkeyTracker struct {
	mu         sync.Mutex
	mode       string
	pressed    map[uint32]bool
	active     bool
	canceled   bool
	spaceOwned bool
}

func newSpeechHotkeyTracker(mode string) *speechHotkeyTracker {
	return &speechHotkeyTracker{
		mode:    speechHotkeyValue(mode),
		pressed: make(map[uint32]bool),
	}
}

func (t *speechHotkeyTracker) setMode(mode string) speechKeyAction {
	mode = speechHotkeyValue(mode)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mode == mode {
		return speechKeyNone
	}
	wasActive := t.active
	t.mode = mode
	t.pressed = make(map[uint32]bool)
	t.active = false
	t.canceled = false
	t.spaceOwned = false
	if wasActive {
		return speechKeyCancel
	}
	return speechKeyNone
}

func (t *speechHotkeyTracker) key(vk uint32, down bool) (speechKeyAction, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if !down {
		if !t.pressed[vk] {
			return speechKeyNone, false
		}
		delete(t.pressed, vk)
		if t.mode == "ctrl_space" {
			return t.ctrlSpaceKeyUpLocked(vk)
		}
		return t.modifierKeyUpLocked(vk), false
	}

	if t.pressed[vk] {
		// 系统按键重复既不能重复开始/停止，也不能在已拦截空格时把空格漏给应用。
		return speechKeyNone, t.mode == "ctrl_space" && vk == vkSpace && t.spaceOwned
	}
	t.pressed[vk] = true
	if t.mode == "ctrl_space" {
		return t.ctrlSpaceKeyDownLocked(vk)
	}
	return t.modifierKeyDownLocked(vk), false
}

func (t *speechHotkeyTracker) modifierKeyDownLocked(vk uint32) speechKeyAction {
	if t.isHotkeyLocked(vk) {
		if !t.active && !t.canceled && t.onlyHotkeysPressedLocked() {
			t.active = true
			return speechKeyStart
		}
		return speechKeyNone
	}
	if t.active && !t.canceled {
		t.active = false
		t.canceled = true
		return speechKeyCancel
	}
	return speechKeyNone
}

func (t *speechHotkeyTracker) modifierKeyUpLocked(vk uint32) speechKeyAction {
	if !t.isHotkeyLocked(vk) || t.anyHotkeyPressedLocked() {
		return speechKeyNone
	}
	t.canceled = false
	if t.active {
		t.active = false
		return speechKeyStop
	}
	return speechKeyNone
}

func (t *speechHotkeyTracker) ctrlSpaceKeyDownLocked(vk uint32) (speechKeyAction, bool) {
	if vk != vkSpace || t.active || !t.ctrlSpaceCanStartLocked() {
		return speechKeyNone, false
	}
	t.active = true
	t.spaceOwned = true
	return speechKeyStart, true
}

func (t *speechHotkeyTracker) ctrlSpaceKeyUpLocked(vk uint32) (speechKeyAction, bool) {
	if vk == vkSpace {
		if t.spaceOwned {
			t.spaceOwned = false
			if t.active {
				t.active = false
				return speechKeyStop, true
			}
			return speechKeyNone, true
		}
		return speechKeyNone, false
	}
	if isCtrlKey(vk) && t.active && !t.ctrlDownLocked() {
		t.active = false
		return speechKeyStop, false
	}
	return speechKeyNone, false
}

func (t *speechHotkeyTracker) ctrlSpaceCanStartLocked() bool {
	if !t.ctrlDownLocked() {
		return false
	}
	for vk := range t.pressed {
		if vk == vkSpace || isCtrlKey(vk) {
			continue
		}
		return false
	}
	return true
}

// pointerActivity 在物理鼠标按键或滚轮按下时调用，用来取消修饰键组合触发的录音。
func (t *speechHotkeyTracker) pointerActivity() speechKeyAction {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.active {
		return speechKeyNone
	}
	t.active = false
	t.canceled = true
	return speechKeyCancel
}

// reset 清空按下的键，并取消尚未结束的录音（例如用户在录音时关掉语音输入）。
func (t *speechHotkeyTracker) reset() speechKeyAction {
	t.mu.Lock()
	defer t.mu.Unlock()
	wasActive := t.active
	clear(t.pressed)
	t.active = false
	t.canceled = false
	t.spaceOwned = false
	if wasActive {
		return speechKeyCancel
	}
	return speechKeyNone
}

func (t *speechHotkeyTracker) isHotkeyLocked(vk uint32) bool {
	switch t.mode {
	case "ctrl":
		return isCtrlKey(vk)
	case "shift":
		return isShiftKey(vk)
	case "alt":
		return isAltKey(vk)
	default:
		return false
	}
}

func (t *speechHotkeyTracker) onlyHotkeysPressedLocked() bool {
	for vk := range t.pressed {
		if !t.isHotkeyLocked(vk) {
			return false
		}
	}
	return true
}

func (t *speechHotkeyTracker) anyHotkeyPressedLocked() bool {
	for vk := range t.pressed {
		if t.isHotkeyLocked(vk) {
			return true
		}
	}
	return false
}

func (t *speechHotkeyTracker) ctrlDownLocked() bool {
	for vk := range t.pressed {
		if isCtrlKey(vk) {
			return true
		}
	}
	return false
}

const vkSpace = 0x20

func isCtrlKey(vk uint32) bool {
	return vk == 0x11 || vk == 0xA2 || vk == 0xA3
}

func isShiftKey(vk uint32) bool {
	return vk == 0x10 || vk == 0xA0 || vk == 0xA1
}

func isAltKey(vk uint32) bool {
	return vk == 0x12 || vk == 0xA4 || vk == 0xA5
}
