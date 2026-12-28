package wailsui

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

type fakeKeyBindingRegistrar struct {
	bindings map[string]func(application.Window)
}

func (f *fakeKeyBindingRegistrar) RegisterKeyBinding(binding string, callback func(application.Window)) *application.WebviewWindow {
	f.bindings[binding] = callback
	return nil
}

func TestAltHotkeySuppressesNativeMenuThroughF10Binding(t *testing.T) {
	reg := &fakeKeyBindingRegistrar{bindings: map[string]func(application.Window){}}
	suppressNativeMenuForAltHotkey(reg)

	callback, ok := reg.bindings["f10"]
	if !ok {
		t.Fatal("未注册 F10 本地按键绑定，单独按 Alt 会进入系统菜单并卡住语音回填")
	}
	if callback == nil {
		t.Fatal("F10 拦截绑定不应为空")
	}
	callback(nil) // 回调必须是无副作用的占位函数
	if len(reg.bindings) != 1 {
		t.Fatalf("只应占住 F10，实际绑定: %v", reg.bindings)
	}
}
