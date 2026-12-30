# 桌面窗口与架构

copywhere 只有一个图形界面：基于 Wails v3 的 Windows 桌面窗口。核心服务、托盘、窗口和前端资源都在同一个进程内，不需要 Node.js 或本地 HTTP 服务。

## 界面

- **标准界面**：工作台、设备坞、屏幕布局、设置和运行日志。
- **简约界面**：320×520 的窄面板，可使用 `Ctrl+M` 切换；可置顶，拖到屏幕左右边缘会收起为 64×64 图标。面板与图标分别记忆位置。
- **系统托盘**：关闭主窗口只隐藏窗口，核心服务继续运行；菜单可重新打开窗口、暂停 / 恢复自动同步、打开接收目录或退出程序。
- **主题与可访问性**：深浅双主题；`Esc` 关闭弹层，配对确认必须明确选择，搜索框和对话框支持键盘操作。

![copywhere 工作台](images/wails-workspace.png)

屏幕布局与设置页面：

![copywhere 屏幕布局](images/wails-layout.png)

![copywhere 设置](images/wails-settings.png)

![copywhere 简约界面](images/wails-mini.png)

界面截图中的节点名、IP 和传输记录均为演示数据。

## 模块划分

```text
cmd/copywhere/        命令行入口、单实例、托盘启动、日志与 doctor
internal/app/         核心组装、发现 / 传输 / 剪贴板 / KVM 的生命周期
internal/discovery/   UDP 按需发现、节点表、稳定指纹和地址维护
internal/transport/   TCP 文件 / 文本 / 富文本传输与配对握手
internal/trust/       逐对配对令牌与 peers.json
internal/clip/        Win32 剪贴板读写、事件监听与富文本
internal/monitor/     剪贴板监控、阈值判断与防回环
internal/kvm/         鼠标键盘跨屏会话、光标映射和布局同步
internal/input/       全局输入事件、按键注入与实验性触控板 Raw Input
internal/shellmenu/   资源管理器右键菜单注册
internal/ipc/         本机命名管道（右键发送、任务委派、二次启动）
internal/panel/       事件总线、配置应用、图标和 Shell 辅助
internal/record/      收发记录视图
internal/store/       SQLite 消息与收藏存储
internal/diag/        心跳、诊断快照、环形日志和协程栈转储
internal/wailsui/     Wails 应用、绑定服务、窗口、托盘、语音与内嵌前端
internal/config/      配置结构与默认值
internal/bytesize/    字节数格式化
tools/icon/           图标生成脚本
docs/                 用户与维护者文档
```

## 通信模型

- **前端 → Go**：WebView2 通过 Wails 的进程内绑定直接调用 `wailsui.Service` 的方法，不监听本地 HTTP 端口。
- **Go → 前端**：使用 Wails 事件推送：
  - `cw:event`：与核心事件总线同构的日志、传输、进度和配对请求；
  - `cw:toast`：短提示；
  - `cw:ui`：界面模式、位置、置顶和收起状态；
  - `cw:speech-progress`、`cw:speech-assets`、`cw:speech-key`：语音资源下载与提示层状态。
  - 节点和状态快照会周期刷新，作为事件之外的兜底。
- **拖放与粘贴**：Go 端直接接收拖放的本地路径；在输入框粘贴文件时读取系统剪贴板的 `CF_HDROP`，无需先上传到临时目录。
- **IPC**：右键发送、命令行任务和二次启动通过本机命名管道与运行中的实例通信。`run` 模式不创建窗口 IPC。

## 窗口生命周期

- 关闭按钮触发隐藏窗口并取消本次关闭，程序继续驻留托盘；托盘的「退出」才会保存状态并结束进程。
- 再次启动 exe 时先通过命名管道唤醒已有实例；管道不可用时按同名的 Wails 窗口枚举兜底。简约模式若已吸边收起，会先展开面板。
- 窗口尺寸、模式、置顶、吸边侧、面板和图标位置连同显示器名写入 `wails-window.json`。启动时按同一份状态恢复，显示器不存在时回退到最近屏幕并夹回工作区。
- 主窗口为无边框窗口；简约模式隐藏系统标题栏，回到标准界面时恢复可缩放样式。

## 本地存储

消息和收藏统一保存在 `%USERPROFILE%\.copywhere\messages.db`，由 `internal/store` 通过 Windows 自带的 `winsqlite3.dll` 访问，不需要 CGO 或随包 DLL。数据库使用 WAL 与 `synchronous=NORMAL`；数据库无法打开时退化为仅内存模式，收发和界面展示仍可继续，但搜索与收藏会报错。

- 时间线只展示清屏基线之后的最近 400 条消息，搜索范围是整个数据库。
- 清屏只更新 `meta` 中的基线，不删除消息。
- 收藏状态保存在 `messages` 表的 `fav` 列；文件消息的收藏副本保存在 `favorite-files/`。
- 新消息到达即入库，没有自动裁剪或容量上限。文件与目录说明见[配置与数据](configuration.md)。

## 构建与调试

要求 Go 1.26.4+、Windows 10 1803+ 或 Windows 11，运行时需要 WebView2。前端为 `internal/wailsui/frontend/` 下由 `go:embed` 内嵌的 HTML/CSS/JS，不需要 npm 或前端 bundler。

```powershell
# 开发构建（控制台子系统）
go build -o copywhere-dev.exe ./cmd/copywhere

# 冒烟测试：隔离端口与配置，窗口启动后自动退出
.\copywhere-dev.exe wails -config .\smoke-config.json -smoke 8s
```

- 设置 `CW_WAILS_DEBUG_PORT=9222` 可开启 WebView2 远程调试，供自动化或 CDP 检查。
- 设置 `CW_WAILS_DEVTOOLS=1` 可在启动时打开开发者工具。
- 窗口日志写入 `%USERPROFILE%\.copywhere\gui.log`；`go test ./...` 为完整测试入口。

正式发布构建和版本资源步骤见[版本发布流程](release.md)。
