# Capy 客户端抓包套件

目标：把 Capy 桌面端**真实出站**的 API 调用抓下来，补上逆向缺的那块——
业务 API 的 host、路径、头族、请求体字段、事件流形态。

## 为什么不能用「零证书」方案

workbuddy 的抓包靠注入改过 endpoint 的 product config，让客户端明文打本地代理。
Capy 不行：`apiOrigin` 在 `main.js` 里是硬编码常量

```js
apiOrigin: $A("https://api.capy.ai")
```

`$A` 只是 `new URL(e).origin`，没有任何 env 覆盖点。`CAPY_DESKTOP_DEV` 只改
renderer origin 且仅对非打包版生效。所以只能做真正的 TLS 中间人。

已确认：`api.capy.ai` 对外只暴露 `/healthz`，`/v1/me`、`/orgs/{org}/jams` 这些
静态抽出的路径全部 404（空 body）。说明业务 API 另有 host，必须靠抓包定位。

## 组成

| 文件 | 作用 |
|---|---|
| `capy_capture.py` | mitmproxy addon：只记录 `*.capy.ai`，凭证脱敏，SSE/NDJSON 拆帧，WebSocket 逐帧 |
| `install-ca.ps1` | 把 mitmproxy CA 装进 `CurrentUser\Root`（免管理员） |
| `remove-ca.ps1` | 抓完移除 CA（**必须做**，留着等于把中间人能力永久开放给本机任何程序） |
| `start-capture.ps1` | 一键：保存代理状态 → 设系统代理 → 起 mitmdump → Ctrl+C 自动还原 |
| `restore-proxy.ps1` | 崩溃恢复：代理被留在死端口时用 |
| `analyze_captures.py` | 把抓到的 flow 汇总成端点表 / 头族 / body 结构 / 流帧样本 |

## 标准流程

```powershell
cd "D:\dsh work\capygb\capture"

# 1. 装 CA（只需一次）
.\install-ca.ps1

# 2. 关掉 Capy（Chromium 启动时读代理，重启才能确保生效）
Get-Process Capy -ErrorAction SilentlyContinue | Stop-Process -Force

# 3. 起抓包并同时拉起 Capy（推荐）
#    -LaunchCapy 会带上 HTTP(S)_PROXY 环境变量启动 Capy，
#    同时覆盖 Chromium 栈（REST）和 Node 栈（websocket）
.\start-capture.ps1 -LaunchCapy

# 4. 在 Capy 里正常操作，按优先级抓：
#    - 打开一个已有 thread
#    - 发一条消息，等它跑完（拿到事件流）
#    - 切模型 / 切组织
#    - 刷新一次登录态

# 5. 抓够了回到抓包窗口按 Ctrl+C（会自动还原代理）

# 6. 看报告
python analyze_captures.py out\<时间戳>

# 7. 移除 CA
.\remove-ca.ps1
```

### 分步启动（不用 -LaunchCapy）

```powershell
# 3a. 起抓包（窗口保持开着）
.\start-capture.ps1

# 3b. 另开一个窗口启动 Capy
& "$env:LOCALAPPDATA\Programs\Capy\Capy.exe"
```

### 如果本机走 Clash / 其它代理

`start-capture.ps1` 默认直连。若 `capy.ai` 在你的网络下必须走代理：

```powershell
.\start-capture.ps1 -UpstreamProxy http://127.0.0.1:7890 -LaunchCapy
```

（这也是你机器上 `Internet Settings` 里已有的那个 Clash 端口。）

## 各传输通道的覆盖情况

| 通道 | 走哪套网络栈 | 系统代理够吗 | 本项目怎么覆盖 |
|---|---|---|---|
| REST API（api.capy.ai） | Electron `net` → Chromium | 够 | 系统代理 + 环境变量双保险 |
| Clerk 登录（clerk.capy.ai） | Electron `net` → Chromium | 够 | 同上 |
| WebSocket（realtime-*.cloud.capy.ai） | Effect socket → Node/undici | **不够** | 只有 `-LaunchCapy` 注入的 `HTTPS_PROXY` 能覆盖，且要求底层认这个变量 |

如果抓完发现 **REST 有、WebSocket 没有**（`ws_*.jsonl` 缺失），说明 socket
层不认环境变量。此时改走 mitmproxy 的 WireGuard 模式（全流量强制走代理，
不依赖任何 per-app 配置）：

```powershell
# 需要先装 WireGuard 客户端
mitmdump --mode wireguard --set capy_out=out -s capy_capture.py
# 按它输出的配置在 WireGuard 里导入并连接，然后启动 Capy
```

## 已确认的有利条件

在动手抓之前已核实（避免白做）：

- **无证书固定**：`main.js` 里搜不到 `setCertificateVerifyProc` /
  `certificate-error` / `pinnedKeys`，mitm 解密不会被客户端拒绝。
- **无 app 级代理配置**：搜不到 `setProxy` / `setProxyBypassRules`，
  所以系统代理设置会直接生效。
- `api.capy.ai` 对外只暴露 `/healthz`，静态抽出的 `/v1/me`、`/orgs/{org}/jams`
  全部 404 空 body —— 业务 API 一定在别的 host 上，这正是要抓的。

## 抓包产物

```
out/<时间戳>/
  0001_GET_api.capy.ai_healthz.json     每个 HTTP flow 一个文件
  0002_POST_...
  ws_0001.jsonl                         WebSocket 帧，一行一条
  _index.txt                            每条 flow 一行摘要
  _README.txt                           本次抓包的来源说明
```

脱敏规则：`authorization` / `cookie` / `set-cookie` / `x-device-token` /
`x-refresh-token` / `x-api-key` 只记 `前10字符...(len=N)`，**完整凭证不落盘**。

## 需要重点抓的动作（按优先级）

1. **发一条消息** —— 拿到 message 端点的真实 path + body + 流式响应形态
2. **打开已有 thread 并等它跑完** —— 拿到事件流的真实帧结构（`run-start` / `llm-event` / `turn-end`）
3. **切模型 / 切组织** —— 拿到模型 id 的真实取值和 org 路由方式
4. **冷启动已登录状态** —— 拿到 token 刷新与 device 注册的真实调用

## 抓完下一步

抓包目录交给 `analyze_captures.py`，然后按报告：

- 把真实业务 host 写进 `internal/config`（`api.base`）
- 用真实路径替换 `internal/upstream/client.go` 里的猜测路径
- 用真实流帧结构重写 `internal/server/chat.go` 的 `assistantDelta`
