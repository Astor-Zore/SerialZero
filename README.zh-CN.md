# SerialZero

**Windows 专业串口终端 — 原生 shell 仿真、实时可视化、零杂念。**

[![GitHub](https://img.shields.io/github/stars/Astor-Zore/SerialZero?style=social)](https://github.com/Astor-Zore/SerialZero)

**[English](README.md) · [中文](README.zh-CN.md)**

---

## 概览

SerialZero 将单文件 Go 后端与内嵌 Web 前端结合，交付为一个原生 Windows 可执行文件，无任何运行时依赖。无边框 WebView2 窗口承载基于 xterm.js 的终端；串口数据通过 WebSocket 以亚毫秒延迟实时流转。

<p align="center">
  <img src="https://github.com/Astor-Zore/SerialZero/raw/master/pictures/title.png" alt="SerialZero" width="640">
</p>

| | |
|---|---|
| **Shell 模式** | 完整 ANSI/VT 终端仿真 — 转义码、颜色、光标控制，与真实终端完全一致 |
| **RAW 模式** | 传统串口视图 + 虚拟化渲染 — 数十万行仍保持 60 fps |
| **快速命令** | 一键发送，`Ctrl+1..9` 热键，可内联编辑 |
| **命令面板** | `Ctrl+K` — 模糊搜索应用内的所有操作 |
| **高亮规则** | 每会话的 `regex:color` 规则，实时生效 |
| **会话日志** | 每次连接自动记录日志，带时间戳侧栏 |
| **撤销** | 误清了缓冲区？5 秒内可撤销恢复 |
| **回显抑制** | 设备环回数据自动过滤 |
| **Lua 自动化** | `./scripts/` 中编写发送/等待脚本 |
| **多实例** | 不同端口可同时开多个 SerialZero 窗口 |
| **AI & Agent API** | REST + MCP — 让 AI agent 读你的串口、发命令 |

## AI 与自动化

SerialZero 把串口开放给 AI agent，全部走 localhost — 无云端、无插件，就是应用内置的一个服务器。

<p align="center">
  <img src="https://github.com/Astor-Zore/SerialZero/raw/master/pictures/agent_architecture.svg" alt="Agent architecture" width="700">
</p>

连接建立后，agent 和你在终端里看到的是同一条流：每个收到的字节都会进入一个环形缓冲（最近 4096 条），带单调递增的 `seq`，agent 可以增量轮询 — `GET /api/data?since=N` 只返回新数据；缓冲回卷时 `truncated` 会提示重置。

<p align="center">
  <img src="https://github.com/Astor-Zore/SerialZero/raw/master/pictures/agent_ui.svg" alt="AI & Agent access — UI walkthrough" width="780">
</p>
<p align="center"><sub>Ctrl+K → "AI & Agent: API access" → 复制现成命令 → 和你的 AI 对话</sub></p>

### 一行装给 Claude Code

应用内：`Ctrl+K` → **"AI & Agent: API access"** — 复制现成的安装命令，贴到终端即可。Agent 端点跑在**固定端口（默认 8765）**上，注册一次永久有效，不受重启和多实例影响：

```bash
claude mcp add --transport http serialzero http://localhost:8765/mcp \
  --header "Authorization: Bearer <your-api-key>"
```

密钥首次运行自动生成（每份安装一个，存于 `config.toml`），随时可在同一对话框轮换。

### 装给其他任何客户端（REST）

```bash
# 状态 — 我的水位在哪？
curl -H "Authorization: Bearer <key>" localhost:8765/api/status

# 增量读取 — 用上一次响应的 next 续读
curl -H "Authorization: Bearer <key>" "localhost:8765/api/data?since=0"

# 发送数据到设备
curl -X POST -H "Authorization: Bearer <key>" -H "Content-Type: application/json" \
     -d '{"data":"uptime"}' localhost:8765/api/send

# 列出 COM 口
curl -H "Authorization: Bearer <key>" localhost:8765/api/scan

# 清缓冲 — 之后读取从零开始
curl -X POST -H "Authorization: Bearer <key>" localhost:8765/api/clear
```

Claude Desktop / 其他 MCP 客户端：把同样的 URL 和 `Authorization` 头加进你的 `mcpServers` 配置。

### Agent 拿到什么

十个 MCP 工具（REST 同义）：

- `serialzero_status` — 连接状态、序号水位、设备空闲时长
- `serialzero_read` — 增量读取，服务端 ANSI 剥离 + 子串过滤
- `serialzero_send` — 一次调用完成发送 + 等回应（`expect`）
- `serialzero_send_batch` — 单次最多 20 条命令，各自带 expect
- `serialzero_wait` — 阻塞等待设备输出中出现指定模式
- `serialzero_grep` — 搜全量会话日志，支持增量水位
- `serialzero_scan` — 列出可用 COM 口
- `serialzero_connect` — 打开/重开串口（agent 自愈）
- `serialzero_script` — 后台运行/停止 Lua 自动化脚本
- `serialzero_clear` — 清缓冲（并轮转日志），开启干净的测试周期

每个工具的描述就是 agent 的使用手册 — agent 无需额外文档。

### 试着对你的 AI 说

装好后直接说话：

- **"看看串口设备现在在输出什么"** — agent 读流并总结
- **"发 uptime 给设备，告诉我它回了什么"** — 一轮完成发送 + 读回
- **"监控串口，出现 error 就告诉我"** — 你干活，agent 盯着

终端窗口始终是你的；agent 只是从旁边读写同一个串口。Agent 的每次发送都会在 UI 弹 toast，并以 `>>agent>` 前缀镜像进会话日志 — agent 在干什么你一目了然。

### 端到端示例

```text
你：    看看设备在输出什么
Agent:  [serialzero_status]  → connected, COM58, rx_seq=234
        [serialzero_read since=234]
        → 设备心跳: battery 100% (4.48V), temp 27.7°C …
        → 最近一分钟有一条 <err> 级日志: [BT] link timeout

你：    发个 uptime 看看
Agent:  [serialzero_send "uptime" expect="uptime"]
        → up 2 days, 3 users, load 0.12 0.10 0.09
```

## 快速上手

1. 运行 `SerialZero.exe` — 原生窗口直接打开，不需要浏览器标签页。
2. `F3` 扫描端口，`F2` 连接。
3. 在终端里打字。就这样。

也可以在本机任意浏览器打开 `http://localhost:8080`。

## 快捷键

| 操作 | 按键 |
|---|---|
| 连接 / 断开 | `F2` |
| 扫描端口 | `F3` |
| 命令面板 | `Ctrl+K` |
| 快速命令 1–9 | `Ctrl+1..9` |
| 切换模式 | 点击左下角 `SHELL`/`RAW` 徽标 |
| 发送历史 | `↑` / `↓` |
| 关闭弹窗 / 面板 | `Esc` |

## 配置

`config.toml` 首次运行自动生成默认值；多数设置可在侧栏实时修改、静默保存。

```toml
[serial]
port = "COM43"
baud = 115200
databits = 8
stopbits = 1
parity = "N"

[log]
path = "./logs"          # 锚定到 exe 所在目录

[ui]
font = "Cascadia Code"   # 系统中检测到的任意等宽字体
fontsize = 14
timestamp = true
shell = true

[highlight]
groups = ["error:#ff0000", "warn:#ffa500", "ok:#00ff00"]

api_key = "..."          # 自动生成；agent 使用
mcp_port = 8765          # /mcp 和 /api 的固定端口
```

## 构建

需要 Go 1.20+ 和 Windows 工具链：

```bash
go mod tidy
go build -ldflags="-H windowsgui" -o SerialZero.exe
```

前端编译期内嵌 — 二进制文件即完整发行物。

## 架构说明

- `main.go` — 后端：Win32 无边框窗口、WebView2 宿主、Gin 服务器、串口 I/O、Lua 引擎
- `static/` + `index.html` — 内嵌前端（xterm.js、虚拟化原始视图）
- `scripts/` — Lua 自动化脚本（`send`、`delay`、`log`、`wait`）
- `winres/` — 图标资源（`.syso` 文件已预构建；仅图标变更时重新生成）

串口发现读取 Windows 注册表（`HARDWARE\DEVICEMAP\SERIALCOMM`），因此只支持 Windows 构建。

## 贡献

By [Astor.Jiang](https://github.com/Astor-Zore) — 欢迎提 issue 和 PR。

## 许可

MIT
