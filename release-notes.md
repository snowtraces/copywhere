# copywhere v0.7.1

发布日期：2026-12-28

## 主要变化：程序体积缩减约 24%

- 发布包从 v0.7.0 的 **17,930,752 B（17.1 MiB）** 缩小到 **13,590,016 B（13.0 MiB）**，
  共减少 **4,340,736 B（约 4.14 MiB，-24.2%）**。
- **SQLite 改为复用 Windows 自带的 `winsqlite3.dll`**：不再把整个 SQLite 引擎编进 exe，
  `go.mod` 移除 `modernc.org/sqlite` 及其传递依赖；表结构、WAL、`messages.db` 文件格式
  与现有数据保持兼容，升级无需迁移消息库。
- **发布构建启用 `-tags production`**：使用 Wails 生产版运行时，不再嵌入
  `runtime.debug.js` 等开发辅助代码，再节省约 577 KB。

## 修复

- **前端版本号修复**：顶栏和「关于」不再把 `v0.7.0` 显示成 `vv0.7.0`；
  兼容带 `v`/不带 `v` 的版本字符串及 `dev`。

## 升级须知

- 直接替换 exe 即可，`messages.db` 与配置无需改动；原有的消息、收藏、搜索、清屏基线
  与语音输入资源继续沿用。
- 消息库现在依赖 Windows 自带的 `winsqlite3.dll`（Windows 10 1803+ / Windows 11
  系统目录已提供），发布包不附带 SQLite DLL。
- 语音输入的模型与运行库（约 250 MB，首次启用下载）仍保存在
  `%AppData%\copywhere`，不受本次升级影响。

## 系统要求

- Windows 10 1803+ / Windows 11，系统需安装 Microsoft Edge WebView2 Runtime（一般已预装）。
- 语音输入仅支持 Windows；首次启用需联网下载模型与运行库，之后可离线使用。

完整变更详见仓库中的 `CHANGELOG.md`；语音输入设计见 `docs/speech.md`。
