# copywhere

**在几台 Windows 电脑之间同步剪贴板和文件，并共用一套键鼠。**

copywhere 是一个单文件、点对点直连的局域网工具：无需账号，无需中转服务器，数据只在你自己的设备之间传输。

[![Release](https://img.shields.io/github/v/release/snowtraces/copywhere?label=release)](https://github.com/snowtraces/copywhere/releases/latest)
[![Platform](https://img.shields.io/badge/platform-Windows-blue)](#系统要求)
[![Go](https://img.shields.io/badge/Go-1.26.4%2B-00ADD8?logo=go&logoColor=white)](go.mod)
[![License](https://img.shields.io/github/license/snowtraces/copywhere)](LICENSE)

![copywhere 工作台](docs/images/wails-workspace.png)

## 特性

- **剪贴板与文件自动同步**：复制文本、富文本、截图或体积不超过阈值（默认 10 MB）的文件，已配对且在线的电脑会自动收到，直接 `Ctrl+V` 即可粘贴。
- **手动发送不设阈值**：拖入窗口、选择文件，或在资源管理器右键选择「用 copywhere 发送」。多文件和文件夹自动打包，对端自动解包；单文件上限 4 GB。
- **按需发现 + 配对认证**：平时不广播；配对时双方在 30 秒窗口内完成搜索和人工确认。已配对设备保存地址并自动保持连接。
- **桌面窗口与系统托盘**：内置传输时间线、设备管理、屏幕布局、消息搜索、收藏、本地数据管理和运行日志；支持置顶吸边的「简约」窄面板。
- **离线语音输入（默认关闭）**：按住快捷键说话，松开后用本机 SenseVoice 模型识别并输入到当前窗口；首次启用按需下载约 250 MB 的模型和运行库。
- **鼠标键盘跨屏（实验性）**：可选的软 KVM，把光标推向屏幕边缘即可控制相邻电脑，支持跨分辨率与多显示器。

## 系统要求

- Windows 10 1803+ 或 Windows 11（x64）
- [Microsoft Edge WebView2 Runtime](https://developer.microsoft.com/microsoft-edge/webview2/)（多数系统已预装）
- 消息库复用 Windows 自带的 `winsqlite3.dll`，无需额外安装或附带 DLL

## 快速开始

### 1. 下载并运行

从 [GitHub Releases](https://github.com/snowtraces/copywhere/releases/latest) 下载
`copywhere-v*-windows-amd64.exe`，可重命名为 `copywhere.exe`（下文示例使用该名称），
然后双击运行。首次启动会生成默认配置并打开桌面窗口；
关闭窗口后程序会收进系统托盘继续同步，再次双击可唤回已有窗口。

首次运行时 Windows 可能弹出防火墙提示，请允许专用网络访问。默认使用三个端口：

| 端口 | 协议 | 用途 |
| --- | --- | --- |
| 47830 | UDP | 设备发现 |
| 47831 | TCP | 文件与文本传输 |
| 47832 | TCP | 鼠标键盘跨屏 |

### 2. 配对两台电脑

1. 在电脑 B 的「设备」区域点击 **可被发现**（开启 30 秒广播窗口）。
2. 在电脑 A 点击 **搜索节点**，等待 B 出现在设备列表中。
3. 在 A 点击 B 的 **配对**，然后在 B 的确认框中点击 **接受配对**。

配对完成后，双方会记住彼此地址并自动保活，不再需要重新发现。未配对的节点无法传输内容。
详细操作见[使用指南](docs/usage.md#配对与发现)。

### 3. 开始使用

在两台电脑上分别复制文本或文件，或把文件拖进窗口即可发送。接收方会在接收目录保存文件并写回剪贴板。
右键菜单「用 copywhere 发送」会在窗口启动时自动注册，可在「设置 → 通用」关闭。

## 常用功能

### 命令行

同一份 exe 同时提供桌面窗口和命令行。窗口实例正在运行时，`nodes`、`send` 等命令会经本机命名管道交给它执行。

```powershell
copywhere.exe nodes                   # 查看在线节点
copywhere.exe send .\report.pdf       # 发送文件或文件夹
copywhere.exe send -text "hello"      # 发送文本
copywhere.exe status <任务 id>        # 查询已受理任务的结果
copywhere.exe doctor                  # 环境与配置自检
```

> 发布版是 GUI 子系统程序。PowerShell 脚本请使用管道获取输出和退出码（例如
> `copywhere.exe nodes | Out-File nodes.txt`），不要使用 `>`。

完整子命令、参数和示例见[使用指南](docs/usage.md#命令行参考)。

### 配置与本地数据

默认配置、配对记录、消息库、日志和接收文件都位于 `%USERPROFILE%\.copywhere\`。
「设置」页面中的修改会立即保存并生效。各文件的位置、配置项默认值和行为见[配置与数据](docs/configuration.md)。

### 首次运行提示

发布包未做代码签名，Windows SmartScreen 可能提示「无法识别的应用」。点击「更多信息 → 仍要运行」即可。
如果双击后没有出现窗口，请查看 `%USERPROFILE%\.copywhere\gui.log`，或运行 `copywhere.exe doctor`。
`run` 模式不提供图形界面和右键发送，不能在桌面会话之外作为系统服务运行；语音输入仅支持 Windows。

## 文档

- [使用指南](docs/usage.md) — 配对、桌面窗口、语音输入、跨屏、命令行与排障
- [配置与数据](docs/configuration.md) — 配置字段、默认值和本地文件
- [桌面窗口与架构](docs/desktop.md) — Wails v3 桌面壳、模块划分和存储设计
- [协议与设计](docs/protocol.md) — 发现、传输、配对、富文本和 KVM 协议
- [语音输入设计](docs/speech.md) — 快捷键状态机、离线识别、模型校验与限制
- [触控板手势（实验性）](docs/touchpad.md) — 精确式触控板双指滚动跨屏的实现与限制
- [版本发布流程](docs/release.md) — 构建、质量门禁和 GitHub Release
- [更新日志](CHANGELOG.md)

## 从源码构建

要求 Go 1.26.4+ 和 Windows。界面使用 Wails v3，前端为内嵌的静态资源，不需要 Node.js、npm 或 CGO。

```powershell
git clone https://github.com/snowtraces/copywhere.git
cd copywhere

# 开发构建（控制台子系统，便于查看日志）
go build -o copywhere-dev.exe ./cmd/copywhere

go test ./...
.\copywhere-dev.exe version
```

正式发布构建（`-tags production`、GUI 子系统、版本资源与校验步骤）见[版本发布流程](docs/release.md)。

## 参与贡献

欢迎提交 Issue 和 Pull Request。较大改动请先开 Issue 讨论。提交前请确保以下检查通过（`gofmt -l .` 应无输出）：

```powershell
go build ./...
go test ./...
go vet -unsafeptr=false ./...
gofmt -l .
```

## 安全与已知限制

- **仅支持 Windows x64**。项目按可信局域网内使用设计：发现报文和传输内容均未加密，配对令牌只解决准入认证。不要在不可信网络或共享网络中运行，也不要直接暴露到公网。
- **只与可信设备配对**。开启文本同步时，对端写入的 HTML/RTF 会被 Word、浏览器等应用解析；不确定时可在设置中关闭「文本同步」。
- **发现依赖 UDP 广播**。跨 VLAN、跨路由或开启 AP 隔离时可能无法自动发现；已配对设备可依靠记住的地址直连。各节点的发现端口必须一致。
- **语音输入**：首次启用需联网下载资源，识别为非流式、一次只处理一轮；管理员权限窗口可能因 UIPI 无法输入，且只做纯标点过滤。详见[语音输入设计](docs/speech.md)。
- **鼠标键盘跨屏仍属实验性**：对 UAC/锁屏等安全桌面无效；精确式触控板双指滚动默认无法转发，可在设置中开启实验性识别，但本机窗口仍会随之滚动。详见[触控板手势](docs/touchpad.md)。
- **消息历史不会自动清理**：消息库不会自动裁剪；「清屏」只是隐藏时间线，不会删除消息。清理本地数据请使用窗口的「数据」管理功能，或退出后手工管理 `messages.db`。

## 许可证

[MIT](LICENSE) © 2026 snowtraces
