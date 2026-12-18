# `termcast-browser` 需求与架构概要

## 1. 项目定位与解决的痛点

面向在**无头 Linux 服务器**上运行 AI Coding Agent（Playwright / `agent-browser`）的开发者，提供一个**开箱即用、低延迟、不离开终端**的远程浏览器实时监看与人工接管工具。

- **解决 SSH 终端渲染高延迟**：摒弃直接通过 SSH TCP 管道传输单帧位图的方式，改用 **WebRTC（UDP + H.264/VP8 帧间压缩）**消除队头阻塞与带宽瓶颈。
- **解决无头 Linux 下 Agent 操作不可见**：远端自动托管无头 Chrome 并暴露本机 CDP 端口，Agent 自动化执行与人类实时监看/接管（过验证码、手动登录）并行不冲突。
- **解决传统方案（如 Neko）部署过重**：砍掉 Docker、完整桌面环境、100 个 UDP 端口映射和 Web 鉴权登录，收敛为**单个 Go 二进制文件** + **复用 SSH 做无感信令**。

---

## 2. 核心功能需求

### 2.1 远端服务端（`termcast-browser serve`）

- **Chrome 生命周期托管**：自动拉起并守护无头 Chrome/Chromium，默认开启本机 CDP 端口（`127.0.0.1:9222`）及持久化 `--user-data-dir`，供远端 Playwright / `agent-browser` 直接挂载。
- **视频采集与编码推流**：捕获 Chrome 页面渲染画面，编码为 H.264 / VP8 视频流，通过 `pion/webrtc` 推送。
- **单端口 UDP 收敛**：使用 `ICEUDPMux` 将所有 WebRTC 媒体与数据流收敛到**单个固定 UDP 端口**（兼容 Tailscale / WireGuard 内网直连，免除大范围防火墙配置）。
- **SSH 无感信令**：提供 `termcast-browser handshake`（或子命令）通过标准输入输出（`stdin/stdout`）交换 SDP Offer/Answer，不暴露额外 HTTP 服务、无需账号密码。
- **人工输入注入**：接收 WebRTC DataChannel 传来的本地键鼠事件，转换为 CDP `Input.dispatchMouseEvent` / `Input.dispatchKeyEvent` 实时注入 Chrome。
- **动态分辨率响应**：接收本地分屏的像素宽高变化事件，通过 CDP `Emulation.setDeviceMetricsOverride` 动态调整页面视口并重置编码分辨率，避免窄分屏下文字发糊。

### 2.2 本地客户端（`termcast-browser attach <ssh-host>`）

- **SSH 自动建连**：复用本地 `~/.ssh/config`，通过 SSH 自动拉起远端服务并完成一次性 SDP 握手，建连后立刻切至 WebRTC UDP 直连。
- **零拷贝终端渲染**：本地解码 H.264 / VP8 视频流为原始像素帧，通过 **POSIX 共享内存（`t=s`）+ Kitty Graphics Protocol** 绘制到当前终端窗口（支持 Ghostty、Kitty、WezTerm、Rex）。
- **完整交互捕获**：开启 **Kitty Keyboard Protocol** 与 **SGR Mouse Mode**，捕获按键按下/抬起、鼠标点击、拖拽与滚轮事件，经 DataChannel 低延迟回传。
- **窗口尺寸同步**：监听终端 `SIGWINCH` 信号并通过 `TIOCGWINSZ` 读取真实像素宽高，实时通知远端调整视口。

### 2.3 终端复用器插件（薄适配层）

核心能力完全解耦在 `termcast-browser` 单二进制中，插件仅负责读取当前 SSH 上下文与分屏编排：

- **Rex 插件（`plugins/rex`，优先）**：通过 `init.lua` 绑定快捷键，读取当前 Agent Pane 的远端 Host，在右侧 `split` 出新 Pane 并执行 `termcast-browser attach <host>`（依托 `libghostty` 原生图形协议支持）。
- **Herdr 插件（`plugins/herdr`）**：基于 `herdr-plugin.toml` 与 CLI/Socket API 实现分屏唤起；需先验证 Kitty `t=s` 透传兼容性，后续可联动 Agent `blocked` 状态自动弹出接管面板。

---

## 3. 目录结构与模块规划

### 3.1 仓库目录树

采用 Go 惯例的**扁平 `internal/` + 顶层 `plugins/`** 结构，按高内聚子系统划分模块边界：

```text
termcast-browser/
├── main.go                          # 进程入口与信号上下文 (SIGINT / SIGTERM)
├── go.mod
├── go.sum
├── internal/
│   ├── cli/                         # CLI 路由与参数解析 (urfave/cli/v2)
│   │   ├── cli.go                   # App 定义与子命令注册
│   │   ├── serve.go                 # `termcast-browser serve`
│   │   ├── handshake.go             # `termcast-browser handshake`
│   │   └── attach.go                # `termcast-browser attach <ssh-host>`
│   │
│   ├── protocol/                    # 跨端共享数据契约（零重依赖）
│   │   ├── handshake.go             # HandshakeRequest / HandshakeResponse (SDP + 初始视口)
│   │   └── control.go               # DataChannel 事件：MouseEvent / KeyEvent / ResizeEvent
│   │
│   ├── rtc/                         # WebRTC 传输层 (pion/webrtc)
│   │   ├── server.go                # ICEUDPMux 单固定 UDP 端口管理、应答 Peer
│   │   ├── client.go                # 本地端发起 Offer、建连 Peer
│   │   └── session.go               # 统一的 Peer 会话封装（视频流 + DataChannel）
│   │
│   ├── media/                       # 视频编解码抽象层（H.264 / VP8）
│   │   ├── frame.go                 # 原始像素帧 Frame（宽高、像素格式、时间戳）
│   │   ├── encoder.go               # Encoder 接口（支持动态改分辨率 Reconfigure）
│   │   └── decoder.go               # Decoder 接口（解码为原始像素帧供终端渲染）
│   │
│   ├── chrome/                      # 远端无头 Chrome 托管与 CDP 桥接
│   │   ├── process.go               # 启动/守护 Chrome（127.0.0.1:9222 + --user-data-dir）
│   │   ├── cdp.go                   # CDP 会话管理（页面目标附着、断线重连）
│   │   ├── capture.go               # 画面帧采集流
│   │   └── input.go                 # Input.dispatch* 输入注入 + Emulation.setDeviceMetricsOverride
│   │
│   ├── serve/                       # 远端服务编排（守护进程 + handshake 桥梁）
│   │   ├── daemon.go                # 常驻服务：串联 chrome + media + rtc + 输入/尺寸响应
│   │   ├── ipc.go                   # 本机 Unix Domain Socket 服务端/客户端
│   │   └── handshake.go             # stdio 读写 SDP + 未启动时 detached 拉起 serve
│   │
│   ├── ssh/                         # 本地 SSH 信令通道
│   │   └── handshake.go             # 调用系统 ssh 执行远端 handshake，复用 ~/.ssh/config
│   │
│   ├── term/                        # 本地终端协议与零拷贝渲染（跨 Linux / macOS）
│   │   ├── terminal.go              # Raw mode、Alternate screen 进入与安全退出恢复
│   │   ├── kitty_gfx.go             # Kitty Graphics Protocol (t=s) 帧贴图协议
│   │   ├── shm_unix.go              # POSIX 共享内存 (shm_open / mmap / unlink)
│   │   ├── input.go                 # Kitty Keyboard Protocol + SGR Mouse 事件解析
│   │   └── winsize_unix.go          # SIGWINCH 监听 + TIOCGWINSZ 真实像素宽高读取
│   │
│   └── attach/                      # 本地客户端编排
│       └── client.go                # 串联 term -> ssh -> rtc -> media，驱动渲染与交互循环
│
├── plugins/                         # 薄适配层（仅负责读 Host 与分屏唤起）
│   ├── rex/                         # Rex Lua 插件（优先）
│   └── herdr/                       # Herdr 插件
│
└── docs/
    └── summary.md
```

### 3.2 模块依赖方向与边界约束

```text
main
 └── internal/cli
      ├── internal/serve  ──┬── internal/chrome ──┐
      │                     ├── internal/media    │
      │                     └── internal/rtc ─────┼──► internal/protocol
      └── internal/attach ──┬── internal/ssh  ────┤
                            ├── internal/term ────┤
                            ├── internal/media    │
                            └── internal/rtc ─────┘
```

- **`protocol` 零重依赖**：位于依赖最底层，仅定义纯 Go 结构体与序列化契约，不引入 `pion` 或平台系统调用。
- **能力模块横向解耦**：`chrome`、`media`、`rtc`、`ssh`、`term` 之间互不引用，仅由 `serve` 和 `attach` 两个顶层编排层组装，确保各模块可独立单元测试。
- **编解码与平台差异隔离**：`media` 通过 `Encoder`/`Decoder` 接口隔离底层编解码实现；`term` 与 `serve` 通过 `*_unix.go` / `*_linux.go` / `*_darwin.go` 隔离 POSIX SHM、`TIOCGWINSZ` 与守护进程拉起等系统调用差异。

### 3.3 关键架构约定

- **`serve` 与 `handshake` 的职责分离**：两者同属单一 `termcast-browser` 二进制内的子命令，实现共同归属 `internal/serve`：
  - `serve` 为远端常驻守护进程，独立于 SSH 生命周期存活，持续守护无头 Chrome（保障 AI Agent 的本机 CDP `9222` 不因人类断开而中断）并持有单端口 `ICEUDPMux`。
  - `handshake` 为通过 `ssh <host> termcast-browser handshake` 触发的短命信令进程：从 `stdin` 读取本地 SDP Offer，经本机 Unix Domain Socket 转交 `serve` 获取 SDP Answer 后写入 `stdout` 并立即退出（SSH 通道随之关闭，后续流量全部走 WebRTC UDP 直连）。
  - 若 `handshake` 发现 `serve` 尚未运行，则在后台以 detached 方式按需拉起 `serve` 并等待其 Unix Socket 就绪后再完成握手。
- **本机 Unix Socket 路径**：默认优先使用 `$XDG_RUNTIME_DIR/termcast-browser.sock`，不可用时回退至 `/tmp/termcast-browser-<uid>.sock`，并支持通过 `--socket` 参数覆盖。
- **会话管理策略**：初期 `serve` 按同一时刻服务单个活跃 `attach` 会话设计，新客户端接入时平滑接管旧会话，避免多端同时发送不同视口尺寸导致分辨率冲突。
