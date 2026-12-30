# 版本发布流程

本文描述 copywhere 的标准发版步骤。前置条件：Go 1.26.4+、goversioninfo、git 推送权限、
gh CLI（仅创建 GitHub Release 需要；也可用 `GH_TOKEN` 环境变量替代登录态）。

## 1. 整理版本内容

- 确认所有待发布改动已合入 `main` 并推送。
- 在 `CHANGELOG.md` 顶部新增 `## vX.Y.Z (YYYY-MM-DD)` 小节，整理条目
  （新增 / 修复 / 其他）；若无破坏性变更，修订号 +1（`v0.2.0 → v0.2.1`），
  有新功能可升次版本号（如 KVM 加入即 `v0.1 → v0.2`）。
- 同步检查 README、`docs/usage.md`、`docs/configuration.md` 与 `docs/protocol.md`
  中的阈值、端口、配置项和协议字段是否与代码一致。

## 2. 质量门禁

```powershell
go build ./...                 # 编译
go build -tags production ./... # 发布标签下的编译
go test ./...                  # 全部单元测试
go vet -unsafeptr=false ./...  # 静态检查（unsafeptr 关闭原因见 internal/clip 包注释）
gofmt -l .                     # 格式检查，输出应为空
```

## 3. 构建产物

先把 `cmd/copywhere/versioninfo.json` 中的 FileVersion 和 ProductVersion 同步到发布版本，
再从仓库根目录重新生成 Windows 版本资源：

```powershell
goversioninfo -o cmd/copywhere/rsrc_windows_amd64.syso cmd/copywhere/versioninfo.json
```

这一步确保 exe 属性页中的文件版本与产品版本匹配发布版本；只设置 Go 的 `-ldflags` 版本
不会更新 Windows 资源属性。

发布主产物是**一个** GUI 子系统 exe（双击不弹控制台），命令行也用同一个 exe。
默认关闭语音输入时不加载或下载 sherpa-onnx DLL；开启后程序动态加载下载到
`%AppData%\copywhere\dll` 的 DLL，并把 SenseVoice 模型保存在
`%AppData%\copywhere\models\SenseVoice-Small`。语音输入的状态机、固定模型 revision/SHA-256、
圆形提示层与限制见 [speech.md](speech.md)。
消息库直接复用 Windows 自带的 `winsqlite3.dll`（Windows 10 1803+ / 11 的系统目录），
发布包不附带 SQLite DLL。
窗口实例在跑时经命名管道委派给它执行并等待结果，没有实例时进程内独立执行。
脚本取输出请用管道（`| Out-File`），不要用 `>`。

```powershell
$v = "vX.Y.Z"   # 与 CHANGELOG / git tag 保持一致

# 主产物：GUI 子系统（不要加控制台，否则双击会闪黑框）
go build -trimpath -tags production -ldflags "-s -w -H windowsgui -X copywhere/internal/app.Version=$v -X main.buildFlavor=gui" `
  -o copywhere-$v-windows-amd64.exe ./cmd/copywhere

```

`-tags production` 会让 Wails 使用生产版前端运行时并裁掉 `runtime.debug.js` 与开发辅助代码，
比不带该标签的构建小约 0.56 MB；发布主产物必须带它。

发布前在 PowerShell 里实测：

```powershell
.\copywhere-$v-windows-amd64.exe version                 # 输出 vX.Y.Z（裸调用异步，仅供肉眼确认）
.\copywhere-$v-windows-amd64.exe version | Out-File o.txt # 管道：等待 + 有内容
.\copywhere-$v-windows-amd64.exe bogus 2>&1 | Out-File b.txt; $LASTEXITCODE  # 2

```

为什么主产物是 GUI 子系统：控制台子系统能被 PowerShell 正确等待，但双击时 Windows
必然先创建控制台窗口（闪黑框）；GUI 子系统双击干净，代价是裸调用与 `>` 不可靠
（PowerShell 不等待、不传句柄）。命令行因此既支持"委派给窗口实例并等待结果"，
也建议脚本一律用管道（`>` 与裸调用对 GUI 子系统进程不可靠）。
exe 图标与版本信息由 `cmd/copywhere/rsrc_windows_amd64.syso` 自动嵌入，无需额外步骤。

产物运行需要系统 WebView2 运行时（Win10 1803+ / Win11 一般自带）；发布说明中应保留该前提。

产物命名规范：`copywhere-$v-windows-amd64.exe`。产物只进 GitHub Release 附件，
**不要提交进 git 仓库**。

## 4. 提交与打标签

```powershell
git add -A
git commit -m "release: vX.Y.Z"
git tag -a vX.Y.Z -m "copywhere vX.Y.Z"
git push origin main --follow-tags
```

## 5. 创建 GitHub Release

```powershell
gh release create vX.Y.Z .\copywhere-vX.Y.Z-windows-amd64.exe `
  --title "copywhere vX.Y.Z" --notes-file release-notes.md
```

- `release-notes.md` 内容取自 CHANGELOG 对应版本小节（面向用户的措辞）。
- gh 未登录时：`gh auth login --with-token` 需要 `read:org` scope；若用
  Git 凭据管理器里已有的 OAuth token（缺该 scope），改为在单条命令前设置
  `$env:GH_TOKEN = <token>`，不要尝试存储登录态。

## 6. 发布校验

```powershell
gh release view vX.Y.Z    # 确认 tag、说明、资产齐全
```

下载附件后运行 `copywhere version`（应为 `vX.Y.Z`）并双击 `copywhere`（应无黑框、正常出窗口）。最后把新 exe 部署到
各节点替换旧版（KVM/传输协议有变更时，**所有节点必须同步升级**）。

## 快速检查清单

- [ ] CHANGELOG 已定稿（版本号 + 日期）
- [ ] README 与使用、配置、协议文档中的事实已同步
- [ ] build / test / vet / gofmt 全部通过
- [ ] 产物 version 输出正确
- [ ] tag 已推送（`git ls-remote --tags origin` 可见）
- [ ] Release 附件可下载、说明完整
- [ ] 各节点已部署新版本
