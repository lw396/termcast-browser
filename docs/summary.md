# `termcast-browser` 需求与架构概要

> 领域术语见根目录 `GLOSSARY.md`，关键架构权衡记录见 `docs/adr/`。

## 1. 项目定位与解决的痛点

面向在**本地或无头 Linux 服务器**上运行 AI Coding Agent（Playwright / `agent-browser` / MCP 等第三方工具）的开发者，提供一个**个人浏览器（Personal Browser）**，直接在终端内低延迟浏览、监看并随时人工接管（支持纯本地直连与远端 SSH/QUIC 两种模式）。

- **个人浏览器 + 人机互不干扰**：在标准无头 Chrome 单 Profile（持久化 `--user-data-dir`）下共享真实登录态与 Cookie，通过 **Host Daemon** 内置的薄 CDP 代理划分 **User Space**（人类日常浏览）与 **Agent Space**（AI Agent 后台自动化），第三方工具零改造即插即用且绝不抢占人类焦点或误伤个人标签页。
- **消除传统 SSH 终端位图卡顿**：本地模式直接无损原始帧直通（免编解码、免 `ffmpeg`）；远端模式采用 **H.264/VP8 帧间压缩流**——**阶段 1** 通过全自动 SSH `stdin`/`stdout` 二进制流实现零端口、零配置、零手动转发即开即用，**阶段 2** 在同一套传输抽象上增加 `quic-go` UDP 直连快路径（先 SSH 出首帧、300ms 并发探测通即同会话热升级并关闭 SSH，不通静默留在 SSH）。
- **零门槛开箱即用**：坚持 `CGO_ENABLED=0` 纯 Go 单二进制 + 2 行终端原生字符顶栏 + Kitty Graphics Protocol (`t=s`) 零拷贝网页画布；全部依赖与插件均在**用户空间零 `sudo`** 自动安装（Chrome for Testing、静态 `ffmpeg`、远端同版本 GitHub Release 同步、内嵌式 Rex/Herdr 可扩展插件）并实时呈现下载进度。

---

## 2. 核心功能需求

### 2.1 远端守护与连接桥（`termcast-browser serve` / `connect`）

- **`Personal Browser` 托管**：自动探测本机 Chrome / Chromium / Playwright Chromium，拉起并守护无头 Chrome（异常崩溃自动拉起），默认持久化 `--user-data-dir` 至 `$XDG_DATA_HOME/termcast-browser/profile`（回退 `~/.local/share/termcast-browser/profile`）；同时支持可选 `--cdp-url` 附着外部已有浏览器（附着模式下退出时不杀进程）。
- **薄 CDP 代理与 `Workspace` 隔离**（详见 `docs/adr/0001`）：
  - 真实 Chrome 监听内部端口，**Host Daemon** 对外暴露标准 CDP 代理 `127.0.0.1:9222`。
  - 默认连接落入默认 **Agent Space**，支持标准路径 `/spaces/<name>` 隔离多个并行 Agent；代理自动过滤 **User Space** 标签页、拦截 `Page.bringToFront` / `Target.activateTarget` 防止抢占 **Viewer** 的 **Focused Page**。
  - 人类接管某个 **Agent Space** 并主动开启“暂停 Agent”时，代理对 Agent 的写操作立即返回清晰可读的标准 CDP JSON-RPC 错误，告知大模型 Agent 人类正在接管，直至人类交回控制权。
- **按页采集与编码推流**（详见 `docs/adr/0004`）：
  - 通过 CDP `Page.startScreencast` 仅附着到当前 **Focused Page** 的 `sessionId`（先 `ScreencastFrameAck` 再解码、只保留最新帧、静止首帧用 `Page.captureScreenshot` 兜底），切换标签时动态重绑。
  - **本地模式**走本机 Unix Socket 无损 `raw` 原始像素帧直通（跳过编解码，无需 `ffmpeg`）；**远端模式**通过 `internal/media` 接口封装外部 `ffmpeg` 子进程编码为 H.264 / VP8，支持视口变化动态重配、硬件编码器自动探测与试编验证（`h264_videotoolbox` / `h264_nvenc` / `h264_vaapi`，失败自动回退软件编码）、动态码率与 `request_keyframe`（PLI）快速恢复。
- **无感按需启动与双传输演进**（详见 `docs/adr/0003`、`docs/adr/0005`）：
  - `termcast-browser connect` 由本地 `attach` 经 SSH 自动拉起：若远端缺 Chrome / `ffmpeg`（且未禁自动安装），先在 `connect` 前台下载并实时把进度输出到 SSH `stderr`，依赖就绪后再后台 detached 拉起 **Host Daemon** 并桥接 SSH `stdin`/`stdout` 到本机 Unix Socket。
  - 阶段 2 在 `protocol.Version = 1` 向后兼容扩展与同一套 `internal/transport.Session` 接口下引入 `quic-go` UDP 快路径：`Host Daemon` 默认监听 UDP `:9223`（被占自动降级随机端口，支持 `--quic-addr` 覆盖或 `off` 关闭）；SSH `ServerHello` 下发候选 UDP 地址、SPKI 证书指纹与 10s 一次性 Token；客户端先经 SSH 出首帧同时 300ms 并发探测 UDP，成功则在同一 **Viewing Session** 内原子热升级（1 条可靠控制流 + 可 `CancelWrite` 取消的独立视频单向流 + PLI）并优雅关闭 SSH，不通则静默留在 SSH。
- **差异化视口响应与输入注入**：
  - 接收本地键鼠事件并经 CDP `Input.dispatchMouseEvent` / `Input.dispatchKeyEvent` 注入当前 **Focused Page**。
  - **User Space** 页面跟随本地终端像素尺寸通过 `Emulation.setDeviceMetricsOverride` 实时调整视口；**Agent Space** 页面保持 Agent 原始视口不变，由本地 **Viewer** 等比缩放显示并换算鼠标坐标，不破坏 Agent 页面布局。

### 2.2 本地客户端（`termcast-browser [attach [ssh-host]]`）

- **本地直连与远端零配置建连**：
  - 无参数 `termcast-browser` 或 `termcast-browser attach` 进入**本地模式**，直接连接/懒启动本机 **Host Daemon** Unix Socket（绕过 SSH）。
  - 传入 `<ssh-host>` 进入**远端模式**，复用本地 `~/.ssh/config`、`ProxyJump` 与 `ssh-agent` 自动建连；若远端未安装二进制，按本地同版本自动引导远端从 GitHub Releases 下载并校验 SHA256 至 `~/.local/bin/termcast-browser`（版本差异时提示更新磁盘文件，**绝不静默杀运行中的 `Host Daemon`**）。
  - 所有本地/远端自动下载均在进入 Alternate Screen 之前于本地终端实时展示进度，支持 `Ctrl+C` 中止清理。
- **原生终端 TUI 顶栏 + 零拷贝网页画布**：
  - **第 1–2 行原生终端字符顶栏**：第 1 行标签栏（区分 **User Space** / **Agent Space**，支持鼠标点击切换、新建、关闭），第 2 行地址栏与导航（后退/前进/刷新 + URL 编辑，直接复用终端原生锐利字体与中文 IME，支持 OSC 10/11 自适应主题与 OSC 2 标题同步）。
  - **第 3 行起纯网页画布**：支持本地无损原始帧直通与远端 H.264 / VP8 解码，优先通过 **POSIX 共享内存（`t=s` + 缓冲池复用）+ 同步输出 `\x1b[?2026h ... \x1b[?2026l`** 经 Kitty Graphics Protocol 零拷贝绘制；启动探测不支持 `t=s` 时依次降级至 `t=f`（临时文件）→ `t=d,o=z`（zlib+base64 内联）。
- **焦点、键位与日常交互体验**：
  - 开启 **Kitty Keyboard Protocol** 与 **SGR Mouse Mode**；画布态下除极简本地控制键外（`Ctrl+Q` / `Ctrl+\` 断开、点击或 `Ctrl+Shift+L` 编辑地址栏、`Ctrl+Shift+T`/`W`/`Ctrl+Tab` 管理标签与 Space、`Ctrl+Shift+P` 暂停/交回 Agent），其余按键（含 `Ctrl+C`、`Esc`）全部透传给远端网页。
  - **剪贴板双向同步（阶段 2）**：Bracketed Paste 经单条 `paste` 控制消息调用 CDP `Input.insertText` 一次性注入；远端网页复制内容回传并通过 OSC 52 写入本地剪贴板（弹 `Copied` toast）。
  - **断线自动重连（阶段 2）**：意外断连时保持画布与顶栏不退出，按指数退避（1s→10s，支持 `r` 立即重试、`Ctrl+Q` 退出）重连恢复当前 **Focused Page**；收到服务端 `session_preempted`（被新 **Viewer** 抢占）时直接优雅退出防止互抢死循环。
  - **HiDPI 与缩放（阶段 2）**：监听终端 `SIGWINCH` / `TIOCGWINSZ`，支持 `--dpr auto|<float>` 区分 CSS 视口与物理像素尺寸，支持 `Ctrl+=` / `Ctrl+-` / `Ctrl+0` 调整缩放（保持 **Agent Space** 原始视口布局不被破坏）。

### 2.3 可扩展终端复用器插件与一站式配置（`setup` / `doctor` / `plugin`）

核心能力完全收敛在 `termcast-browser` 单二进制中，通过可注册的 `internal/plugin` 适配器层统一支持多个终端工具（通过 `//go:embed` 内嵌脚本，无需 clone 仓库，全程零 `sudo` 用户空间配置并带备份与标记块幂等写入）：

- **Rex 适配器（`plugins/rex`，已实现）**：基于 `rex` CLI 与内嵌 Lua 脚本，快捷键（默认 `shift+ctrl+b`）在右侧分屏打开浏览器；检测到 SSH 时连远端，未检测到 SSH 时自动回落本地模式。
- **Herdr 适配器（阶段 2）**：通过 `~/.config/herdr/config.toml` 的 `[[keys.command]]` 调用内置 `termcast-browser plugin open herdr`，默认右侧分屏（支持配置为 `popup`），同样支持 SSH 远端与无 SSH 本地回落。
- **未来扩展**：统一 `Adapter` 接口预留给 `tmux`、`zellij`、`wezterm`、`kitty` 等工具；配合 `termcast-browser setup`（一站式安装浏览器/ffmpeg/插件，支持 `--dry-run` 与 `--uninstall`）和 `termcast-browser doctor`（依赖、Linux 缺失 `.so` 提示、硬件加速、Kitty Graphics 与插件状态自检）。

---

## 3. 目录结构与模块规划

### 3.1 仓库目录树

采用 Go 惯例的**扁平 `internal/` + 顶层 `plugins/`** 结构，按高内聚子系统划分模块边界：

```text
termcast-browser/
├── main.go                          # 进程入口与信号上下文 (SIGINT / SIGTERM)
├── GLOSSARY.md                      # 统一领域术语表
├── go.mod
├── go.sum
├── internal/
│   ├── version/                     # 阶段 2：编译期版本号注入与 Release 匹配
│   ├── cli/                         # CLI 路由与参数解析 (urfave/cli/v2)
│   │   ├── cli.go                   # App 定义与子命令注册（无参默认本地模式）
│   │   ├── serve.go                 # `termcast-browser serve`
│   │   ├── connect.go               # `termcast-browser connect` (前置依赖安装 + SSH stdio 桥接 + 懒启动)
│   │   ├── attach.go                # `termcast-browser attach [ssh-host]` (本地/远端)
│   │   ├── setup.go                 # 阶段 2：`setup` / `doctor` / `plugin open <name>`
│   │   └── ...
│   │
│   ├── setup/                       # 阶段 2：用户空间依赖下载（Chrome for Testing / 静态 ffmpeg / 远端同步 + 实时进度）
│   ├── plugin/                      # 阶段 2：可扩展终端复用器适配器注册表（Rex / Herdr / 未来 tmux 等）
│   │
│   ├── protocol/                    # 跨端共享数据契约（零重依赖，Version=1 向后兼容扩展）
│   │   ├── hello.go                 # ConnectHello / 传输协商（含阶段 2 QUIC 引导参数）
│   │   └── control.go               # 控制消息：Mouse / Key / Resize / Navigate / Tab / Takeover / State
│   │
│   ├── transport/                   # 跨端传输抽象（阶段 1 SSH stdio，阶段 2 + QUIC UDP）
│   │   ├── session.go               # 统一的 Session 接口（VideoPacket + ControlMessage）
│   │   ├── ssh_stream.go            # 二进制帧多路复用流（经 SSH stdin/stdout 或 Unix Socket）
│   │   └── quic.go                  # 阶段 2：quic-go UDP 快路径（探测通升级，不通留 SSH）
│   │
│   ├── media/                       # 视频编解码抽象层（H.264 / VP8，v1 基于 ffmpeg 子进程）
│   │   ├── frame.go                 # 原始像素帧 Frame 与 EncodedPacket
│   │   ├── encoder.go               # Encoder 接口（支持动态改分辨率 Reconfigure）
│   │   └── decoder.go               # Decoder 接口（解码为原始像素帧供终端渲染）
│   │
│   ├── chrome/                      # 远端 Personal Browser 托管、CDP 代理与页面控制
│   │   ├── process.go               # 自动探测并守护 Chrome（持久化 profile / 可选 --cdp-url 附着）
│   │   ├── proxy.go                 # 薄 CDP 代理（127.0.0.1:9222）与 User/Agent Space 隔离及接管锁
│   │   ├── cdp.go                   # 内部 CDP 会话管理（Focused Page 附着与切换）
│   │   ├── capture.go               # Page.startScreencast 按页采集（Ack 优先 + 最新帧 + 首帧截图兜底）
│   │   └── input.go                 # Input.dispatch* 输入注入 + Emulation.setDeviceMetricsOverride
│   │
│   ├── serve/                       # 远端 Host Daemon 编排与 connect 桥接
│   │   ├── daemon.go                # 常驻服务：组装 chrome + media + transport 与单活跃会话接管
│   │   ├── ipc.go                   # 本机 Unix Domain Socket 服务端/客户端
│   │   └── connect.go               # stdio <-> Unix Socket 桥接 + 未启动时 detached 拉起 serve
│   │
│   ├── ssh/                         # 本地 SSH 子进程拉起
│   │   └── connect.go               # 调用系统 ssh 执行远端 connect，复用 ~/.ssh/config
│   │
│   ├── term/                        # 本地终端协议、TUI 顶栏与零拷贝渲染（跨 Linux / macOS）
│   │   ├── terminal.go              # Raw mode、Alternate screen 与安全退出恢复
│   │   ├── topbar.go                # 第 1–2 行原生终端字符顶栏（标签栏 + 地址栏 + 焦点态）
│   │   ├── kitty_gfx.go             # Kitty Graphics Protocol（t=s 缓冲池 -> t=f -> t=d,o=z 降级 + 同步输出）
│   │   ├── shm_unix.go              # POSIX 共享内存 (shm_open / mmap / unlink)
│   │   ├── input.go                 # Kitty Keyboard Protocol + SGR Mouse 事件解析与本地快捷键分离
│   │   └── winsize_unix.go          # SIGWINCH 监听 + TIOCGWINSZ 真实像素宽高读取
│   │
│   └── attach/                      # 本地 Viewer 编排
│       └── client.go                # 串联 term -> ssh/transport -> media，驱动渲染、缩放坐标换算与交互循环
│
├── plugins/                         # 薄适配层（仅负责读 Host 与分屏唤起）
│   ├── rex/                         # Rex 插件（优先）
│   └── herdr/                       # Herdr 插件（后置）
│
└── docs/
    ├── summary.md
    └── adr/                         # 架构决策记录 (ADR)
```

### 3.2 模块依赖方向与边界约束

```text
main
 └── internal/cli
      ├── internal/serve  ──┬── internal/chrome ────┐
      │                     ├── internal/media      │
      │                     └── internal/transport ─┼──► internal/protocol
      └── internal/attach ──┬── internal/ssh  ──────┤
                            ├── internal/term ──────┤
                            ├── internal/media      │
                            └── internal/transport ─┘
```

- **`protocol` 零重依赖**：位于依赖最底层，仅定义纯 Go 结构体与序列化契约，不引入平台系统调用或网络库。
- **能力模块横向解耦**：`chrome`、`media`、`transport`、`ssh`、`term` 之间互不引用，仅由 `serve` 和 `attach` 两个顶层编排层组装，确保各模块可独立单元测试。
- **编解码与平台差异隔离**：`media` 通过 `Encoder`/`Decoder` 接口隔离 `ffmpeg` 子进程实现；`term` 与 `serve` 通过 `*_unix.go` / `*_linux.go` / `*_darwin.go` 隔离 POSIX SHM、`TIOCGWINSZ` 与守护进程拉起等系统调用差异。

### 3.3 关键架构约定

- **`serve` 与 `connect` 的职责分离**：两者同属单一 `termcast-browser` 二进制内的子命令，实现共同归属 `internal/serve`：
  - `serve`（**Host Daemon**）为远端常驻守护进程，独立于 SSH 生命周期存活，持续守护 **Personal Browser** 与薄 CDP 代理（保障 AI Agent 的 `127.0.0.1:9222` 不因人类断开而中断）。
  - `connect` 为通过 `ssh <host> termcast-browser connect` 拉起的桥接子命令：若 `serve` 尚未运行则在后台 detached 拉起并等待本机 Unix Socket 就绪，随后把 SSH `stdin`/`stdout` 桥接到 `serve`（阶段 2 若 QUIC UDP 探测成功则在升级后主动退出 SSH）。
- **本机 Unix Socket 路径**：默认优先使用 `$XDG_RUNTIME_DIR/termcast-browser.sock`，不可用时回退至 `/tmp/termcast-browser-<uid>.sock`，并支持通过 `--socket` 参数覆盖。
- **单活跃 `Viewing Session`**：同一时刻仅服务一个活跃 **Viewer**，新客户端接入时平滑接管旧连接（关闭前下发 `session_preempted` 防止旧端自动重连互抢），不影响 **Personal Browser** 与所有运行中的 **Agent Space**；同会话内 SSH → QUIC 热升级不触发抢占。

---

## 4. 阶段 2 演进路线（里程碑拆分）

阶段 2 按三个可独立验收的垂直里程碑顺序推进：

- **M1：开箱即用与本地闭环**
  - 本地模式（无参直连/懒启动本机 `Host Daemon` Unix Socket，不走 SSH）。
  - 用户空间依赖自动下载与进度展示（Chrome for Testing 四平台自动下载、`connect` 前台透传远端进度防超时、`doctor` 自检与 Linux 缺失 `.so` 指引）。
  - 远端同版本 GitHub Release 自动同步（SHA256 校验、绝不静默杀运行中的 `Host Daemon`）、`internal/version`、四平台 GitHub Actions 发版流水线与 `install.sh`。
  - 可扩展 `internal/plugin` 适配器架构（`//go:embed` 内嵌 Rex 插件 + Herdr `[[keys.command]]` 右侧分屏适配器 + 无 SSH 自动回落本地模式 + `setup`/`--dry-run`/`--uninstall`）。
  - 修复遗留 Issue `#11` 并补全 `README.md`。
- **M2：低延迟传输与编解码演进**
  - `quic-go` UDP 快路径（默认 `:9223` 冲突降级随机口、SSH 下发 SPKI 指纹/Token/候选地址、先 SSH 出首帧并 300ms 并发探测同会话热升级、可靠控制流 + 可取消视频单向流 + `request_keyframe` PLI，UDP 封锁时静默留在 SSH）。
  - 媒体管线升级（本地模式 `raw` 无损直通免 `ffmpeg`、远端硬件编码器试编探测与软件回退、动态码率/关键帧控制、缺失静态 `ffmpeg` 自动下载）。
- **M3：日常主力 UX 补齐**
  - 跨端剪贴板双向同步（Bracketed Paste → 单条 `paste` / CDP `Input.insertText`；远端复制 → OSC 52 + `Copied` toast）。
  - 断线自动重连（指数退避 1s→10s、`r` 立即重试、`Ctrl+Q` 取消、`session_preempted` 防互抢保护）。
  - HiDPI 清晰度与页面缩放（`--dpr auto|<float>` 区分 CSS 视口与物理像素、`Ctrl+=/-/0` 缩放，保持 **Agent Space** 原始视口不变）。
