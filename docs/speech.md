# 语音输入设计（SenseVoice 离线识别）

> 自 **v0.7.0** 起提供，仅支持 Windows。本文说明交互、快捷键状态机、圆形提示层、
> 录音与离线识别链路、模型资源校验及已知限制。

## 1. 目标与范围

- 在任意应用里**按住单个快捷键说话，松开后识别并输入到当前焦点位置**，不占用剪贴板。
- 识别在本机完成：模型与推理运行库按需下载，音频不上传云端、不保存历史。
- 默认关闭（`speech_input` 缺省为 `false`），首次启用后自动准备资源。
- 常见场景是临时口述一段文字，不替代完整的听写/会议记录工具。

## 2. 使用流程

1. 在「设置 → 语音输入」勾选启用，选择快捷键（默认 `Ctrl`，可选 `Shift`、`Ctrl+Space`、`Alt`）。
2. **按住**快捷键。纯修饰键会先等待约 160 ms 确认是单独按键，再显示圆形提示并开始采集；
   松开后提示变为「识别中」，识别完成后结果通过 `SendInput` 的 Unicode 事件写入当前焦点窗口。
3. 提示窗始终在**光标所在显示器**的右下角，距右边、底边各 100 逻辑像素（DIP），
   按该显示器缩放比换算为物理像素；高 DPI 下窗口保持正圆，不会贴出屏幕。
4. 文本注入前会去掉首尾空白；如果只剩标点/符号（例如 `。`、`？！`、`…`），不注入任何内容。
   正常文本（包括数字、英文和句中/句末标点）保持不变。

提示窗的状态：

| 状态 | 画面 | 文案 |
| --- | --- | --- |
| `starting` | 麦克风图标、呼吸光环 | 准备中 |
| `recording` | 随音量起伏的 5 根波形条、红色描边 | 松开结束 |
| `thinking` | 旋转的进度环 | 识别中 |
| `error` | 感叹号、暖色描边 | 无法录音 / 未识别到语音 / 识别失败 |

浮层透明背景只包含圆形内容；`prefers-reduced-motion` 下停用旋转与脉动。

## 3. 快捷键状态机

实现见 `internal/wailsui/speech_hotkey.go`，由 `app.go` 在 `input.SetKeyObserver` 上接入物理键盘事件。
回调线程只读原子快照，不获取配置互斥锁。

### 3.1 纯修饰键：Ctrl / Shift / Alt

- 修饰键的按下与松开**原样放行**，不返回 consume，因此 `Shift+C`、`Ctrl+C`、`Alt+Tab`
  等系统/第三方组合键不会被语音功能吞掉。
- 按下修饰键后进入 pending 状态；约 160 ms 内没有其他输入才真正显示浮层并开始录音
  （避免普通组合键闪一下提示）。
- 录音/待启动期间只要出现其他按键或鼠标按下（含滚轮），就**取消**本次录音并丢弃结果，
  不再转写；取消后修饰键松开只做状态清理，不会再次触发结束。
- 如果先按住其他键再按修饰键（或鼠标已按下），也不会误启动；`AnyMouseButtonDown`
  用来补查「先按住鼠标、再按修饰键」的场景。
- 状态机内部对左右修饰键归一化，但从不 consume 这些键。

### 3.2 Ctrl+Space

- 只有在只按住 Ctrl 的情况下再按下 Space 才视为触发；
  多带 Shift/Alt 或其他键时不触发。
- 只拦截该次 Space 的按下/重复/松开；Ctrl 的按下与松开仍放行。
- 若 Space 先按下再按 Ctrl，不构成触发。

### 3.3 Alt 与 Win32 系统菜单

主窗口聚焦时，单独按 Alt 会让 Windows 发送 `WM_SYSCOMMAND(SC_KEYMENU)`，进入系统菜单循环；
主窗口线程被占用后，浮层里的 Wails 回填调用会被拖住，看起来停在「识别中」。

Wails 的 `SC_KEYMENU` 处理会把「单独 Alt / F10」当作 F10 查本地按键绑定。主窗口注册一个
无操作的 `F10` 绑定（`suppressNativeMenuForAltHotkey`）后，`WndProc` 直接返回 0，不进入菜单循环。
该绑定只作用于 Copywhere 自己的窗口，不影响其他软件的 Alt 组合键；主窗口没有原生菜单栏，
F10 原本没有业务用途。

### 3.4 配置切换

- `Service` 用原子字段保存开启状态与快捷键编号；`NewService` 与 `SaveSettings` 在配置锁内刷新。
- 低级键盘/鼠标钩子线程只读原子值；即使 `SaveSettings` 正在做较慢的注册表/落盘操作，也不会卡住全局输入。

## 4. 录音与浮层

浮层页面 `internal/wailsui/frontend/speech-overlay.html` 同时负责录音与展示：

- `getUserMedia({audio:{channelCount:1, echoCancellation, noiseSuppression, autoGainControl}})` 打开单声道麦克风。
- `AudioContext` + `ScriptProcessorNode(4096,1,1)` 收集 `Float32Array` 输入块；
  不播放录音，只把无声音频输出到 destination 以驱动节点。
- `AnalyserNode(fftSize=256)` 取时域数据算 RMS，驱动波形条高度；无声音时仍有轻微呼吸。
- 松开后停止轨道、断开节点并关闭 `AudioContext`；保留 `AudioContext` 的**设备原始采样率**
  编码为 16 位单声道 PCM WAV，再 base64 交给 Go 的 `RecognizeSpeech`。浏览器不做重采样，
  避免最近邻抽样把 8 kHz 以上的高频噪声混叠折回语音频段。
- 设置页开启「双麦空间近场（实验性）」后，`getUserMedia` 改为请求
  `{channelCount:{exact:2}, echoCancellation:false, noiseSuppression:false, autoGainControl:false}`。
  实测 Chromium 只要打开 AEC/NS/AGC 中任一项，即便约束返回 2 声道，两个声道也会完全
  相同；因此空间模式必须关闭这三项。浮层按真实 `getSettings().channelCount` 收集 1/2 声道，
  写成多声道 PCM WAV；`exact:2` 失败时自动回退现有单声道约束。
- 每次开始创建独立 attempt 对象，异步回调通过对象身份与 `generation` 记号避免
  「已取消但迟到的结果」污染下一轮；取消时先取消动画帧，再释放所有音频资源。
- 当前一次只允许一个识别任务：`processing` 期间再次按快捷键不会开始新录音（见已知限制）。

### 4.1 Wails 提示窗

- 独立 `speech-hint` 窗口，96 DIP × 96 DIP，`Frameless`、`AlwaysOnTop`、`Hidden`、透明背景，
  不抢焦点（`WS_EX_NOACTIVATE`）、不进任务栏（`WS_EX_TOOLWINDOW`），并关闭 Aero 装饰。
- 在页面 runtime ready 后才显示，避免首次使用先闪空窗。
- 原生层先 `setFramelessDockStyle` 去掉标题栏样式（否则系统最小标题栏宽度会把它撑宽），
  再按 `placeSpeechOverlay` 计算出的物理正方形尺寸调用 `SetWindowPos`，并用
  `CreateEllipticRgn(0,0,size,size)` + `SetWindowRgn` 设置圆形窗口区域。
- 定位由 `placeSpeechOverlay` 纯函数计算：
  `size = round(96 * scale)`，`x/y = 显示器右下角 - round((96+100) * scale)`；
  缩放取 `input.Monitors()[].Scale`，支持负坐标与混合 DPI。
- 浮层无键盘可交互元素，状态由 `role="status"` 承载，供读屏播报。

## 5. 后端识别与文本注入

### 5.1 Wails 绑定 / 事件

| 接口 | 作用 |
| --- | --- |
| `SaveSettings({speech_input, speech_hotkey, speech_preprocess})` | 校验、落盘并刷新原子快照；开启后后台准备资源，立即返回 |
| `SpeechAssetsStatus()` | 返回 `{enabled, modelReady, modelBytes, dllReady, dllFiles, dllBytes}` |
| `PrepareSpeechAssets()` | 串行准备模型、词表与 DLL（状态页/`RecognizeSpeech` 共用） |
| `RecognizeSpeech(base64Wav)` | 检查开关与资源，解码临时 WAV，调用 SenseVoice，返回原始文本 |
| `TypeSpeechText(text)` | 注入前的文本清洗 + 发送 Unicode 到当前焦点窗口 |
| `HideSpeechHint()` | 原生隐藏提示窗（取消/错误超时后） |
| `SpeechInputEnabled()` / `SpeechHotkey()` | 原子快照读取（钩子线程与前端均可调用） |

- `cw:speech-progress`：`{kind:"model"|"dll", label, current, total}`，驱动设置页进度条。
- `cw:speech-assets`：`{status, error?}`，后台准备结束后通知前端刷新模型/DLL 状态与提示；
  失败时另有 `toast`，不会让已保存的配置返回「保存失败」。
- `cw:speech-key`（Go → 浮层）：`{down:true, hotkey}` 开始、`{down:false}` 结束、
  `{down:false, cancel:true}` 取消并丢弃。

### 5.2 识别运行时

- `RecognizeSpeech` 将 base64 解码为 WAV，写到 `%TEMP%\copywhere-speech-<unixnano>.wav`，
  `defer os.Remove` 保证结束后删除；不保存任何录音或转写历史。
- `runSenseVoice` 先调用 `preprocessSpeechWave`（`speech_audio.go`）做识别前音频预处理，
  输出始终为 16 kHz 单声道；正常响度音频不会被衰减，数字静音保持静音。设置页
  「语音输入 → 识别前音频预处理」默认开启，对应 `speech_preprocess=true`；关闭时
  `prepareSpeechForRecognizer` 走旧链路：最近邻抽样到 16 kHz、不做滤波或响度归一，
  仅用于关闭/开启对比，下一次录音生效。旧版 `config.json` 没有该字段时默认开启。
  1. **去直流与低频**：先在原始采样率上减去均值，再过 30 Hz 一阶高通（DC blocker），
     去掉直流偏置、话筒隆隆声与超低频噪声。
  2. **带限重采样**：Hann 窗 sinc 插值到 16 kHz（半径 24 个输入样本、1024 个分数相位，
     截止频率为 `0.9 × min(1, 目标/源采样率) × Nyquist`），下采样前先低通抗混叠；
     16 kHz 输入原样复制，不改写调用方切片。
  3. **语音段响度归一**：按 20 ms 帧计算 RMS，只统计不低于最响帧约 −12 dB 且高于
      `-66 dBFS` 绝对门限的活动帧，把有效语音 RMS 向约 `-20 dBFS`（0.10）的目标提升；
     最大增益约 `+24 dB`，并受 `0.96` 峰值上限约束（不削波、不用软失真）。已经足够响的
     输入、数字静音与极低电平底噪不放大；它不是动态压缩、噪声门或降噪器。
- 若 WAV 是双声道，`runSenseVoice` 改走 `preprocessSpatialSpeech`（`speech_spatial.go`）：
  两路各自去直流并重采样到 16 kHz；用归一化互相关估计整段录音的主导 TDOA（±24 样本），
  512 点 STFT / 50% 重叠，按主导方向做频域相位对齐，并用双声道复相干性与方向相位差
  做软掩模（最低 -26 dB），最后融合为单声道并做响度归一。它假设“按住快捷键先说话的
  最近者/主导者”占能量优势，**只能按方向和相干性筛选，不能可靠测物理距离**；同一方向
  的远处说话人、强混响与强非稳噪声仍可能通过。双麦模式关闭时完全走原单声道链路。
- `runSenseVoice` 在 `sherpaCallMu` 下用 `SetDllDirectory` 加载
  `onnxruntime.dll`、`sherpa-onnx-c-api.dll`，通过 `LoadDLL`/`FindProc` 调用
  `SherpaOnnxCreateOfflineRecognizer` 等 C API；模型、词表路径与配置布局对应
  sherpa-onnx v1.13.8（`RecognizeConfig` 608 字节，使用 ITN、CPU 2 线程）。
- 运行时布局与 C 结构体偏移按该版本锁定；升级 sherpa-onnx 时必须对照
  `c-api.h` 重新校验偏移并更新 `sherpaRuntimeSHA256`。
- 识别是整段（release-to-text），不是流式；期间 `thinking` 由前端显示，无中间结果。

### 5.3 文本预处理

`TypeSpeechText` 先调用 `prepareSpeechText`：

1. `strings.TrimSpace` 去掉首尾空白（保留段落内部换行/空格）。
2. 如果整个剩余文本没有任何 Unicode 字母或数字（只有标点、符号和空白，例如 `。`、`？！`、`…`），
   返回空串，**不调用输入注入**，浮层正常收起。
3. 其余文本原样通过（不删句末标点、不改大小写、不翻译）。

因此 `3.14`、`OK!`、`你好，世界。` 等正常内容不受影响。注入使用 `input.InjectUnicodeText`
（UTF-16 逐字符 `SendInput` 的 `KEYEVENTF_UNICODE`，不经过剪贴板）。

## 6. 模型与运行库资源

目录（`os.UserConfigDir()` → `%AppData%\copywhere`）：

```
%AppData%\copywhere\
  models\SenseVoice-Small\model.int8.onnx   # 原始下载名 model_q8.onnx
  models\SenseVoice-Small\tokens.txt
  dll\onnxruntime.dll
  dll\sherpa-onnx-c-api.dll
  dll\sherpa-onnx-cxx-api.dll
```

来源与完整性（v0.7.0 核验值）：

| 文件 | 大小 | SHA-256 |
| --- | ---: | --- |
| SenseVoice model_q8.onnx | 239,234,116 B | `6887cdd6fc94c3e4cb5aea8b62dead45229643708d20b8ec8a4a736dfb45f6af` |
| tokens.txt | 315,894 B | `f449eb28dc567533d7fa59be34e2abca8784f771850c78a47fb731a31429a1dc` |
| sherpa-onnx v1.13.8 win-x64 运行时归档 | — | `6dffdc715a4465b989446a6105265d2cb345e7101591a17d35534b6758f6e8dff` |

- 模型/词表来自 ModelScope `xiaowangge/sherpa-onnx-sense-voice-small`，下载地址固定到
  revision `86e8419945232992ca39d11fe98ede736531b977`（不再跟随可变 `master`）。
- 运行时归档下载自 `k2-fsa/sherpa-onnx` v1.13.8 的官方 GitHub Release，失败时依次尝试镜像；
  仅按固定文件名从 tar.bz2 提取上述 3 个 DLL。
- 下载先写 `<path>.download`，校验大小下限 + SHA-256 通过后才原子替换正式文件；
  校验失败不会覆盖旧文件，且不会判定为 ready。
- `speechAssetsStatus` 与 `PrepareSpeechAssets` 共用 `speechFileMatches`（大小下限 + SHA-256）；
  按 `路径 + 文件大小 + mtime` 在进程内缓存摘要，避免每次识别/状态查询都重读 239 MB 模型；
  文件被替换或 mtime 变化时重新计算摘要。
- 任何时刻只有一个下载任务（`speechAssetsMu`），后台调度另有 `speechPreparing` CAS 去重。
  开启语音后的任意成功保存、应用启动（已启用时）都会尝试准备；下载失败后可重试。
  首次启用需要联网下载约 250 MB 资源；下载完成后可离线使用。

## 7. 失败处理与边界

- 无法打开麦克风 → 错误态「无法录音」，之后自动隐藏；资源下载失败 → 后台 toast +
  `cw:speech-assets` 的 `error` 字段。
- 识别为空或只有标点 → 不注入；识别抛出错误 → 「识别失败」短暂显示后隐藏。
- 取消时停止音轨、断开 WebAudio 节点、关闭 AudioContext、停止 rAF；取消后返回的识别/输入结果
  会被 generation 校验丢弃。
- 应用以低完整性启动会被拒绝运行（沿用 `cmd/copywhere` 完整性保护）；向更高完整性（管理员）
  目标窗口输入可能被 UIPI 拦截。
- 暂存 WAV、模型与词表校验失败的文件都不会进入已就绪状态。

## 8. 已知限制与后续

- **Windows only**：依赖 Win32 低级键盘/鼠标钩子、`SendInput`、`SetWindowRgn` 和 sherpa-onnx Windows DLL。
- **非流式 + 单任务**：识别中再次按快捷键会被忽略，不会排队或并行；长语音的首字延迟随音频长度增加。
- **焦点目标**：文本在识别结束时注入到当时的前台窗口；识别期间切换窗口会把文本写到新窗口。
- **首次下载 ~250 MB**，需要网络；当前没有离线安装包/手动指定模型目录的 UI。
- 音频前端只有确定性的去直流、带限重采样与语音段响度归一，没有神经网络降噪、去混响或
  动态压缩；杂音很强、混响明显、方言/口音和多说话人仍没有特殊优化。浏览器侧继续使用
  `echoCancellation`、`noiseSuppression`、`autoGainControl`，不做额外谱减或噪声门，
  避免损伤轻声辅音。
- 双麦空间近场为实验性原型：依赖设备暴露 ≥2 个输入声道且需绕过浏览器 AEC/NS/AGC；
  目前没有真实房间数据标定，不能保证消除同方向或强混响的远处人声。
- 为让单独 Alt 不触发系统菜单，主窗口内 F10 不再作为菜单激活键（本就是无原生菜单的 frameless UI）。
- 语音文本仅做空白/纯标点过滤，不做标点修复、润色或敏感词过滤。

## 9. 验证

自动测试（`internal/wailsui`）：

- `speech_hotkey_test.go`：Shift 单击/组合取消/先按键再 Shift、Shift+鼠标、Ctrl+Space 精确触发、重置取消。
- `speech_overlay_test.go`：各 DPI/负坐标/缺省 scale 的 `placeSpeechOverlay` 与右下 100 DIP 约束。
- `speech_audio_test.go`：重采样通带增益、10 kHz 抗混叠抑制、16 kHz 原样复制；
  去直流、轻声归一、数字静音与尖峰保护；48 kHz 轻声输入端到端电平。
- `speech_spatial_test.go`：双声道 WAV 解码、时移估计、同相双声道重建、对偏向另一方向的
  干扰源抑制。
- `speech_runtime_test.go`：原子快照读取不被配置锁阻塞、保存判空/刷新、资源后台准备不阻塞保存与失败后重试。
- `speech_integrity_windows_test.go`：SHA-256 校验、错误内容不覆盖旧文件、缓存随 size/mtime 失效、固定 revision。
- `speech_text_test.go`：纯标点/符号丢弃、有效文本 trim 后注入。
- `native_menu_test.go`：主窗口注册无副作用的 F10 绑定以拦截 `SC_KEYMENU`。

常用命令：

```powershell
go test ./internal/wailsui -count=1
go test -race ./internal/wailsui -count=1
go test ./...
```

手工回归时可重点覆盖：设置页开关状态与进度、三种以上 Windows 缩放比/副屏位置、
主窗口与其他应用中按住 Alt / Shift / Ctrl / Ctrl+Space、组合键不产生文本、
单独标点的识别结果不输出、取消录音后无迟到文本。

更完整的发布/构建信息见 [release.md](release.md)；桌面壳与 Wails 架构见
[wails-ui.md](wails-ui.md)。
