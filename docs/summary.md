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

## 3. 系统架构与数据流程图（Markdown / Mermaid）

可直接复制到 `README.md` 或设计文档中渲染：

```mermaid
flowchart LR
    subgraph Local["本地端 (Local Machine)"]
        direction TB
        AgentPane["主终端 Pane<br/>(Rex / Herdr / Ghostty)"]
        Plugin["薄适配插件<br/>(Rex Lua / Herdr TOML)"]
        Client["本地客户端<br/>termcast-browser attach &lt;host&gt;"]
        BrowserPane["侧边浏览器 Pane<br/>(Kitty 图形 & 键盘协议)"]
    end

    subgraph Network["跨端传输层"]
        direction TB
        SSH["SSH 通道 (一次性信令)<br/>stdin/stdout 交换 SDP & 按需拉起"]
        WebRTC["WebRTC UDP 直连<br/>ICEUDPMux 单固定端口 / Tailscale"]
    end

    subgraph Remote["远端无头服务器 (Remote Headless Linux)"]
        direction TB
        Server["远端服务<br/>termcast-browser serve (pion/webrtc)"]
        Chrome["无头 Chrome / Chromium<br/>127.0.0.1:9222 (CDP)"]
        Agent["AI Coding Agent<br/>(Playwright / agent-browser)"]
    end

    %% 1. 启动与信令链路
    AgentPane -- "1. 快捷键触发" --> Plugin
    Plugin -- "2. 读 Host 并发起握手" --> SSH
    SSH -- "3. 拉起服务 / 交换 SDP" --> Server
    Plugin -- "4. Split 侧边 Pane 并启动" --> Client

    %% 2. 视频流与渲染链路
    Chrome -- "画面帧捕获" --> Server
    Server -- "H.264/VP8 帧间压缩流" --> WebRTC
    WebRTC -- "低延迟 UDP 接收" --> Client
    Client -- "解码 + POSIX 共享内存 (t=s)<br/>Kitty Graphics 贴图" --> BrowserPane

    %% 3. Agent 操控与人工接管链路
    Agent <-- "本机 CDP 9222<br/>自动化点击/DOM 抓取" --> Chrome
    BrowserPane -- "Kitty Keyboard / SGR Mouse<br/>& SIGWINCH 尺寸变化" --> Client
    Client -- "WebRTC DataChannel" --> WebRTC
    WebRTC -- "输入事件 & 视口尺寸" --> Server
    Server -- "CDP Input 注入 /<br/>Emulation 调整分辨率" --> Chrome
```
