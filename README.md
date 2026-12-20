# capy2api

把 Capy 桌面客户端的**广告支持免费模型**包装成 OpenAI 兼容 API 的多账号网关。

Go 单二进制，无外部依赖，前端不需要构建。

```
OpenAI 客户端 ──► capy2api ──► api.capy.ai ──► Capy agent（跑在你登录的机器上）
```

> 本项目通过逆向 Capy 桌面端 0.10.0 的私有协议实现，仅供个人学习与自用。
> 使用前请确认你拥有相关账号的合法使用权，并自行承担由此产生的费用与合规风险。

## 能做什么

- `POST /v1/chat/completions` —— 流式与非流式，UTF-8 无损
- `GET /v1/models` —— 自动发现当前账号的免费模型
- `GET /healthz` / `GET /status` —— 探活与账号池状态
- **`/panel/` 管理面板** —— 账号增删启停、健康探测、模型策略，同一个 API key 鉴权
- **面板内直接登录加号** —— 邮箱 + 密码，不需要桌面端、不需要 Windows
- **原生 SSE** —— 走 Capy 官方公开 API（`/api/v1`）读流，轮次结束信号精确
- **面板日志** —— 运行日志（按对话/隧道/系统分通道）+ 请求指标 + 可选的 JSONL 归档
- **设备隧道** —— 服务器自己当在线 Capy 设备，不依赖桌面端
- 多账号轮转：加权随机 / 轮询 / 顺序耗尽，带冷却、熔断、连败降权
- 会话粘性：同一对话复用同一个 Capy thread
- **只反代免费模型**：付费模型一律 403，不会打到上游

> 流式是**按消息**而不是按 token：Capy 的免费模型在服务端产出完整答案后一次性回报，
> 上游没有 token 级增量。这一点无法通过换传输解决，实测见 `docs/PROTOCOL.md` §9.3。

## 快速开始

### 0. 一键安装（推荐，Debian / Ubuntu）

```bash
# 服务器上，root
bash scripts/install.sh                 # 用 dist/capy2api-linux-amd64（没有就用 go 构建）
bash scripts/install.sh --allow-bash    # 允许远端 agent 在这台机器上执行命令
bash scripts/install.sh --bin ./capy2api --port 8791 --dir /opt/capy2api
```

脚本做四件事：建 `capy2api` 用户和目录、装二进制、写**推荐配置**的 `config.json`
（含随机 `api_key`，已存在则不覆盖）、装 systemd 单元并启动。跑完会打印 `api_key`
和后续步骤。推荐配置逐项见[推荐配置](#推荐配置)。

下面的 1–4 步是手动流程，等价于脚本做的事。

### 1. 加账号

三种方式，按方便程度排：

**① 面板里直接登录**（最省事，无需桌面端）

打开 `http://<host>:8791/panel/`，输入 API key，在「账号登录」填邮箱 + 密码。
gateway 直接向 Clerk 换到 session，并从组织的设备列表自动补上 `device_id`。
仅能登录已存在的账号——Clerk 注册要求 captcha。

**② 从本机 Capy 导入**（gateway 跑在有 Capy 的 Windows 上时）

打开面板 → 「本机导入」，或命令行：

```powershell
go build -o capy2api-import.exe ./cmd/import
.\capy2api-import.exe -profile "$env:APPDATA\Capy" -auths .\auths
```

导入工具用 DPAPI + AES-256-GCM 解开 Capy 的 safeStorage 凭证，
取出长期 client JWT 写入 `auths/`。**这个目录就是账号钥匙，别提交、别外传。**

**③ 跨机粘贴**

在没有 Capy 的机器上执行 `capy2api-import.exe -dump`，把输出的 JSON
粘进面板「粘贴凭据」。`-dump` 是唯一会把 client JWT 打到 stdout 的地方，
因为跨机搬运只能这么办。

### 2. 预检

```powershell
go build -o capy2api-verify.exe ./cmd/verify
.\capy2api-verify.exe -auths .\auths
```

```
[ok] token exchange  782 bytes in 1.7s   azp=capy://app
[ok] /app/me         user_*** <***>
[ok] /app/models     63 models
[ok] /app/.../jams   N threads
```

### 3. 起服务

```bash
go build -o capy2api ./cmd/server
./capy2api -config config.json
```

首次运行会生成 `config.json` 并打印一次随机 `api_key`。

### 4. 调用

```bash
curl http://127.0.0.1:8791/v1/chat/completions \
  -H "Authorization: Bearer $CAPY_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"particle/particle-1",
       "messages":[{"role":"user","content":"你好"}]}'
```

## 只服务免费模型

```jsonc
"models": {
  "ads_only": true,       // 自动发现当前账号的免费模型
  "allow": [],            // 非空则手动指定，覆盖自动发现
  "allow_unknown": false  // false = 付费模型一律 403
}
```

免费模型分两档，判定来源不同，必须合并两个接口：

| 档位 | 判据 | 数据源 |
|---|---|---|
| Capy 免费 | `pricing.input == 0 && pricing.output == 0` | `GET /app/models` |
| 广告支持免费 | id 以 `-ads` 结尾 | `GET /app/orgs/{org}/models/routing` |

细节见 [`docs/PROTOCOL.md`](docs/PROTOCOL.md) 第 4 节。

## 推荐配置

`scripts/install.sh` 会写好这份配置；手动部署就照着改 `config.json`。

| 配置项 | 推荐值 | 为什么 |
|---|---|---|
| `models.ads_only` | `true` | 只反代 Capy 的免费模型，付费模型一律 403 |
| `models.allow_unknown` | `false` | 同上 |
| `upstream.request_timeout` | `"180s"` | 比上游 10 分钟预算短；卡住时调用方收到 408 和原因 |
| `upstream.poll_interval` | `"1200ms"` | 与桌面端一致 |
| `upstream.plain_text_directive` | `true` | 模型是 agent，不拦会花 40–60s 在工具上空转；**网关自己当设备时自动失效** |
| `device_tunnel.enabled` | `true` | 服务器自己当 Capy 设备，不需要 150–200MB 的桌面端 |
| `device_tunnel.allow_bash` | 按需，默认 `false` | 打开后远端 agent 能以服务用户身份执行命令 |
| `device_tunnel.worktree_base` | `"<data_dir>/worktrees"` | 文件类 handler 只能碰这个目录 |
| `device_tunnel.randomize_name` | `true` | 设备名随机，不用真实主机名 |
| `log.archive` | `true` | 请求归档（只写元数据，不写提示词） |
| `pool.max_in_flight` | `2` | 每账号并发上限 |
| `pool.session_sticky` | `true` | 同一对话复用同一个 Capy thread |
| `channels.*` | 默认关闭 | 填好凭据再 `enabled: true`（见下） |

### 渠道配置（飞书 / Telegram）

```jsonc
"channels": {
  "telegram": {
    "enabled": true,
    "token": "<@BotFather 给的 bot token>",
    "allow": ["123456789"],   // 允许的 chat id，空 = 不限制
    "model": ""               // 空 = upstream.default_model
  },
  "feishu": {
    "enabled": true,
    "app_id": "cli_xxx",
    "app_secret": "xxx",
    "verification_token": "xxx",
    "encrypt_key": "",        // 开启加密回调才需要
    "allow": ["oc_xxx"],
    "model": ""
  }
}
```

- **Telegram** 走长轮询（`getUpdates`），不需要公网入口
- **飞书** 走事件回调：`https://<你的域名>/channels/feishu/event`，订阅 `im.message.receive_v1`
- 面板也能改：`GET/POST /panel/api/config` 的 `channels` 段（凭据只回报 `*_set` 标记）
- **改完要 `systemctl restart capy2api`**：渠道管理器在启动时创建

## 日志

面板里有三块：

| 位置 | 内容 | 来源 |
|---|---|---|
| 运行日志 | 最近 1000 行，按「对话 / 隧道 / 系统」分通道筛选 | 内存环形缓冲，始终开启 |
| 运行指标 | 完成数、成功率、平均耗时、进行中，以及最近 100 条请求 | 内存，始终开启 |
| 请求归档 | 按结果/模型/账号/IP 查询历史请求 | 磁盘 JSONL，**默认关闭** |

归档打开方式：

```jsonc
"log": {
  "archive": true,      // 写 <data_dir>/logs/requests-YYYYMMDD.jsonl
  "retention_days": 7,  // 按天清理
  "max_mb": 64          // 总量上限，超了删最旧的
}
```

**归档只写元数据**：时间、请求 id、模型、账号（uid 后 8 位掩码）、状态码、
结果、耗时、首字节时间、响应字节数、错误码、来源 IP、User-Agent。
**不写提示词、不写回复、不写任何凭证。** 队列满时丢弃并计数，不会阻塞请求。

首字节时间（`ttfb_ms`）在这里比总耗时更有信息量：免费模型一次性回报整段答案，
所以 TTFB 等于总耗时；两者一旦不同，说明上游开始分帧了。

## 文档

- [`docs/PROTOCOL.md`](docs/PROTOCOL.md) —— 逆向出的完整协议：
  两级 token 与 `azp` 陷阱、`/app` 路径前缀、头族、事件结构、
  `message_user` 工具、免费模型双源判定、三个模型的差异与去重
- [`docs/DEPLOY.md`](docs/DEPLOY.md) —— 部署与运维、systemd 沙箱、升级、换账号
- [`capture/README.md`](capture/README.md) —— 抓包套件使用说明

## 目录

```
cmd/
  server/      主程序（HTTP + 面板）
  import/      从 Capy 桌面端导入账号（Windows），-dump 供跨机搬运
  verify/      协议预检 / 只读自检
internal/
  capyauth/    Clerk：client JWT → session JWT，以及无头密码/验证码登录
  capyprofile/ 读取本机 Capy profile（DPAPI 解密，带平台构建标签）
  devicetunnel/ 设备隧道：让服务器自己成为在线 Capy 设备
  panel/       管理面板：账号 CRUD、登录、模型策略、日志
  publicapi/   Capy 官方公开 API：原生 SSE 流、消息、文件、用量
  reqlog/      请求级指标与 JSONL 归档（脱敏）
  upstream/    Capy 业务 API 客户端（/app）、事件解析、模型与设备列表
  pool/        多账号池
  server/      OpenAI 兼容面
  store/       账号持久化
  config/      配置（含可读时长类型）
capture/       mitmproxy 抓包套件
docs/          协议与部署文档
```

## 已知限制

- **不是 token 级流式**：Capy 的免费模型整段回报答案（实测三个模型都只发一个
  `assistant` 帧），换传输也解决不了。
- **工具调用是“转译”不是原生**：Capy 模型不返回 OpenAI 的 `tool_calls`（那是云端
  agent 的行为）。网关把模型自己的 `tool_use` 块转成 `tool_calls` 返回给客户端；
  网关自己当设备（`device_tunnel` 在线）时则在服务器上直接执行、返回最终文本，
  不再透传。
- **多模态未验证**：`/api/v1/files` 的 presign 上传流程已知（文档清楚），但没实测。
- **run 在你自己机器上执行**：thread 绑定 `deviceId`，agent 会在该设备上跑。
  登录方式添加的账号会从组织的设备列表里挑一台，所以那个组织下必须已经有设备。
- **邮箱验证码登录只做了单测**：密码登录是真机跑通的，验证码那条缺端到端验证。
- **不能注册**：Clerk 的 sign-up 要 captcha。
- **建线程必须走 `/app`**：公开的 `POST /api/v1/threads` 要求 project，而免费账号
  的组织里通常没有 project。

`.gitignore` 挡住的目录：`auths/`（账号 client JWT）、`config.json`（api_key）、
`_test/`、`dist/`、`capture/out/`（抓包原始数据）、`data/`。
