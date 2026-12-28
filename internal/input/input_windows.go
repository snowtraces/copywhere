//go:build windows

// Package input 封装 Windows 全局输入捕获（低级钩子 + Raw Input）与 SendInput 注入，
// 供 KVM（鼠标键盘跨屏）使用。
//
// 事件回调在系统钩子线程上执行，必须快速返回、不得阻塞——由 kvm 层保证。
package input

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	whMouseLL    = 14
	whKeyboardLL = 13

	wmInput       = 0x00FF
	wmMouseWheel  = 0x020A
	wmMouseHWheel = 0x020E

	wmLButtonDown = 0x0201
	wmLButtonUp   = 0x0202
	wmRButtonDown = 0x0204
	wmRButtonUp   = 0x0205
	wmMButtonDown = 0x0207
	wmMButtonUp   = 0x0208
	wmXButtonDown = 0x020B
	wmXButtonUp   = 0x020C

	llkhfExtended = 0x01
	llkhfInjected = 0x10
	llkhfUp       = 0x80

	llmhfInjected = 0x01

	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79
	smGetMouseSpeed   = 138 // SPI_GETMOUSESPEED：1..20，10 = 1.0x 基准倍率

	ridevInputSink = 0x00000100
	ridInput       = 0x10000003

	inputMouse    = 0
	inputKeyboard = 1

	mouseEventfMove        = 0x0001
	mouseEventfAbsolute    = 0x8000 // 归一化绝对坐标（0..65535，见 InjectMoveNorm）
	mouseEventfVirtualDesk = 0x4000 // 0..65535 覆盖整个虚拟桌面而非仅主屏
	mouseEventfLeftDown    = 0x0002
	mouseEventfLeftUp      = 0x0004
	mouseEventfRightDown   = 0x0008
	mouseEventfRightUp     = 0x0010
	mouseEventfMiddleDown  = 0x0020
	mouseEventfMiddleUp    = 0x0040
	mouseEventfXDown       = 0x0080
	mouseEventfXUp         = 0x0100
	mouseEventfWheel       = 0x0800
	mouseEventfHWheel      = 0x1000

	keyeventfExtendedKey = 0x0001
	keyeventfKeyUp       = 0x0002
	keyeventfUnicode     = 0x0004

	hwndMessage = ^uintptr(2) // (HWND)-3
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")

	procSetWindowsHookExW             = user32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx           = user32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx                = user32.NewProc("CallNextHookEx")
	procGetMessageW                   = user32.NewProc("GetMessageW")
	procTranslateMessage              = user32.NewProc("TranslateMessage")
	procDispatchMessageW              = user32.NewProc("DispatchMessageW")
	procDefWindowProcW                = user32.NewProc("DefWindowProcW")
	procRegisterClassExW              = user32.NewProc("RegisterClassExW")
	procCreateWindowExW               = user32.NewProc("CreateWindowExW")
	procRegisterRawInputDevices       = user32.NewProc("RegisterRawInputDevices")
	procGetRawInputData               = user32.NewProc("GetRawInputData")
	procSendInput                     = user32.NewProc("SendInput")
	procGetSystemMetrics              = user32.NewProc("GetSystemMetrics")
	procGetSystemParametersInfoW      = user32.NewProc("SystemParametersInfoW")
	procSetCursorPos                  = user32.NewProc("SetCursorPos")
	procGetCursorPos                  = user32.NewProc("GetCursorPos")
	procGetForegroundWindow           = user32.NewProc("GetForegroundWindow")
	procGetWindowThreadProcessID      = user32.NewProc("GetWindowThreadProcessId")
	procGetGUIThreadInfo              = user32.NewProc("GetGUIThreadInfo")
	procGetWindowRect                 = user32.NewProc("GetWindowRect")
	procMapWindowPoints               = user32.NewProc("MapWindowPoints")
	procClipCursor                    = user32.NewProc("ClipCursor")
	procMapVirtualKeyW                = user32.NewProc("MapVirtualKeyW")
	procSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procEnumDisplayMonitors           = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	procGetAsyncKeyState              = user32.NewProc("GetAsyncKeyState")

	shcore               = windows.NewLazySystemDLL("shcore.dll")
	procGetDpiForMonitor = shcore.NewProc("GetDpiForMonitor")
)

// Callbacks 是输入事件回调集合，全部在钩子线程上调用，必须非阻塞。
type Callbacks struct {
	// OnMouseMove 原始相对位移（Raw Input，未经系统加速/裁剪）。
	OnMouseMove func(dx, dy int)
	// OnMouseButton 按键事件。button: 1=左 2=右 3=中 4/5=侧键。
	OnMouseButton func(down bool, button int, x, y int)
	// OnWheel 滚轮。delta 常见为 ±120 的倍数。
	OnWheel func(delta int32, horizontal bool)
	// OnKey 键盘事件。
	OnKey func(vk, scan uint32, down, ext bool)
	// OnLocalActivity 检测到本机物理输入（排除注入事件）。
	// 用于被控端感知"真人在本机操作"，自动结束被控会话。
	OnLocalActivity func()
}

var (
	cbs           Callbacks
	suppress      atomic.Bool // 为 true 时吞掉本地鼠标/键盘事件（主控机控制远端期间）
	started       atomic.Bool
	keyObserverMu sync.RWMutex
	keyObserver   func(vk uint32, down bool) bool
	pointerObsMu  sync.RWMutex
	pointerObs    func()
)

// SetKeyObserver registers an additional observer for physical global keys.
// Returning true consumes the physical key event before it reaches the app.
func SetKeyObserver(fn func(vk uint32, down bool) bool) {
	keyObserverMu.Lock()
	keyObserver = fn
	keyObserverMu.Unlock()
}

// SetPointerActivityObserver 注册只读的物理鼠标活动观察器（按下按键或滚轮）。
// 它不拦截事件，供语音快捷键判断当前是否还在单独使用修饰键。
func SetPointerActivityObserver(fn func()) {
	pointerObsMu.Lock()
	pointerObs = fn
	pointerObsMu.Unlock()
}

// AnyMouseButtonDown 报告是否有鼠标按键正被按住（含侧键）。
// 语音快捷键在修饰键按下瞬间用它排除“先按住鼠标、再按修饰键”的组合。
func AnyMouseButtonDown() bool {
	for _, vk := range [...]uintptr{0x01, 0x02, 0x04, 0x05, 0x06} {
		if state, _, _ := procGetAsyncKeyState.Call(vk); state&0x8000 != 0 {
			return true
		}
	}
	return false
}

// InjectUnicodeText types Unicode text into the current foreground application.
func InjectUnicodeText(text string) {
	for _, unit := range utf16.Encode([]rune(text)) {
		sendKey(0, unit, keyeventfUnicode)
		sendKey(0, unit, keyeventfUnicode|keyeventfKeyUp)
	}
}

// SetSuppress 控制是否吞掉本地输入事件。
func SetSuppress(b bool) { suppress.Store(b) }

// 必须在任何显示器枚举/坐标查询之前声明 DPI 感知，否则拿到的是 DPI 虚拟化
// 坐标（缩小过的），而 SendInput/SetCursorPos 随后是物理坐标——两套体系混用
// 会导致注入位置系统性漂移（双屏且两屏缩放率不同时，入口被顶到屏幕角落）。
// 首选 Per-Monitor v2（Win10 1703+）：让 EnumDisplayMonitors / GetSystemMetrics /
// SetCursorPos 全程处于同一套"物理虚拟桌面"坐标系，各屏可独立缩放。老系统上
// 该调用失败，退回 System Aware（单缩放率环境仍正确）。
const dpiAwarenessContextPerMonitorV2 = ^uintptr(3) // (DPI_AWARENESS_CONTEXT)-4 == 0xFFFFFFFC

func init() {
	if r, _, _ := procSetProcessDpiAwarenessContext.Call(dpiAwarenessContextPerMonitorV2); r != 0 {
		return
	}
	procSetProcessDPIAware.Call()
}

// Start 安装全局输入钩子与 Raw Input 监听（进程级一次）。
func Start(cb Callbacks) error {
	if !started.CompareAndSwap(false, true) {
		return nil
	}
	cbs = cb
	go hookThread()
	return nil
}

// Rect 是虚拟桌面坐标系中的一个矩形。
type Rect struct {
	X, Y, W, H int
	Primary    bool    // 是否为系统主显示器
	Scale      float64 // 缩放比例，例如 1.0 (100%), 1.25 (125%), 1.5 (150%), 2.0 (200%)
	DPI        int     // 屏幕 DPI，例如 96, 120, 144, 192
}

// DefaultInjector 是基于 SendInput 的注入器。
type DefaultInjector struct{}

func (DefaultInjector) MoveAbs(x, y int)                    { InjectMoveAbs(x, y) }
func (DefaultInjector) MoveNorm(nx, ny int)                 { InjectMoveNorm(nx, ny) }
func (DefaultInjector) MoveRel(dx, dy int)                  { InjectMoveRel(dx, dy) }
func (DefaultInjector) Button(down bool, button int)        { InjectButton(down, button) }
func (DefaultInjector) Wheel(delta int32, horizontal bool)  { InjectWheel(delta, horizontal) }
func (DefaultInjector) Key(vk, scan uint32, down, ext bool) { InjectKey(vk, scan, down, ext) }
func (DefaultInjector) ScreenBounds() (int, int, int, int)  { return VirtualScreen() }
func (DefaultInjector) CursorPos() (int, int)               { return CursorPos() }
func (DefaultInjector) Monitors() []Rect                    { return Monitors() }
func (DefaultInjector) MouseSpeed() int                     { return MouseSpeed() }

// MouseSpeed 返回系统指针速度（SPI_GETMOUSESPEED，1..20，10≈1.0x 基准）。
// 失败返回 0，调用方据此跳过倍率补偿。
func MouseSpeed() int {
	var v int32
	r, _, _ := procGetSystemParametersInfoW.Call(
		uintptr(smGetMouseSpeed), 0, uintptr(unsafe.Pointer(&v)), 0)
	if r == 0 {
		return 0
	}
	return int(v)
}

// InjectMoveRel 以相对位移注入（光标随本机多显示器布局自然跨屏）。
func InjectMoveRel(dx, dy int) {
	sendMouse(mouseEventfMove, int32(dx), int32(dy), 0)
}

// 枚举回调必须进程内只创建一次：windows.NewCallback 的回调表是进程级配额
// （只增不减），每次调用都新建会触发
// "fatal error: too many callback functions"。
var (
	enumMu     sync.Mutex
	enumOut    []Rect
	enumCbOnce sync.Once
	enumCb     uintptr
)

func enumMonitorsProc(hMon, hdc, lprect, lparam uintptr) uintptr {
	var mi monitorinfo
	mi.cbSize = uint32(unsafe.Sizeof(mi))
	if r, _, _ := procGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
		scale := 1.0
		dpi := 96
		if procGetDpiForMonitor.Find() == nil {
			var dpiX, dpiY uint32
			// MDT_EFFECTIVE_DPI = 0
			if res, _, _ := procGetDpiForMonitor.Call(hMon, 0, uintptr(unsafe.Pointer(&dpiX)), uintptr(unsafe.Pointer(&dpiY))); res == 0 && dpiX > 0 {
				dpi = int(dpiX)
				scale = float64(dpiX) / 96.0
			}
		}
		enumMu.Lock()
		enumOut = append(enumOut, Rect{
			X: int(mi.rcMonitor.left), Y: int(mi.rcMonitor.top),
			W:       int(mi.rcMonitor.right - mi.rcMonitor.left),
			H:       int(mi.rcMonitor.bottom - mi.rcMonitor.top),
			Primary: mi.dwFlags&1 != 0, // MONITORINFOF_PRIMARY
			Scale:   scale,
			DPI:     dpi,
		})
		enumMu.Unlock()
	}
	return 1 // 继续枚举
}

var enumCallMu sync.Mutex

// Monitors 枚举所有显示器的虚拟桌面矩形。
func Monitors() []Rect {
	enumCallMu.Lock()
	defer enumCallMu.Unlock()

	enumCbOnce.Do(func() {
		enumCb = windows.NewCallback(enumMonitorsProc)
	})
	enumMu.Lock()
	enumOut = nil
	enumMu.Unlock()
	procEnumDisplayMonitors.Call(0, 0, enumCb, 0)
	enumMu.Lock()
	out := enumOut
	enumOut = nil
	enumMu.Unlock()
	return out
}

// VirtualScreen 返回虚拟桌面 (x, y, w, h)。
func VirtualScreen() (x, y, w, h int) {
	x, y, w, h = smInt(smXVirtualScreen), smInt(smYVirtualScreen), smInt(smCXVirtualScreen), smInt(smCYVirtualScreen)
	if w <= 0 || h <= 0 {
		x, y, w, h = 0, 0, smInt(0), smInt(1)
	}
	return
}

func CursorPos() (int, int) {
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	return int(pt.x), int(pt.y)
}

func SetCursorPos(x, y int) { procSetCursorPos.Call(uintptr(x), uintptr(y)) }

// ClipCursorTo 把光标限制在 (x, y) 这一个像素（1×1 矩形）。
// 光标的屏幕位置被钉死；Raw Input 仍如实上报硬件原始位移，不受影响。
// 效果：系统精确触控板手势（WM_POINTERWHEEL 等）的投递目标被固定在
// 该像素所在窗口，只要该窗口不可滚动，A 机就不会滚动（MWB 方案）。
func ClipCursorTo(x, y int) {
	r := rect{left: int32(x), top: int32(y), right: int32(x + 1), bottom: int32(y + 1)}
	procClipCursor.Call(uintptr(unsafe.Pointer(&r)))
}

// ClipCursorRelease 解除光标限制（传 NULL 给 ClipCursor）。
func ClipCursorRelease() {
	procClipCursor.Call(0)
}

// InjectMoveAbs 在虚拟桌面绝对坐标处放置光标。
// 用 SetCursorPos 而非 SendInput 绝对坐标：后者需把像素折算成 0..65535，
// 折算基准（主屏 or 虚拟桌面）与多屏排列/DPI 缩放强相关，双屏下极易把
// 入口顶到主屏角落；SetCursorPos 直接吃 GetCursorPos/Monitors() 同一套
// 物理虚拟桌面像素坐标，位置精确且与屏数、缩放无关。
func InjectMoveAbs(x, y int) {
	SetCursorPos(x, y)
}

// InjectMoveNorm 以归一化绝对坐标（0..65535，覆盖整个虚拟桌面）注入移动（B4）。
//
// 此处直接反算回虚拟桌面物理像素后通过 SetCursorPos 绝对定位注入：
//  1. Windows 原生 SendInput + MOUSEEVENTF_VIRTUALDESK 在多显示器（尤其存在负坐标原点、
//     主副屏异构 DPI 缩放如 PerMonitorV2）下，系统底层 csrss 存在坐标映射缺陷，
//     极易将归一化坐标强制映射回虚拟桌面左上角 (SM_XVIRTUALSCREEN, SM_YVIRTUALSCREEN)，
//     导致多屏下光标直接被钉死在副屏顶角（如 (-329,-1440)）无法动弹；
//  2. SetCursorPos 直接操作物理桌面像素坐标系，位置绝对精准，彻底规避多屏/负坐标/DPI 陷阱，
//     同时由 Windows 系统级触发 WM_MOUSEMOVE 投递给光标下窗口，支持平滑拖拽与交互。
func InjectMoveNorm(nx, ny int) {
	if nx < 0 {
		nx = 0
	} else if nx > 65535 {
		nx = 65535
	}
	if ny < 0 {
		ny = 0
	} else if ny > 65535 {
		ny = 65535
	}
	x, y := NormalizeToVirtualDesktop(nx, ny)
	SetCursorPos(x, y)
}

// NormalizeToVirtualDesktop 把 0..65535 归一化坐标反算为虚拟桌面像素坐标，
// 端点对齐桌面边缘（0→首像素、65535→末像素），四舍五入以与调用方
// （kvm.injectPixelsNorm）的正向折算互为精确往返。
// 仅在 SendInput 失败退回 SetCursorPos 时使用。
func NormalizeToVirtualDesktop(nx, ny int) (x, y int) {
	vx, vy, vw, vh := VirtualScreen()
	if vw < 2 {
		vw = 2
	}
	if vh < 2 {
		vh = 2
	}
	return vx + (nx*(vw-1)+32767)/65535, vy + (ny*(vh-1)+32767)/65535
}

// InjectButton 注入鼠标按键。button: 1=左 2=右 3=中 4/5=侧键。
func InjectButton(down bool, button int) {
	var f uint32
	var data int32
	switch button {
	case 1:
		if down {
			f = mouseEventfLeftDown
		} else {
			f = mouseEventfLeftUp
		}
	case 2:
		if down {
			f = mouseEventfRightDown
		} else {
			f = mouseEventfRightUp
		}
	case 3:
		if down {
			f = mouseEventfMiddleDown
		} else {
			f = mouseEventfMiddleUp
		}
	case 4, 5:
		if down {
			f = mouseEventfXDown
		} else {
			f = mouseEventfXUp
		}
		data = int32(button - 4 + 1)
	default:
		return
	}
	sendMouse(f, 0, 0, data)
}

// InjectWheel 注入滚轮。
func InjectWheel(delta int32, horizontal bool) {
	f := uint32(mouseEventfWheel)
	if horizontal {
		f = mouseEventfHWheel
	}
	sendMouse(f, 0, 0, delta)
}

// InjectKey 注入键盘事件。
func InjectKey(vk, scan uint32, down, ext bool) {
	if scan == 0 {
		r, _, _ := procMapVirtualKeyW.Call(uintptr(vk), 0) // MAPVK_VK_TO_VSC
		scan = uint32(r)
	}
	var f uint32
	if ext {
		f |= keyeventfExtendedKey
	}
	if !down {
		f |= keyeventfKeyUp
	}
	sendKey(vk, uint16(scan), f)
}

// ---------- 内部实现 ----------

type point struct{ x, y int32 }

type winRect struct{ left, top, right, bottom int32 }

type guiThreadInfo struct {
	cbSize        uint32
	flags         uint32
	hwndActive    uintptr
	hwndFocus     uintptr
	hwndCapture   uintptr
	hwndMenuOwner uintptr
	hwndMoveSize  uintptr
	hwndCaret     uintptr
	rcCaret       winRect
}

// FocusPoint follows the system text caret as an IME does. It returns false when
// the target application does not expose a usable caret; callers must not treat
// the focused window's top-left corner as the text insertion point.
func FocusPoint() (x, y int, ok bool) {
	hwnd, _, _ := procGetForegroundWindow.Call()
	if hwnd == 0 {
		return 0, 0, false
	}
	tid, _, _ := procGetWindowThreadProcessID.Call(hwnd, 0)
	var info guiThreadInfo
	info.cbSize = uint32(unsafe.Sizeof(info))
	if r, _, _ := procGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&info))); r != 0 {
		if info.hwndCaret != 0 {
			rc := info.rcCaret
			if rc.bottom > rc.top {
				procMapWindowPoints.Call(info.hwndCaret, 0, uintptr(unsafe.Pointer(&rc)), 2)
				if rc.bottom > rc.top && (rc.left != 0 || rc.top != 0) {
					return int(rc.left), int(rc.top), true
				}
			}
		}
	}
	return 0, 0, false
}

// HasTextFocus reports whether the foreground GUI thread exposes a text caret.
// Unlike FocusPoint, it does not require usable coordinates.
func HasTextFocus() bool {
	hwnd, _, _ := procGetForegroundWindow.Call()
	if hwnd == 0 {
		return false
	}
	tid, _, _ := procGetWindowThreadProcessID.Call(hwnd, 0)
	var info guiThreadInfo
	info.cbSize = uint32(unsafe.Sizeof(info))
	r, _, _ := procGetGUIThreadInfo.Call(tid, uintptr(unsafe.Pointer(&info)))
	return r != 0 && (info.hwndCaret != 0 || info.flags&1 != 0)
}

type rect struct{ left, top, right, bottom int32 }

type monitorinfo struct {
	cbSize    uint32
	rcMonitor rect
	rcWork    rect
	dwFlags   uint32
}

type msllhookstruct struct {
	x, y      int32
	mouseData uint32
	flags     uint32
	time      uint32
	extra     uintptr
}

type kbdllhookstruct struct {
	vkCode   uint32
	scanCode uint32
	flags    uint32
	time     uint32
	extra    uintptr
}

type msg struct {
	hwnd, message  uintptr
	wParam, lParam uintptr
	time           uint32
	pt             point
}

type wndclassex struct {
	cbSize, style                            uint32
	wndProc                                  uintptr
	cbClsExtra, cbWndExtra                   int32
	hInstance, hIcon, hCursor, hbrBackground uintptr
	lpszMenuName                             *uint16
	lpszClassName                            *uint16
	hIconSm                                  uintptr
}

type rawinputdevice struct {
	usUsagePage, usUsage uint16
	dwFlags              uint32
	hwndTarget           uintptr
}

type rawinputHeader struct {
	dwType, dwSize  uint32
	hDevice, wParam uintptr
}

type rawmouse struct {
	usFlags        uint16
	_              uint16
	usButtonFlags  uint16
	usButtonData   uint16
	ulRawButtons   uint32
	lLastX, lLastY int32
	ulExtra        uint32
}

type mouseInput struct {
	dx, dy    int32
	mouseData uint32
	dwFlags   uint32
	time      uint32
	extra     uintptr
}

type keybdInput struct {
	wVk, wScan uint16
	dwFlags    uint32
	time       uint32
	extra      uintptr
}

type inputStruct struct {
	typ uint32
	_   [4]byte
	u   [32]byte
}

func smInt(n int32) int {
	r, _, _ := procGetSystemMetrics.Call(uintptr(n))
	return int(r)
}

var classRegistered sync.Once

func hookThread() {
	runtime.LockOSThread()

	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wndclassex{
		cbSize:        uint32(unsafe.Sizeof(wndclassex{})),
		wndProc:       windows.NewCallback(wndProc),
		lpszClassName: windows.StringToUTF16Ptr("copywhereInputWnd"),
	})))
	hwnd, _, _ := procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("copywhereInputWnd"))),
		uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(""))),
		0, 0, 0, 0, 0, hwndMessage, 0, 0, 0)
	if hwnd == 0 {
		fmt.Println("copywhere/input: 创建输入窗口失败")
		return
	}

	// 注册 Raw Input：即使不在前台也接收鼠标原始输入；第二条注册精确式
	// 触控板（数字化器集合，Page 0x0D / Usage 0x05），供触控板手势识别
	// 旁路监听（见 touchpad_windows.go）。设备不存在时注册亦无害。
	devs := [2]rawinputdevice{
		{usUsagePage: 1, usUsage: 2, dwFlags: ridevInputSink, hwndTarget: hwnd},
		{usUsagePage: usagePageDigitizer, usUsage: dgTouchpad, dwFlags: ridevInputSink, hwndTarget: hwnd},
	}
	procRegisterRawInputDevices.Call(uintptr(unsafe.Pointer(&devs[0])), 2, unsafe.Sizeof(devs[0]))

	hMouse, _, _ := procSetWindowsHookExW.Call(whMouseLL, windows.NewCallback(mouseHookProc), 0, 0)
	hKey, _, _ := procSetWindowsHookExW.Call(whKeyboardLL, windows.NewCallback(keyHookProc), 0, 0)
	defer func() {
		if hMouse != 0 {
			procUnhookWindowsHookEx.Call(hMouse)
		}
		if hKey != 0 {
			procUnhookWindowsHookEx.Call(hKey)
		}
	}()

	var m msg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if r == 0 || r == ^uintptr(0) {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func wndProc(hwnd, uMsg, wParam, lParam uintptr) uintptr {
	if uMsg == wmInput {
		handleRawInput(lParam)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uMsg, wParam, lParam)
	return r
}

func handleRawInput(lParam uintptr) {
	defer func() { _ = recover() }() // 钩子线程绝不能 panic（会带崩整个进程）
	var buf [1024]byte
	size := uint32(len(buf))
	r, _, _ := procGetRawInputData.Call(lParam, ridInput,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)),
		uintptr(unsafe.Sizeof(rawinputHeader{})))
	if r == ^uintptr(0) {
		return
	}
	h := (*rawinputHeader)(unsafe.Pointer(&buf[0]))
	if h.dwType == rimTypeHid {
		// 触控板数字化器集合的 HID 报告（RAWHID：dwSizeHid + dwCount + 数据）
		if size > uint32(unsafe.Sizeof(rawinputHeader{}))+8 {
			handleTouchpadInput(h, buf[unsafe.Sizeof(rawinputHeader{}):size])
		}
		return
	}
	if cbs.OnMouseMove == nil {
		return
	}
	if size < uint32(unsafe.Sizeof(rawinputHeader{}))+uint32(unsafe.Sizeof(rawmouse{})) {
		return
	}
	// 注意：不要按 hDevice==0 过滤注入事件——部分物理鼠标（蓝牙/合成设备）
	// 的 Raw Input 同样没有设备句柄，过滤会导致边缘检测完全失效。
	m := (*rawmouse)(unsafe.Pointer(&buf[unsafe.Sizeof(rawinputHeader{})]))
	if m.usFlags&1 != 0 { // MOUSE_MOVE_ABSOLUTE，忽略
		return
	}
	cbs.OnMouseMove(int(m.lLastX), int(m.lLastY))
}

func mouseHookProc(nCode int, wParam, lParam uintptr) uintptr {
	defer func() { _ = recover() }()
	if nCode >= 0 {
		ms := (*msllhookstruct)(unsafe.Pointer(lParam))
		injected := ms.flags&llmhfInjected != 0
		// 物理输入（排除注入）通知：被控端借此感知真人在本机操作
		if !injected && cbs.OnLocalActivity != nil {
			cbs.OnLocalActivity()
		}
		if !injected && isPointerActivity(wParam) {
			pointerObsMu.RLock()
			observer := pointerObs
			pointerObsMu.RUnlock()
			if observer != nil {
				observer()
			}
		}
		deliver := !suppress.Load() || injected
		switch wParam {
		case wmLButtonDown, wmLButtonUp, wmRButtonDown, wmRButtonUp,
			wmMButtonDown, wmMButtonUp, wmXButtonDown, wmXButtonUp:
			if cbs.OnMouseButton != nil {
				down := wParam == wmLButtonDown || wParam == wmRButtonDown ||
					wParam == wmMButtonDown || wParam == wmXButtonDown
				btn := 0
				switch wParam {
				case wmLButtonDown, wmLButtonUp:
					btn = 1
				case wmRButtonDown, wmRButtonUp:
					btn = 2
				case wmMButtonDown, wmMButtonUp:
					btn = 3
				default:
					btn = 4 + int(uint32(uint16(ms.mouseData>>16))-1)
				}
				cbs.OnMouseButton(down, btn, int(ms.x), int(ms.y))
			}
		case wmMouseWheel, wmMouseHWheel:
			// 钩子滚轮是权威源，始终转发。若正处双指手势中（最近见过
			// 两指帧），说明系统已把该手势合成为 legacy 滚轮——记下标记
			// 让触控板识别器本手势内让位（两路同时存在时只要钩子滚轮）。
			// 详见 touchpad_windows.go 的 touchNoteHookWheel。
			if touchpadTwoFingerRecent() {
				touchNoteHookWheel()
			}
			if cbs.OnWheel != nil {
				cbs.OnWheel(int32(int16(ms.mouseData>>16)), wParam == wmMouseHWheel)
			}
		}
		if !deliver {
			return 1 // 吞掉，不传给本机
		}
	}
	r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
	return r
}

func isPointerActivity(wParam uintptr) bool {
	switch wParam {
	case wmLButtonDown, wmRButtonDown, wmMButtonDown, wmXButtonDown, wmMouseWheel, wmMouseHWheel:
		return true
	default:
		return false
	}
}

func keyHookProc(nCode int, wParam, lParam uintptr) uintptr {
	defer func() { _ = recover() }()
	if nCode >= 0 {
		kb := (*kbdllhookstruct)(unsafe.Pointer(lParam))
		if kb.flags&llkhfInjected == 0 && cbs.OnLocalActivity != nil {
			cbs.OnLocalActivity()
		}
		if kb.flags&llkhfInjected == 0 {
			keyObserverMu.RLock()
			observer := keyObserver
			keyObserverMu.RUnlock()
			if observer != nil && observer(kb.vkCode, kb.flags&llkhfUp == 0) {
				return 1
			}
		}
		if cbs.OnKey != nil {
			cbs.OnKey(kb.vkCode, kb.scanCode, kb.flags&llkhfUp == 0, kb.flags&llkhfExtended != 0)
		}
		if suppress.Load() && kb.flags&llkhfInjected == 0 {
			return 1 // 吞掉本地键盘
		}
	}
	r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
	return r
}

// sendMouse 组装并投递一条鼠标 INPUT，返回 SendInput 是否成功（注入 1 个事件）。
func sendMouse(flags uint32, dx, dy int32, data int32) bool {
	var in inputStruct
	in.typ = inputMouse
	mi := mouseInput{dx: dx, dy: dy, mouseData: uint32(data), dwFlags: flags}
	copy(in.u[:], unsafe.Slice((*byte)(unsafe.Pointer(&mi)), unsafe.Sizeof(mi)))
	r, _, _ := procSendInput.Call(1, uintptr(unsafe.Pointer(&in)), uintptr(unsafe.Sizeof(in)))
	return r == 1
}

func sendKey(vk uint32, scan uint16, flags uint32) {
	var in inputStruct
	in.typ = inputKeyboard
	ki := keybdInput{wVk: uint16(vk), wScan: scan, dwFlags: flags}
	copy(in.u[:], unsafe.Slice((*byte)(unsafe.Pointer(&ki)), unsafe.Sizeof(ki)))
	procSendInput.Call(1, uintptr(unsafe.Pointer(&in)), uintptr(unsafe.Sizeof(in)))
}
