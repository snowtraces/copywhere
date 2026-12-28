package wailsui

import "testing"

const (
	testVKShift  = 0x10
	testVKLCtrl  = 0xA2
	testVKRCtrl  = 0xA3
	testVKLShift = 0xA0
	testVKLAlt   = 0xA4
	testVKSpace  = 0x20
	testVKC      = 0x43
	testVKOther  = 0x56
)

type speechKeyStep struct {
	vk   uint32
	down bool
}

func feedSpeechKeys(tr *speechHotkeyTracker, steps ...speechKeyStep) ([]speechKeyAction, []bool) {
	actions := make([]speechKeyAction, 0, len(steps))
	consumes := make([]bool, 0, len(steps))
	for _, step := range steps {
		action, consume := tr.key(step.vk, step.down)
		actions = append(actions, action)
		consumes = append(consumes, consume)
	}
	return actions, consumes
}

func requireSpeechActions(t *testing.T, got, want []speechKeyAction) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("动作数量 = %d，期望 %d：%v", len(got), len(want), got)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("第 %d 步动作 = %v，期望 %v（全部：%v）", i, got[i], want[i], got)
		}
	}
}

func requireNoSpeechConsume(t *testing.T, consumes []bool) {
	t.Helper()
	for i, consume := range consumes {
		if consume {
			t.Fatalf("第 %d 步吞掉了按键，纯修饰键模式不应拦截任何按键", i)
		}
	}
}

func TestSpeechHotkeyShiftTap(t *testing.T) {
	tr := newSpeechHotkeyTracker("shift")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKLShift, true},
		speechKeyStep{testVKLShift, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{speechKeyStart, speechKeyStop})
	requireNoSpeechConsume(t, consumes)
}

func TestSpeechHotkeyShiftCombinationPassesThrough(t *testing.T) {
	tr := newSpeechHotkeyTracker("shift")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKLShift, true},
		speechKeyStep{testVKC, true},
		speechKeyStep{testVKC, false},
		speechKeyStep{testVKLShift, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{speechKeyStart, speechKeyCancel, speechKeyNone, speechKeyNone})
	requireNoSpeechConsume(t, consumes)

	t.Run("取消后下一次单击仍能正常录音", func(t *testing.T) {
		actions, _ = feedSpeechKeys(tr,
			speechKeyStep{testVKLShift, true},
			speechKeyStep{testVKLShift, false},
		)
		requireSpeechActions(t, actions, []speechKeyAction{speechKeyStart, speechKeyStop})
	})
}

func TestSpeechHotkeyShiftPressedDuringAnotherKeyDoesNotStart(t *testing.T) {
	tr := newSpeechHotkeyTracker("shift")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKC, true},
		speechKeyStep{testVKLShift, true},
		speechKeyStep{testVKLShift, false},
		speechKeyStep{testVKC, false},
		speechKeyStep{testVKLShift, true},
		speechKeyStep{testVKLShift, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{
		speechKeyNone, speechKeyNone, speechKeyNone, speechKeyNone, speechKeyStart, speechKeyStop,
	})
	requireNoSpeechConsume(t, consumes)
}

func TestSpeechHotkeyShiftWithAnotherModifierCancels(t *testing.T) {
	tr := newSpeechHotkeyTracker("shift")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKLShift, true},
		speechKeyStep{testVKLCtrl, true},
		speechKeyStep{testVKLCtrl, false},
		speechKeyStep{testVKLShift, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{speechKeyStart, speechKeyCancel, speechKeyNone, speechKeyNone})
	requireNoSpeechConsume(t, consumes)
}

func TestSpeechHotkeyShiftWithMouseCancels(t *testing.T) {
	tr := newSpeechHotkeyTracker("shift")
	action, consume := tr.key(testVKLShift, true)
	if action != speechKeyStart || consume {
		t.Fatalf("按下 Shift：动作=%v，拦截=%v", action, consume)
	}
	if action := tr.pointerActivity(); action != speechKeyCancel {
		t.Fatalf("Shift 按住时点击鼠标：动作=%v，期望 Cancel", action)
	}
	if action := tr.pointerActivity(); action != speechKeyNone {
		t.Fatalf("重复鼠标活动不应再次取消：动作=%v", action)
	}
	if action, consume := tr.key(testVKLShift, false); action != speechKeyNone || consume {
		t.Fatalf("取消后松开 Shift：动作=%v，拦截=%v", action, consume)
	}
}

func TestSpeechHotkeyCtrlSpaceStartsAndStops(t *testing.T) {
	tr := newSpeechHotkeyTracker("ctrl_space")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKLCtrl, true},
		speechKeyStep{testVKSpace, true},
		speechKeyStep{testVKSpace, false},
		speechKeyStep{testVKLCtrl, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{
		speechKeyNone, speechKeyStart, speechKeyStop, speechKeyNone,
	})
	if !consumes[1] || !consumes[2] {
		t.Fatalf("Ctrl+Space 应只拦截空格：%v", consumes)
	}
	if consumes[0] || consumes[3] {
		t.Fatalf("Ctrl+Space 不应拦截 Ctrl：%v", consumes)
	}
}

func TestSpeechHotkeyCtrlSpaceIgnoresPassiveSpace(t *testing.T) {
	tr := newSpeechHotkeyTracker("ctrl_space")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKSpace, true},
		speechKeyStep{testVKLCtrl, true},
		speechKeyStep{testVKLCtrl, false},
		speechKeyStep{testVKSpace, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{
		speechKeyNone, speechKeyNone, speechKeyNone, speechKeyNone,
	})
	for _, consume := range consumes {
		if consume {
			t.Fatalf("Space 先按下时 Ctrl 加入不应触发/拦截：%v", consumes)
		}
	}
}

func TestSpeechHotkeyCtrlSpaceRequiresExactModifiers(t *testing.T) {
	tr := newSpeechHotkeyTracker("ctrl_space")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKLCtrl, true},
		speechKeyStep{testVKLShift, true},
		speechKeyStep{testVKSpace, true},
		speechKeyStep{testVKSpace, false},
		speechKeyStep{testVKLShift, false},
		speechKeyStep{testVKLCtrl, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{
		speechKeyNone, speechKeyNone, speechKeyNone, speechKeyNone, speechKeyNone, speechKeyNone,
	})
	for _, consume := range consumes {
		if consume {
			t.Fatalf("Ctrl+Shift+Space 不应被语音快捷键拦截：%v", consumes)
		}
	}
}

func TestSpeechHotkeyCtrlModeCombinationDoesNotStart(t *testing.T) {
	tr := newSpeechHotkeyTracker("ctrl")
	actions, consumes := feedSpeechKeys(tr,
		speechKeyStep{testVKLCtrl, true},
		speechKeyStep{testVKC, true},
		speechKeyStep{testVKC, false},
		speechKeyStep{testVKLCtrl, false},
	)
	requireSpeechActions(t, actions, []speechKeyAction{speechKeyStart, speechKeyCancel, speechKeyNone, speechKeyNone})
	requireNoSpeechConsume(t, consumes)
}

func TestSpeechHotkeyResetCancelsActiveRecording(t *testing.T) {
	tr := newSpeechHotkeyTracker("shift")
	if action, _ := tr.key(testVKLShift, true); action != speechKeyStart {
		t.Fatalf("按下 Shift：动作=%v", action)
	}
	if action := tr.reset(); action != speechKeyCancel {
		t.Fatalf("重置：动作=%v，期望 Cancel", action)
	}
	if action := tr.reset(); action != speechKeyNone {
		t.Fatalf("重复重置：动作=%v，期望 None", action)
	}
}
