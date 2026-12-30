# 配置与数据

copywhere 的默认数据目录是 `%USERPROFILE%\.copywhere\`（即 `~/.copywhere/`）。首次启动会自动创建配置并生成默认值；在窗口「设置」中保存的修改会立即生效，无需手工编辑文件。

## 文件位置

| 文件或目录 | 用途 |
| --- | --- |
| `config.json` | 本机配置，见下方字段表 |
| `peers.json` | 已配对节点、独立配对令牌和记住的地址；包含敏感凭证，请勿分享或提交 |
| `messages.db` | 消息历史、收藏状态和清屏基线（SQLite，使用系统自带的 `winsqlite3.dll`） |
| `wails-window.json` | 标准 / 简约界面、置顶、面板位置、吸边图标锚点和所在显示器 |
| `gui.log` | 桌面窗口的运行日志；超过 4 MB 后重建 |
| `files/` | 默认接收目录；每次传输建立独立的 `<时间戳>-<发送方名>` 子目录，截图放在其下的 `截图/` |
| `favorite-files/` | 收藏文件消息时保存的独立副本 |

语音输入的模型和运行库单独放在 `%AppData%\copywhere\models\SenseVoice-Small\` 与 `%AppData%\copywhere\dll\`，不受 `-config` 参数影响。

传给 `run`、`wails` 或 `send` 的 `-config` 可以指定另一份配置文件；配对记录、消息库和窗口状态会放在该配置文件所在目录。

## config.json

通常只需在窗口里修改设置。若要手工编辑 JSON，请先退出程序，修改后重新启动；不要把正在运行的实例和手工写入混用。

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `node_name` | 主机名 | 节点显示名称 |
| `discovery_port` | `47830` | UDP 发现端口；参与发现的所有节点必须一致 |
| `transfer_port` | `47831` | TCP 文件与文本传输端口 |
| `max_auto_copy_mb` | `10` | 剪贴板自动同步的容量阈值（MB）；`0` 表示不限制。手动发送不受此限制 |
| `receive_dir` | `%USERPROFILE%\.copywhere\files` | 接收文件保存目录 |
| `auto_paste` | `true` | 收到文件后是否自动写入本机剪贴板 |
| `text_sync` | `true` | 是否同步剪贴板文本和富文本 |
| `speech_input` | `false` | 启用全局语音输入；首次开启会下载识别资源 |
| `speech_hotkey` | `ctrl` | 语音快捷键：`ctrl`、`shift`、`ctrl_space` 或 `alt` |
| `speech_preprocess` | `true` | 识别前音频预处理（去直流与低频、带限重采样、轻声响度归一）；`false` 恢复旧的重采样链路，便于对比 |
| `speech_spatial` | `false` | 实验性双麦空间近场；需要双声道麦克风，并在不可用时回退单声道 |
| `shell_menu` | `true` | 注册资源管理器右键菜单「用 copywhere 发送」 |
| `announce_interval_sec` | `2` | 发现窗口内的广播 / 询问间隔（秒） |
| `discovery_window_sec` | `30` | 「可被发现 / 搜索节点」窗口时长（秒） |
| `paired_keepalive_sec` | `5` | 已配对节点之间的单播保活间隔（秒） |
| `peer_ttl_sec` | `12` | 超过该时长未收到消息即判为离线；实际取值不低于 `2 × paired_keepalive_sec` |
| `kvm_enabled` | `true` | 鼠标键盘跨屏开关；可由窗口或设置页热启停 |
| `kvm_port` | `47832` | KVM 监听端口 |
| `kvm_left` / `kvm_right` | 空 | 左 / 右边缘邻居的节点名；建议用「屏幕布局」配置，保存后会自动同步对端 |
| `kvm_entry_monitor` | `-1` | 被控入口的显示器下标；`-1` 表示主显示器 |
| `kvm_move_interval_ms` | `0`（等同 8） | 主控端移动合拍间隔（毫秒）；越小越跟手，但会增加带宽 |
| `kvm_reflow_step_ms` | `0`（等同 4） | 被控端重排注入节拍（毫秒）；`-1` 关闭重排，逐包直接注入 |
| `kvm_speed_percent` | `100` | 主控端位移速度百分比（可设 0–500，`100` 为基准；`0` 等同默认 `100`） |
| `kvm_edge_dead_zone` | `48` | 屏幕上下边缘不触发跨屏的死区高度（逻辑像素）；`0` 关闭 |
| `kvm_touchpad_gestures` | `false` | 实验性精确式触控板双指滚动转发；详见[触控板手势](touchpad.md) |
| `kvm_touchpad_speed` | `100` | 触控板滚动输出倍率百分比（可设 10–1000，`100` 为基准） |

## 端口与防火墙

| 端口 | 协议 | 用途 |
| --- | --- | --- |
| `discovery_port`（默认 47830） | UDP | 窗口期发现、搜索和已配对节点的保活 |
| `transfer_port`（默认 47831） | TCP | 文件、文本、配对请求和布局同步 |
| `kvm_port`（默认 47832） | TCP | 鼠标键盘跨屏会话 |

首次运行时请允许 Windows 防火墙的专用网络访问。只使用文件与剪贴板同步时，不必开放公网入口；本项目不支持也不建议把端口映射到公网。

## 配对记录

`peers.json` 由程序维护，每台设备分别保存对端地址、传输端口、配对时间和双方令牌。配对成功时写入，运行中会按学到的地址更新；解除配对或换网后可在「设备」里重新配对。一个节点如果进程重启，会以新的会话号处理旧的暂停发送状态。

## 消息与收藏

- 消息库默认保存在 `%USERPROFILE%\.copywhere\messages.db`；不设条数上限，也不会自动裁剪。
- 工作台一般只渲染清屏基线之后的最近 400 条消息；全库搜索仍能找到更早记录。
- 「清屏」只推进显示基线，不删除消息；清理接收目录或收藏区文件请使用顶栏「数据」。
- 收藏的文件消息会复制到 `favorite-files/<消息 ID 哈希>/`，取消收藏时一并删除副本。
- 退出程序后手工删除 `messages.db` 可以清空消息和收藏，但接收目录中的文件不受影响。
