package wailsui

import "github.com/wailsapp/wails/v3/pkg/application"

type keyBindingRegistrar interface {
	RegisterKeyBinding(binding string, callback func(application.Window)) *application.WebviewWindow
}

// suppressNativeMenuForAltHotkey 防止主窗口聚焦时单独按 Alt 进入 Win32 系统菜单循环。
//
// Wails 在 WM_SYSCOMMAND(SC_KEYMENU) 里把“单独 Alt / F10”统一按 F10 查本地按键
// 绑定；提供一个无副作用的 F10 绑定会让 WndProc 直接返回 0。否则菜单循环会占住
// 主窗口线程，浮层虽已显示“识别中”，但识别后的回填绑定调用无法完成。
// 该绑定只作用于 Copywhere 窗口；其他应用的 Alt 组合键不受影响，且本窗口没有
// 原生菜单栏，F10 原本没有业务用途。
func suppressNativeMenuForAltHotkey(win keyBindingRegistrar) {
	win.RegisterKeyBinding("f10", func(application.Window) {})
}
