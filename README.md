# capy2api

把 Capy 桌面客户端的**广告支持免费模型**包装成 OpenAI 兼容 API 的多账号网关。

Go 单二进制，无外部依赖，前端不需要构建。

```
OpenAI 客户端 ──► capy2api ──► api.capy.ai ──► Capy agent（跑在你登录的机器上）
```

> 本项目通过逆向 Capy 桌面端 0.10.0 的私有协议实现，仅供个人学习与自用。
> 使用前请确认你拥有相关账号的合法使用权，并自行承担由此产生的费用与合规风险。

## 能做什么

- `POST /v1/chat/completions` —— OpenAI Chat Completions，流式与非流式，UTF-8 无损
- `POST /v1/messages` / `POST /v1/messages/count_tokens` —— Anthropic Messages 协议兼容（Claude Code / Anthropic SDK，支持 `x-api-key`、tool_use/tool_result、流式 thinking/text/tool_use 块）
- `POST /v1/responses`（及 `/responses`）—— OpenAI Responses 协议兼容（input 条目数组、instructions、function tools/function_call_output、命名 SSE 事件）
- **多模态图片输入** —— OpenAI Chat `image_url`、Responses `input_image`、Anthropic `image`（base64 data URI 或公网 http(s) URL），网关经 `/api/v1/files` presign 上传后把附件带入 Capy 消息（三种协议均已实测）
- `GET /v1/models` / `GET /v1/models/{model}` —— 自动发现当前账号的免费模型，带 `modalities` / `supports_reasoning` 能力字段
- `GET /healthz` / `GET /status` —— 探活与账号池状态
- **`/panel/` 管理面板** —— 账号增删启停、健康探测、模型策略，同一个 API key 鉴权
- **面板内直接登录加号** —— 支持邮箱 + 密码，也支持邮箱验证码（两种方式均已端到端实测），不需要桌面端、不需要 Windows；登录后若账号没有 `device_id`，自动走设备绑定码流程创建设备并启动设备隧道（失败只返回 `warnings`，不阻断登录）
- **原生 SSE** —— 走 Capy 官方公开 API（`/api/v1`）读流，轮次结束信号精确
- **面板日志** —— 运行日志（按对话/隧道/系统分通道）+ 请求指标 + 可选的 JSONL 归档
- **设备隧道** —— 服务器自己当在线 Capy 设备，不依赖桌面端
- 多账号轮转：加权随机 / 轮询 / 顺序耗尽，带冷却、熔断、连败降权
- 会话粘性：同一对话复用同一个 Capy thread
- **只反代免费模型**：付费模型一律 403，不会打到上游

> 流式输出优先接 Capy 桌面端 realtime WebSocket：同时解析 `reasoning-delta`、直接文本块
> （`text-start`/`text-delta`/`text-end`）与 `message_user` 工具参数增量，思考增量作为
> `delta.reasoning_content`、答案作为 `delta.content` 实时下发；两条文本通道按前缀对账去重，
> `message_user` 的 `final`/`needs_you` 都视为终态。公开 API SSE 仍用于权威收尾与事件游标。
> 详见 `docs/PROTOCOL.md` §9.3、§11。`CAPY2API_REALTIME=0` 可回退纯 public SSE。
>
> 客户端传入 OpenAI `tools` 时，网关用提示词级 JSON envelope 桥接：模型只输出约定 JSON，
> 网关做 schema 校验后转换成标准 `tool_calls`（流式/非流式均支持）；参数非法时带错误反馈单次重试，
> 仍失败返回 `invalid_tool_call`，不会把畸形 JSON 当普通文本泄漏或执行不完整参数。解析同时支持前后夹杂说明文字/代码围栏的平衡 JSON 对象恢复、标准 OpenAI `tool_calls` / `function_call` 形状，纠正提示会附带截断的参数 schema。详见 `docs/PROTOCOL.md` §11。
>
> 多模态图片输入（2026-12-17 续）：三种协议均从当前最新 user turn 提取图片（`image_url` / `input_image` / Anthropic `image` 块），
> 支持 `data:` URI 与公网 http(s) URL（远程拉取 20s 超时、单图 20MB、每轮最多 8 张/总 40MB，并拒绝内网/回环目标）；
> 网关先 `POST /api/v1/files` 申请 presign 再直传字节，随后把完整文件描述符随消息发给 Capy。
> 暂不支持音频/视频/PDF 与 `file_id` 引用。详见 `docs/PROTOCOL.md` §11.7。
>
> 流式保活与兜底：流式响应在等待上游超过 `server.heartbeat_interval`（默认 10s，0 关闭）时发送
> `: keepalive` SSE 注释（不携带数据、不会被当成 token）；公开 SSE 的纯 `heartbeat` 事件也不会刷新
> 无进展看门狗。整轮只有思考、没有正文与工具调用时，`server.reasoning_as_content`（默认开启，
> `CAPY2API_REASONING_AS_CONTENT=0` 关闭）会把思考文本作为正文下发；强制 `tool_choice` 时不做该兜底。
> 对话区分：自动按“最早一条 user 消息 + 客户端回传的 assistant 消息血缘”识别会话，新开对话会创建
> 新的 Capy jam（带首条消息标题），同一对话后续轮次只发新增 user/tool 输入、不再重复发送 system prompt；
> 也支持 `X-Capy-Session` / `X-Session-ID` / `conversation_id` / `prompt_cache_key` 等显式会话键。
> 旧的 `pool.default_session` 已改为仅在 `force_default_session=true` 时生效，避免把不同对话合并。
>
> 工具策略与错误分级：`tool_choice`（`auto` / `none` / `required` / 指定函数）与 `parallel_tool_calls=false`
> 生效；强制调用工具时普通文本不会先泄漏给客户端，而是纠正重试一次。请求级错误（HTTP 400/4xx 校验、
> 取消、`invalid_tool_call`）快速失败，不轮转账号、不惩罚账号池。请求体默认上限 32 MB
> （`server.max_body_mb` / `CAPY2API_MAX_BODY_MB`），超限显式返回 413 `request_too_large`。
> 流式请求带 `stream_options.include_usage=true` 时会在 `[DONE]` 前追加 usage 帧。
>
> 协议兼容层（2026-12-17 续）：三种入口共用同一套账号池、会话粘性、工具桥接、首字指标与错误分级。
> Anthropic 客户端把 Base URL 指向网关根地址（`ANTHROPIC_BASE_URL=http://<host>:8791`）、密钥用
> `x-api-key`（也接受 `Authorization: Bearer`），模型名填 Capy 免费模型（如 `particle/particle-1`）；
> `system` 可为字符串或文本块数组，assistant 的 `tool_use` 与 user 的 `tool_result` 会映射为内部
> 工具调用/工具结果消息；非流式返回 thinking/text/tool_use 内容块，流式按
> `message_start` → `content_block_start/delta/stop` → `message_delta` → `message_stop` 发事件。
> OpenAI Responses 客户端把 Base URL 指向 `http://<host>:8791/v1`；`input` 支持字符串或
> message/function_call/function_call_output 条目数组，流式按 `response.created` →
> `output_item.added` / `output_text.delta` 或 `function_call_arguments.delta` → `response.completed`
> 发送事件，失败时发 `error` + `response.failed`。两个适配层均为无状态：不支持
> `previous_response_id` 服务端续聊，客户端需回传完整历史（或使用会话头保持暖对话）。
>
> 速度与缓存（2026-12-17 续）：每个账号懒创建并复用一个常驻 realtime WebSocket Hub
> （`realtime.persistent` 默认开启，多 jam 订阅复用同一连接）；sticky 会话快照落盘到
> `<data_dir>/sessions.json`（`pool.session_persist` 默认开启），重启后按 lineage 恢复暖对话；
> `upstream.prewarm_jams`（默认 0）在后台为账号/模型保留已完成初始化回合的空白 jam，
> fresh 请求优先消费；`/status.cache` 与 `/metrics` 暴露命中率、input/cache_read、上下文用量与空闲分桶，
> 面板请求表新增缓存/上下文列。`server.cache_metrics`、`server.compact_warn_tokens`、
> `server.compact_rotate_tokens`、`upstream.system_change_action`（默认 `rebuild`）、
> `pool.sticky_wait_timeout`（默认 1.5s）、`upstream.send_via`（默认 `app`）可调。

### 流式请求与长会话

- `upstream.prewarm_jams` 默认关闭。启用后可设置 `upstream.prewarm_model` 为单个模型 ID，留空则不限制模型。预热会额外创建上游会话；未确认初始化回合结束时走普通新建流程。
- Responses 的 `reasoning.effort`、Chat 的 `reasoning_effort`、Messages 的 `output_config.effort` 只作用于当前请求。Particle-1 映射至 low/medium/high；DeepSeek V4.1 Flash Ads、GLM 5.3 Flash Ads 映射至 low/high/max（medium → high，xhigh → max）。none/minimal 使用最低档，不代表关闭思考。未知模型沿用 `upstream.reasoning_mode`。
- `upstream.max_prompt_chars` 按 UTF-8 **字节**计，默认 120000，并非模型上下文窗口。优先保留指令与最新输入；无法容纳时返回 `prompt_too_large`。Responses 续聊请回传历史；仅凭 `previous_response_id` 无法恢复上下文，传入该字段会返回 400。
- 轮询读取到的 assistant 用量会随响应返回，不额外阻塞请求查询账单。没有用量的传输路径仍可能返回零。流式输出中断会报告错误，收到部分正文不代表回合完成。

## 快速开始

### 1. 加账号

三种方式，按方便程度排：

**① 面板里直接登录**（最省事，无需桌面端）

打开 `http://<host>:8791/panel/`，输入 API key，在「账号登录」填邮箱 + 密码。
gateway 直接向 Clerk 换到 session，并从组织的设备列表自动补上 `device_id`；
如果组织下没有可用设备，登录流程会自动走绑定码流程创建设备并启动设备隧道（要求 `device_tunnel.enabled=true`），
响应里带 `device_enrolled` / `tunnel_started` / `warnings`；也可稍后在面板手动点「绑定设备」。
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

Anthropic Messages / OpenAI Responses 调用示例：

```bash
# Anthropic Messages（Claude Code 等可设置 ANTHROPIC_BASE_URL=http://<host>:8791）
curl http://127.0.0.1:8791/v1/messages \
  -H "x-api-key: $CAPY_API_KEY" -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{"model":"particle/particle-1","max_tokens":256,
       "messages":[{"role":"user","content":"你好"}]}'

# OpenAI Responses
curl http://127.0.0.1:8791/v1/responses \
  -H "Authorization: Bearer $CAPY_API_KEY" -H "Content-Type: application/json" \
  -d '{"model":"particle/particle-1","input":"你好"}'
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

首字延迟（`ttft_ms`）按模型流式输出的第一个增量计算（首个 `reasoning_content`、`content` 或 `tool_calls`）；
首字节（`ttfb_ms`）仍单独保留为 HTTP 响应体首字节时间。日志/面板把**上游首帧**（`first_frame_ms`，
只统计带推理/正文/工具负载的增量，不再把 `turn-start`/`status`/`heartbeat` 当成首帧）、
**思考首字**（`first_reasoning_ms`）与**正文首字**（`first_content_ms`）分开记录；`/status` 与 `/metrics`
分别暴露总体与按账号的 `ttft_p50_ms` / `ttft_p95_ms`（账号行 `ttft_p50_ms` / `ttft_p95_ms` / `ttft_samples`），
选号速度因子优先使用账号首字延迟（无样本时回退整段耗时）。
公开 API SSE 对最终答案仍是整段回报，实时 reasoning/content 增量依赖 realtime WebSocket 通道；
`particle/particle-1` 等直接以 `text-delta` 吐正文的模型现在也能逐块流式下发，不再等公开 SSE 收尾。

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
  realtime/    Capy realtime WebSocket 早期流（reasoning / 直接 text-delta / message_user 解析与去重）
  pool/        多账号池
  server/      OpenAI 兼容面（含会话键/暖对话、TTFT、tools 桥接）
  store/       账号持久化
  config/      配置（含可读时长类型）
capture/       mitmproxy 抓包套件
docs/          协议与部署文档
```

## 已知限制

- **流式依赖 realtime 早期通道**：公开 API SSE 对最终答案仍是整段回报；实时 `reasoning_content` /
  `content` 增量来自桌面端 realtime WebSocket，且无法提供上游未暴露的 token 级元数据（如逐 token logprobs）。
- **工具调用是提示词级桥接，不是 Capy 内部工具透传**：客户端 `tools` 被映射为文本 JSON envelope，
  网关校验后返回标准 `tool_calls`；Capy agent 自身内置工具（bash/read/write 等）不暴露给客户端，
  且模型偶尔不遵守 envelope 时只能单次纠正重试后报 `invalid_tool_call`。
- **多模态仅支持图片**：OpenAI Chat `image_url`、Responses `input_image`、Anthropic `image` 的 base64 data URI 或公网
  http(s) URL 已实测；暂不支持音频/视频/PDF、OpenAI `file_id` 引用，远程 URL 仅允许公网地址（禁 loopback/private/link-local）。
- **run 在设备上执行**：thread 绑定 `deviceId`，agent 会在该设备上跑。登录时会优先从组织已有设备中挑一台；
  如果该组织下还没有设备，登录流程会自动走绑定码流程创建设备并启动设备隧道（要求 `device_tunnel.enabled=true`），
  也可在面板点「绑定设备」手动触发；不需要先在组织里有一台桌面端设备。
- **不能注册**：Clerk 的 sign-up 要 captcha。
- **建线程走 `/app`（网关已处理）**：公开的 `POST /api/v1/threads` 要求 project，而免费账号
  的组织里通常没有 project；网关内部改为调用无 project 的 `/app/orgs/{org}/jams` 建线程，已实测可用。

`.gitignore` 挡住的目录：`auths/`（账号 client JWT）、`config.json`（api_key）、
`_test/`、`dist/`、`capture/out/`（抓包原始数据）、`data/`。
