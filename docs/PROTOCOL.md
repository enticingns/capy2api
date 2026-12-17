# Capy 私有 API 协议（逆向结果）

全部结论来自 **Capy 桌面端 0.10.0 真机抓包与实测**（2026-12-01），不是推测。

---

## 1. 认证

### 1.1 两级 token

| token | 形态 | 来源 | 生命周期 |
|---|---|---|---|
| client JWT | RS256，518 字节，含 `id` + `rotating_token` | `%APPDATA%\Capy\session-credential.json`，DPAPI + AES-256-GCM 加密 | 长 |
| session JWT | RS256，**782 字节**，含 `azp` | Clerk 换取 | 约 60 秒（`exp - iat`） |

### 1.2 client JWT 的解密

```
Local State → os_crypt.encrypted_key → 去掉 "DPAPI" 前缀 → CryptUnprotectData → 32 字节 AES key
session-credential.json → ciphertext → base64 → "v10" 后 12 字节 nonce，其余为 AES-256-GCM 密文
明文 = client JWT 字符串（不是 JSON）
```

注意：`device-credentials.json` 的密文解出来是 `capyd_...` 形式的设备令牌（49 字符），不是 JWT。

### 1.3 换 session JWT（最容易做错的一步）

```http
POST https://clerk.capy.ai/v1/client/sessions/{session_id}/tokens
Cookie: __client=<client_jwt>
Origin: capy://app
Content-Type: application/json

{}
```

→ `200 {"object":"token","jwt":"<782 字节>"}`

**为什么必须这样**：业务 API 校验 `azp` claim。Clerk 只在 token 请求带 `Origin` 时写入 `azp`，
而非 http scheme 的 Origin 与 `Authorization` 头互斥。四种组合的实测结果：

| 组合 | 结果 |
|---|---|
| `Cookie: __client` + `Origin: capy://app` | ✅ 782 字节，`azp=capy://app` |
| `Authorization: Bearer` + `Origin: capy://app` | ❌ 400 `origin_authorization_headers_conflict` |
| `Authorization: Bearer`，无 Origin | ⚠️ 200 但只有 757 字节，**无 `azp`**，业务 API 一律 401 |
| `Cookie: __client`，无 Origin | ⚠️ 同上，757 字节无 `azp` |

后两行是最隐蔽的坑：**token 能拿到、格式完全正常、长度只差 25 字符，但业务 API 全 401**。

### 1.4 无头登录（邮箱 + 密码）

面板添加账号不需要桌面端，也不需要在装有 Capy 的机器上导入。Clerk 的登录
可以直接调，实测 2026-12-01 通过。

**两步，且两步都必须是 form 编码**：

```http
# step 1：提交 identifier（不发信，只创建 attempt）
POST https://clerk.capy.ai/v1/client/sign_ins
Content-Type: application/x-www-form-urlencoded

identifier=<email>
```

→ `200`，`response.id` 是 `sia_...`，`response.status` 变成 `needs_first_factor`，
**client JWT 在响应头 `Authorization` 里**（518 字节）。

```http
# step 2：把密码作为第一因子提交
POST https://clerk.capy.ai/v1/client/sign_ins/{sia_id}/attempt_first_factor
Authorization: Bearer <step 1 拿到的 client JWT>
Content-Type: application/x-www-form-urlencoded

strategy=password&password=<password>
```

→ `200`，`response.status=complete`，`response.created_session_id` 就是 `sess_...`。
响应头里会返回**轮换后的新 client JWT**，要存这一个。

四个必须记住的点，每一个都在实测中误导过我：

| 坑 | 现象 | 正确做法 |
|---|---|---|
| 子路径名 | `attempts/first_factor` 一律 404 | 是 `attempt_first_factor`，直接在 sia id 下面 |
| 编码 | 用 JSON 发 step 1 得到 200 + `needs_identifier`，看起来像"账号不存在" | **form 编码**；JSON 会让 identifier 被静默忽略 |
| `Origin` 头 | 带上 Origin 后仍 200，但响应头不再返回 client JWT | 登录调用**不要**带 Origin（与 §1.3 的 token 换取正好相反） |
| 一次合一 | `{identifier, password}` 一起发仍停在 `needs_identifier` | 必须分两次调用 |

路径与编码的来源不是猜的：`clerk-js@6.48.1` 的
`SignIn.attemptFirstFactor` 调用 `_basePost({action:"attempt_first_factor"})`，
而 `SignIn.pathRoot = "/client/sign_ins"`。

**注册不可用**：`POST /v1/client/sign_ups` 返回
`captcha_missing_token`，所以只能登录已存在的账号。

**邮箱验证码**（`strategy=email_code`）走完全相同的两步，step 2 的 body 换成
`strategy=email_code&code=<6位>`；gateway 里两条路都已实测通过，面板登录页发送验证码并完成登录可用。

### 1.5 登录后必补 device_id

登录只给你 session 和 org，**不给你 device**，而创建 thread 必须有：

```
POST /app/orgs/{org}/jams -> 400 capy/InvalidRequest
  "A thread without a project runs in a new folder on a device"
```

从组织里挑一台设备即可：

```http
GET /app/orgs/{org}/devices
```

返回数组，含 `id`、`connected`、`lastConnectedAt`、`revokedAt`。
优先选 `connected=true`、未撤销、最近连接的那台。桌面端导入所得
的 device id（`device-ids.json`）与这里是同一个值。

2026-12-17 起网关在登录成功后若账号仍无 `device_id`，会自动执行
`POST /app/devices/code` → approve → poll 完成绑定并保存 `device_token`；若启用 `device_tunnel` 则立即
`Tunnels.Ensure` 启动隧道。绑定失败不阻断登录，只在响应 `warnings` 里返回原因（`device_enrolled=false`）；
面板手动「绑定设备」复用同一套 helper。

---

## 2. 业务 API

Base：`https://api.capy.ai`
**所有业务路径都带 `/app` 前缀。** 不带前缀一律 404 空 body——这正是最初误判「API 不可达」的原因。

### 2.1 请求头族（每次都要带全）

```http
Authorization: Bearer <session_jwt>
Origin: capy://app
x-capy-client-surface: desktop
x-capy-client-features: message-edit,visual,ads-models
x-capy-client-timezone: Asia/Shanghai
x-capy-client-id: <32 位 hex 客户端实例 id>
traceparent: 00-<32hex trace>-<16hex span>-01
b3: <32hex trace>-<16hex span>-1
User-Agent: Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Capy/0.10.0 Chrome/156.0.8078.80 Electron/45.2.3 Safari/537.36
Accept: */*
```

`traceparent` 与 `b3` 是同一组 id 的两种编码，每个请求新生成。

### 2.2 已确认端点

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/app/me` | 用户资料 |
| GET | `/app/models` | 模型目录，实测 63 个（**不含 ads 变体**） |
| GET | `/app/orgs/{org}/models/routing` | **路由表，ads 变体在这里** |
| GET | `/app/orgs/{org}/models/settings` | `{"outOfUsage":"free_model",...}` |
| GET | `/app/orgs/{org}/models/connections` | 订阅 / BYOK 状态 |
| GET | `/app/me/themes`、`/app/me/passkeys`、`/app/me/notifications` | |
| GET | `/app/organizations` | |
| GET | `/app/orgs/{org}`、`/app/orgs/{org}/members` | |
| GET | `/app/orgs/{org}/jams?limit=N` | thread 列表（简版） |
| POST | `/app/orgs/{org}/threads` | thread 列表（带 pages/folders 的完整版） |
| POST | `/app/orgs/{org}/jams` | **建 thread + 发首条消息** |
| POST | `/app/orgs/{org}/jams/{jam}/message` | **发消息** |
| POST | `/app/orgs/{org}/jams/{jam}/interrupt` | 中断当前轮 |
| POST | `/app/orgs/{org}/jams/{jam}/messages/{eventId}/cancel` | 取消排队消息 |
| GET | `/app/orgs/{org}/jams/{jam}/events?limit=N` | **事件列表（轮询用这个）** |
| GET | `/app/orgs/{org}/jams/{jam}/events/stream` | NDJSON 事件流（对新建 jam 会立刻 end，见 3.4） |
| GET | `/app/orgs/{org}/jams/{jam}/events/outline` | 事件大纲，含问答对 |
| GET | `/app/orgs/{org}/jams/{jam}/events/context-usage` | 上下文用量 |
| GET | `/app/orgs/{org}/jams/{jam}` | thread 详情（`status` / `runStatus`） |
| GET | `/app/orgs/{org}/jams/{jam}/machines`、`/usage` | |
| GET | `/app/orgs/{org}/jams/{jam}/git/status`、`/git/turns` | |
| GET | `/app/orgs/{org}/jams/{jam}/plugins`、`/pulls`、`/handoff`、`/local-pulls` | |
| GET | `/app/orgs/{org}/jams/{jam}/paper/files`、`/operations`、`/service-previews` | |
| GET | `/app/orgs/{org}/jams/{jam}/children/page`、`/ad` | |
| GET | `/app/orgs/{org}/devices` | |
| GET | `/app/orgs/{org}/projects`、`/service-users`、`/automations` | |
| GET | `/app/orgs/{org}/billing`、`/billing/catalog`、`/billing/offer` | |
| GET | `/app/orgs/{org}/issues/assigned-count`、`/issue-prefix` | |
| GET | `/app/orgs/{org}/onboarding` | |
| GET | `/app/orgs/{org}/integrations/{github,slack}/...` | |

### 2.3 发消息

```http
POST /app/orgs/{org}/jams/{jam}/message
Content-Type: application/json

{
  "text": "用户输入",
  "mentions": [],
  "model": null,
  "delivery": "interrupt",
  "files": null,
  "clientKey": "<随机 UUID v4>",
  "editOf": null,
  "switchTo": null,
  "retryOf": null
}
```

真实客户端发**全字段带显式 null**，而不是省略字段——照抄这一点，别自己精简。
`model: null` 表示「用 thread 当前模型」；传 `{"modelId":"..."}` 则本条消息覆盖模型。

`delivery` 取值：`queue`（排队）/ `steer`（引导，不打断）/ `interrupt`（打断当前轮）。

响应：`200 {"id":"<eventId>","deduped":false}`

### 2.4 建 thread

```http
POST /app/orgs/{org}/jams
Content-Type: application/json

{
  "jamId": "jam_<26 位 ULID>",
  "requestId": "<26 位 ULID>",
  "title": null,
  "message": "首条用户输入",
  "model": { "modelId": "...", "reasoningMode": null, "modes": null },
  "mentions": null,
  "files": null,
  "clientKey": "<UUID v4>",
  "machineSize": null,
  "device": {
    "deviceId": "device_...",
    "workspace": { "kind": "worktree" }
  },
  "branches": null,
  "environmentVariables": null,
  "slackChannelId": null,
  "promptVariant": null,
  "personal": null,
  "memberIds": null
}
```

两个要点，错了就建不出能跑的线程：

1. **`jamId` 由客户端生成**（26 位 Crockford base32 ULID），不是服务端分配。
   `requestId` 同样是 ULID，作为幂等键。
2. **`device` 必须给**。不给的话线程没有执行机器，agent 跑不起来。
   `deviceId` 来自 `%APPDATA%\Capy\device-ids.json`（org → device_xxx）。
   `workspace.kind` 用 `"worktree"`，与桌面端一致。

`title` 传 null，服务端会用首条消息生成标题。

---

## 3. 事件

### 3.1 事件流是 NDJSON，不是 SSE

`GET /app/orgs/{org}/jams/{jam}/events/stream` 返回 `application/x-ndjson`，每行一个 JSON：

```json
{"kind":"page","serverNow":"2026-12-01T08:48:15.606Z"}
{"kind":"event","item":{"id":"01M8...","jamId":"jam_...","kind":"message","state":"...","payload":{...}}}
{"kind":"end","cursor":"...","avatarUrls":[...]}
```

### 3.2 事件类型

| kind | 说明 |
|---|---|
| `message` | 用户消息。`payload.actor.type == "user"`，`state` 为 `failed`/`answered` |
| `assistant` | agent 输出，见 3.3 |
| `tool_result` | 工具返回。`actor.type == "system"`，`payload.assistantEventId` 指回发起它的 assistant 事件 |
| `error` | 错误。`payload.code` / `payload.message`，如 `region_unsupported` |
| `control` | 控制指令。`payload.command.type == "stop"` 表示用户中断 |
| `rule` | 规则触发 |
| `notification` | 通知（见 3.5：会插在两次 assistant 之间） |

### 3.3 助手输出：**答案是工具调用，不是文本块**

助手事件 `kind: "assistant"` 的 `payload.blocks[]` 是分块数组：

```json
{
  "actor": {"type": "agent", "jamId": "jam_..."},
  "blocks": [
    {"id":"reasoning-0","type":"thinking","text":"模型的思考过程","presentation":"displayed"},
    {"id":"b1","type":"tool_use","toolCallId":"...","toolName":"bash",
     "args":{"command":"ls","description":"list files"}},
    {"id":"b2","type":"tool_use","toolCallId":"...","toolName":"message_user",
     "args":{"state":"final","text":"<真正的回答>"}}
  ],
  "stopReason": "tool_use",
  "model": {"modelId":"deepseek/deepseek-v4.1-flash-ads",
            "providerModelId":"@cf/deepseek-ai/deepseek-v4.1-flash-1017",
            "reasoningMode":"high"},
  "route": {"source":"capy","providerId":"gravity"},
  "usage": {"inputTokens":61439,"outputTokens":245,"cacheReadTokens":60928,
            "reasoningTokens":25}
}
```

**取回答的正确方式：**

| block type | toolName | 含义 | 是否要转发 |
|---|---|---|---|
| `thinking` | — | 模型思考 | 否（可作 `reasoning_content`） |
| `tool_use` | `message_user` | **对用户说话** | **是，`args.text`** |
| `tool_use` | `bash` / `read` / … | 工具调用 | 否 |
| `text` | — | 文本块 | 见 3.5，需去重 |

`message_user.args.state` 取值（均已实测）：

| state | 含义 | 是否终止本轮 |
|---|---|---|
| `final` | 正常交答案 | 是 |
| `needs_you` | agent 反问用户、等回复 | **是**（`args.ask` 是问题） |
| `progress` | 中途进度播报 | 否 |

**完成判定不能用 `stopReason`**：deepseek 所有轮次都是 `stopReason: "tool_use"`，
包括交付答案那一轮。可靠信号是 `message_user` 且 `state ∈ {final, needs_you}`。

### 3.4 读事件：用轮询，不要用流

这是踩过的坑。`/events/stream` 对**新建的 jam** 会立刻发
`{"kind":"page"}` `{"kind":"end"}`——它先回放历史（空）、然后结束。
把 `end` 当成「本轮结束」会让网关在 agent 还没启动时就返回空答案
（实测 4 秒返回空内容）。

正确做法：**轮询 `GET /events?limit=N`**，用事件 `id` 去重，直到：

1. 出现 `message_user` 且 `state ∈ {final, needs_you}` → 完成
2. jam `status` 变成 `idle` 且期间见过 agent 事件 → 完成
3. jam `status` 变成 `failed` → 报错
4. 自己设的 deadline 到 → 超时

`GET /jams/{jam}` 返回的 `status` / `runStatus` 实测取值：`idle` / `working` / `failed`。
注意：jam 创建后初始状态就是 `idle`，所以「idle」只有在**已经见过 agent 事件**后才能当成完成。

### 3.5 关键坑：同一答案会以两个事件发两遍

`zai/glm-5.3-flash-ads` 和 `particle/particle-1` 会先发 `type:"text"` 块
（`stopReason: "end_turn"`），随后通过 `message_user` **重发**同一答案，
两者是**独立事件**：

```
assistant A  stop=end_turn  [text]         "……"   ← 第一份
notification
assistant B  stop=tool_use  [message_user] "……"   ← 第二份（官方交付）
```

只在单个 payload 内去重不够，必须在**会话层面**去重：
缓冲 `text` 块，一旦本轮出现 `message_user` 就丢弃缓冲、只发 `message_user`；
若整轮都没出现 `message_user`，才把缓冲的 `text` 块作为兜底发出。

---

## 4. 免费模型识别（本项目的核心）

这个网关只反代 **免费** 模型，免费分两档，判定来源不同，**必须两个源合并**。

### 4.1 判据（客户端原文）

renderer `index-BSCfgbnX.js`：

```js
function yPn(e){ return e.kind === `credits`
                    && e.entry.pricing?.input === 0
                    && e.entry.pricing?.output === 0 }
function vPn(e){ ... ads: e.routes[0].entry.ads === true,
                     note: ads ? `Free, supported by ads` : `Free on Capy` }
```

| 档位 | 判据 | 出现在哪个接口 |
|---|---|---|
| Capy 免费 | `pricing.input == 0 && pricing.output == 0` | `GET /app/models` |
| 广告支持免费 | `entry.ads == true`（id 以 `-ads` 结尾） | `GET /app/orgs/{org}/models/routing` |

### 4.2 两个源都不能省

- `GET /app/models` 的 63 个模型里，**只有一个** pricing 是 0/0
  （`particle/particle-1`），且它的 `ads` 是 `null` 而不是 `true`。
  只按 `-ads` 后缀判断会漏掉它。
- `-ads` 变体**完全不在** `/app/models` 里（63 个 id 中不含 "ads" 子串），
  只出现在 routing 的 `credentials[].ticks[].models[]` 里。
  只按 pricing 判断会漏掉它们。

合并后本账号结果正好 3 个：

```
particle/particle-1                 Free on Capy
deepseek/deepseek-v4.1-flash-ads    Free, supported by ads
zai/glm-5.3-flash-ads               Free, supported by ads
```

### 4.3 坑：`pricing` 可能是 `null`

`openai/gpt-6-cyber`、`openai/gpt-5.6-cyber` 等模型的 `pricing` 是 **`null`**：

```json
{"id":"openai/gpt-6-cyber", "pricing": null, ...}
```

Go 里若把 `Pricing` 声明成值类型，`null` 会解成零值 `{0,0,0}`，
和「真的免费」无法区分，导致这些付费模型被误判为免费。
**必须用指针并显式判空**（`m.Pricing != nil`）。客户端的 `pricing?.input === 0`
天然规避了这一点。

实测对比：修复前网关返回 5 个「免费」模型（多出两个 cyber），修复后正好 3 个。

---

## 5. 三模型行为差异（实测）

| | deepseek-v4.1-flash-ads | glm-5.3-flash-ads | particle-1 |
|---|---|---|---|
| `stopReason` | 始终 `tool_use` | 出现 `end_turn` | 出现 `end_turn` |
| 是否发 `type:"text"` 块 | 从不 | 先发，再用 `message_user` 重发 | 先发，再用 `message_user` 重发 |
| 单次问答耗时 | ~9.6s | ~11.3s | ~11.5s |
| 去重是否必需 | 否 | **是** | **是** |

---

## 6. 已知上游限制

- `deepseek/deepseek-v4.1-flash-ads`（广告支持的免费版）**仅限美/加/英/澳/新/爱六国**，
  在中国区调用会立刻失败，通知原文：
  > The free version of this model, supported by ads, is available only in these countries:
  > United States, Canada, United Kingdom, Australia, New Zealand, and Ireland.
  > Pick the paid version of the same model, or pick another model.
- 该失败会写进 `GET /app/me/notifications`（`kind: "error"`），
  jam 的 `status` / `runStatus` 变成 `failed`，事件流里出现
  `{"kind":"error","payload":{"code":"region_unsupported",...}}`。

---

## 7. 已验证的端到端链路

2026-12-01 用网关实跑通过，三个免费模型全部 200：

| 模型 | 耗时 | 返回 |
|---|---|---|
| `deepseek/deepseek-v4.1-flash-ads` | 9.6s | 118 字符 |
| `zai/glm-5.3-flash-ads` | 11.3s | 39 字符 |
| `particle/particle-1` | 11.5s | 40 字符 |

流式同样通过：`role` 帧 → 内容帧 → `[DONE]`。UTF-8 往返无损。

轮询生命周期（网关日志实录）：

```
poll#1 events=1 new=1 status="idle"     sawAssistant=false
poll#2 events=1 new=0 status="idle"     sawAssistant=false
poll#3 events=2 new=1 status="working"  sawAssistant=false
poll#4 events=2 new=0 status="working"  sawAssistant=false
done after 5 polls (message_user states=[final])
```

---

## 8. 验证边界与已知限制

- **工具调用（2026-12-17 已实测）**：OpenAI 的 `tools` / `tool_calls` 与 Capy 的
  agent 工具不是一一对应；网关改用提示词级 JSON envelope（`capy_tool_call` / `capy_tool_calls`）
  让模型输出调用意图，解析、校验后转换为标准 `tool_calls`。详见 §11.2。属于提示词级桥接，
  不暴露 Capy 内部 bash/read/write 工具；模型偶发不守 envelope 时最多单次纠正重试后报 `invalid_tool_call`。
- **多模态输入（2026-12-17 三协议已实测）**：`POST /api/v1/files` 申请 presign，直传后把
  `{fileId,name,mediaType,sizeBytes}` 随消息发送。当前仅支持图片（data URI 或公网 http(s) URL），
  暂不支持音频/视频/PDF 与 `file_id` 引用。详见 §11.7。
- **增量粒度**：公开 API SSE 的最终答案仍是按消息回报（§9.3）；2026-12-17 起流式网关优先叠加
  Capy 桌面端 realtime WebSocket，提前透出 `reasoning_content` 与 `message_user` 最终文本增量（§11.1），
  但这不是公开 API 的能力，也不包含上游未提供的 token 级元数据。
- **`reasoningMode`**：`low` / `medium` / `high` / `max` 按模型不同，
  可选值全集未逐一验证。
- **多组织切换**：当前账号只有一个 org。
- **其他账号的免费集合**：免费模型集合是按账号/地区下发的，
  换账号后需要重新发现，未验证跨账号差异。
- **`POST /api/v1/threads`**：公开端点需要 project，当前免费 org 没有 project，未能打通（§9.4）；
  gateway 建线程统一走 `/app/orgs/{org}/jams`，已实测可用。

---

## 9. 公开 API（`/api/v1`）与传输选择

Capy 除桌面端那套私有 `/app` API 外，还有**官方公开、有 OpenAPI 文档**的一套：

```bash
curl https://docs.capy.ai/openapi.json      # 358KB，openapi 3.1.0，100+ 端点
```

鉴权是 `bearerAuth`，凭证形如 `capy_...`（48 字符），与 session JWT 完全无关，
**不轮换**。用户在 Capy 设置页 → API 可以自己建，也可以程序化签发（见 9.1）。

### 9.1 签发 API key

```http
POST /app/orgs/{org}/api-keys
Content-Type: application/json

{"name": "capy2api-gateway"}
```

→ `200 {"key": {...}, "plaintext": "capy_..."}`

**明文只返回这一次**，丢了只能重新签发。网关在加号/登录/测试时自动签发并存进
账号文件的 `api_key` 字段。

注意这个端点的 `Content-Type` 必须显式给 `application/json`；用 form 编码
会得到 `415 Unsupported content-type`。

### 9.2 流式读答案

```http
GET /api/v1/threads/{threadId}/stream?until=run
Authorization: Bearer <capy_key>
Accept: text/event-stream
```

`until=run` 让服务端在当前轮结束时关闭流，调用方不用自己判断轮次边界。

帧类型（来自文档 `StreamEvent`）：

| event | data | 用途 |
|---|---|---|
| `status` | 线程状态 | 忽略 |
| `transcript` | `MessageEncoded`，带 `source`/`text`/`id` | 已提交消息，**权威文本** |
| `run` | `{phase:start\|end}` | 忽略 |
| `turn` | `{phase:start\|end, outcome:settled\|aborted\|dropped}` | 忽略 |
| `assistant` | `{callId, text}` | 实时文本 |
| `tool_call` / `subagent` / `task` | 各自结构 | 忽略 |
| `heartbeat` | JSON | 忽略 |
| `error` | `{code: unauthorized\|forbidden\|stream_unavailable\|internal, message}` | 报错 |
| `done` | JSON | 结束 |

### 9.3 实测：免费模型**不逐 token 流式**

用 `maybe` 逐帧打时间戳，三个免费模型的行为一致：

```
+0.91s  status
+3.13s  turn
+6.42s  assistant  call=call_2b7  len=149   ← 整段答案，一个帧
+6.43s  turn end
+6.71s  transcript source=assistant len=149
+6.71s  done
```

`assistant` 帧只有 **1 个**，`text` 就是完整答案。原因是答案由服务端 agent 产出后
整块回报，模型侧没有增量可透传。

所以：**原生 SSE 不能带来逐字流式**。它能带来的是更精确的轮次结束信号。

同一提示词、各跑 3 次的对比：

| 传输 | 平均 | 区间 | 波动 |
|---|---|---|---|
| 公开 API SSE | 6.11s | 5.66–6.74 | 1.08s |
| 轮询 `/events` | 7.11s | 5.43–8.47 | 3.04s |

平均快约 1 秒，但真正值得换的是**波动从 3 秒收到 1 秒**：轮询的完成检测取决于
poll 恰好落在轮次结束后多久，SSE 的 `done` 帧是精确的。

### 9.4 `POST /api/v1/threads` 建不了无 project 线程

公开 API 的建线程端点在 schema 里只要求 `requestId` + `message`，但实测：

- 不带 `projectId` → `400`，**空 body**
- 带 `projectId`（先 `GET /api/v1/projects` 拿）→ 该组织 `items` 为空，没有可用的 project

而 `/app/orgs/{org}/jams` 允许无 project 的线程（报错原文：
"A thread without a project runs in a new folder on a device"）。

**因此当前分工**：

| 步骤 | 用哪条 |
|---|---|
| 建 thread | `/app/orgs/{org}/jams`（无 project，带 device） |
| 发消息 | `/api/v1/threads/{id}/message` 或 `/app/.../messages` 都行 |
| 读流 | `/api/v1/threads/{id}/stream`（原生 SSE） |
| 模型 / 用量 | `/api/v1/models`、`/api/v1/usage`、`/usage/balance` |
| 免费模型发现 | 仍必须用 `/app`（见 §4） |

`/api/v1/threads/{id}/message` 在 `/app` 建的无 project 线程上实测可用（200），
所以后续可以逐步把发消息也迁过去。


## 10. 设备隧道（让服务器自己当设备）

### 10.1 为什么需要

Capy 的线程跑在**设备**上，不是云端。绑定了设备之后建线程仍然会失败：

```
POST /app/orgs/{org}/jams -> 400
{"_tag":"capy/InvalidRequest","message":"This device is offline"}
```

设备记录存在 ≠ 设备可用。**必须有客户端连在设备隧道上**，Capy 才认为它在线。
桌面端就是那个客户端；本项目的 `internal/devicetunnel` 是它的替代实现，
让服务器自己成为一台在线设备，不再依赖任何桌面安装。

### 10.2 握手

```
dials wss://device-tunnel-production.cloud.capy.ai/tunnel
      Authorization: Bearer <capyd_ token>
```

鉴权走**握手阶段的 HTTP 头**，不是帧内字段。token 来自绑定流程
（`POST /app/devices/code` → approve → poll 返回的 `enrolled.token`），
49 字符，`capyd_` 前缀。

连上后客户端必须先发 hello：

```json
{"type":"hello","contractVersion":2,"deviceId":"device_...",
 "hostname":"srv-xxxxxxxx","os":"linux","arch":"x86_64",
 "workspaces":[],"worktreeBase":"/path","clientVersion":"..."}
```

服务端依次回：

```
<- {"type":"ping"}                                  → {"type":"pong"}
<- {"type":"session-config","backingId":...,"bearer":...,"transferSecret":...}
      → {"type":"workspaces-changed","workspaces":[]} 然后 {"type":"ready"}
<- {"type":"preference-changed","autoSync":true}
```

**顺序是个坑**：必须先进入读循环再等 `session-config`。如果先阻塞等它，
那帧只能由读循环收到，就会死锁——本项目第一版正是卡在这里，表现为
"连上了但 20 秒无响应"。

`session-config` 里带 `bearer` 和 `transferSecret`，属于密钥，**不能写日志**。

### 10.3 机器 RPC

服务端要设备干活时开一个流：

```
<- {"type":"open","streamId":N,"path":"/v1/invocations","headers":{...}}
<- 二进制帧：4 字节大端 streamId + body
<- {"type":"close","streamId":N}
```

请求体是 `{"handler":"...","params":{...}}`，客户端回三段：

```
→ {"type":"response","streamId":N,"status":200,
   "headers":{"content-type":"application/json","content-length":"..."}}
→ 二进制帧：4 字节大端 streamId + JSON body
→ {"type":"close","streamId":N}
```

结果信封两种形态：

```json
{"status":"succeeded","result":{...}}
{"status":"failed","error":{"code":"MachineServer.*","message":"..."}}
```

已实现并实测的 handler：

| handler | 参数 | 说明 |
|---|---|---|
| `worktree_ensure` | `root` | 建目录，拒绝逃出 worktreeBase |
| `worktree_list` | — | 返回已 `worktree_ensure` 登记的 root/state/commit/checkouts/createdJamId（修复云端等约 5.5s 才起 turn） |
| `volume_landed` | `mounts` | 直接回报已就绪 |
| `volume_probe` | `mounts` | 检查挂载点是否存在 |
| `bash` | `command`, `timeoutSeconds` | **默认关闭**，见 10.4 |
| `bash_output` | — | 固定回 `not-running`（命令跑完即返回） |
| `read` | `path`, `offset`, `limit` | 按行切片 |
| `write` | `path`, `content` | 整文件写入 |
| `edit` | `path`, `oldString`, `newString`, `replaceAll` | 唯一匹配才改 |
| `file_read` | `path` | 带 sha256，不存在回 `missing` |
| `file_write` | `path`, `content`, `baseSha` | sha 不匹配回 `conflict` |

除 `bash` 外所有路径都经 `resolveIn` 限制在 `worktree_base` 内，
并做 `EvalSymlinks`，防止软链接跳出沙箱。

### 10.4 安全边界

`bash` 执行的是**远端 agent 发来的任意命令**，以服务进程的用户身份运行。
这是协议本身的性质，不是实现缺陷。因此：

- 默认 `allow_bash: false`，未开启时回 `MachineServer.Unavailable`
- 开启前应把服务用户权限压到最小，并对 `worktree_base` 单独设权限
- 设备 token 等同于该设备的身份凭证，泄露即可被他人当作该设备接入

### 10.5 实测结果

两个账号各自绑一个随机名设备（`srv-xxxxxxxx`），服务器持两条独立隧道：

```
device tunnel: online as srv-382nq7vv (device_01M8V83ST...)
device tunnel: online as srv-tbx6llxl (device_01M8V83QT...)
```

生产环境连续 6 次对话：**6/6 成功**，耗时 7.4–11.9s，全部走
`jam=... done via public SSE`，桌面端自始至终未运行。

---

## 11. 流式早期通道与工具桥接（2026-12-17）

### 11.1 Capy realtime WebSocket 早期流

公开 API SSE 的最终答案仍是一次性帧（§9.3）。为压低首字延迟，流式请求在调用 public SSE 的同时
后台连接桌面端同款 realtime 通道：

```
wss://realtime-production.cloud.capy.ai/realtime
→ {"type":"auth","token":"<Clerk session JWT>"}
→ {"type":"subscribe","scopes":["jam:<jamID>"]}
← subscribed
← llm-event: reasoning-delta / tool-input-start|delta|end / tool-call ...
```

- 模型的最终答案通过 `message_user` 工具参数流式下发，JSON 为 `{"state":"final","text":"..."}`；
  网关的 `FinalTextTracker` 增量解析 `text`（支持任意碎片切分与转义）。
- 流式响应映射：`delta.reasoning_content` = 思考增量，`delta.content` = 最终答案增量；
  首个增量到达即记 TTFT（`ttft_ms`），不再把 HTTP 首字节（`ttfb_ms`）当首字。
- 两条来源（realtime vs public SSE）做前缀对账：以已发送 `clientText` 为准，任一来源累计文本
  是其严格前缀扩展时只发新增后缀，分歧时记录日志并停用该来源，避免重复/截断。
- 开关：`realtime.enabled` 默认开启；环境变量 `CAPY2API_REALTIME=0` 可禁用回退 public SSE。
- 边界：realtime 与 public SSE 是内容相同但切分/时序不同的两条流；非流式请求不使用早期流。

### 11.2 OpenAI tools 提示词级桥接

Capy agent 的内置工具与 OpenAI 客户端 `tools` 不是同一体系，因此网关不把 `tools` 透传给 Capy
内部工具，而是：

1. `directiveFor(req)` 把有效 `type=="function"` 定义（name/description/JSON Schema）写入指令，
   要求模型只输出单个 JSON envelope：`{"capy_tool_call":{"name":"...","arguments":{...}}}`，
   多调用用 `{"capy_tool_calls":[...]}`；禁止 markdown fence / 解释文字。
2. `toolGate` 在流式输出开始时缓冲“可能为工具调用 JSON”的前缀（空白 / code fence /
   `{"capy_tool_call`），普通文本第一个 delta 不缓冲直接放行；确认普通文本后立即 flush。
3. `parseToolCalls` 解析 envelope，校验工具名存在、`arguments` 为 JSON object、required 字段、
   基础 JSON 类型、enum、`additionalProperties:false`，生成 `call_<24hex>` ID。
4. 流式返回标准 `delta.tool_calls` + `finish_reason:"tool_calls"`；非流式返回
   `message:{role:"assistant",content:null,tool_calls:[...]}`。
5. 解析/校验失败且尚未向客户端输出时，向同一账号同一 jam 发一次错误反馈纠正提示并重试一次；
   仍失败返回 `invalid_tool_call`（HTTP 422 / 流内错误），不把畸形 JSON 当文本泄漏或执行不完整参数。
6. 后续 `role:"tool"` 结果消息会渲染为 `Tool result (<name>): ...` 注入下一轮；暖会话下
   `latestTurn` 优先取最后一条 user 之后的 trailing tool results，避免重复问旧问题。
7. 稳健性增强（2026-12-17）：`tool_calls` / `function_call` 形状与 `capy_tool_call*` 一样被识别和缓冲；
   输出前后夹杂解释文字或代码围栏时，`extractToolEnvelopeObject` 扫描平衡 JSON 对象恢复调用；
   标准 OpenAI `tool_calls`（嵌套 `function`）与 `function_call` 形状直接兼容；纠正提示会附带
   截断到 600 字符的参数字段 schema，帮助模型一次改对（e2e 已用 `get_weather(city=北京)` 回归通过）。

### 11.3 暖对话、会话区分与首字口径

- 会话 key 解析优先级：
  1. 显式会话 header：`X-Capy-Session`、`X-Session-ID`、`X-Session-Affinity`、`Session-ID`/`Session_ID`、
     `X-Conversation-ID`/`Conversation-ID`，以及 Claude Code / OpenCode / multi-turn-session / LiteLLM /
     TFY 等 agent 客户端常见会话头；
  2. 请求体显式字段：`conversation_id`、`session_id`、`prompt_cache_key`；
  3. 旧兼容：`pool.default_session` **仅在 `pool.force_default_session=true` 时生效**；
  4. 自动会话：按最早一条非空 user 消息生成 anchor；OpenAI `user` 只作为命名空间与 anchor 组合，
     不再单独当会话键（避免同一用户的所有新对话被折叠）。
- 显式 key 均按 API key 名隔离（`k:<keyName>|sid:<source>=<value>`）；同 key 请求串行锁。
- 自动会话用**消息血缘**区分“同一对话续轮”与“开头相同的新对话”：
  - 会话完成一轮时记录 `lastReplySig`（最终文本或 tool_calls 的规范化摘要）和 `userCount`；
  - 下一轮请求携带上一轮 assistant 消息时，摘要匹配才复用原 jam（tool result 轮也走同一规则）；
  - 新对话只有一条 user 消息时：完全相同的首轮请求在 10s 内视为重试；超过窗口或旧会话已有多轮 user
    消息则分配新 slot，创建新 jam；
  - 新 jam 用首条用户消息生成短标题（≤60 字），可在 Capy 页面区分。
- 暖对话每轮只发送**新增输入**（最新 user 消息或 trailing tool results），不再重复发送 system/developer
  prompt、directive 与历史；`instrSig` 变化（plain-text ↔ tools 桥接模式切换）时才新建 jam。
  新 jam 的 `max_prompt_chars` 默认 120000，截断时**固定保留 system/directive**，优先裁掉最早的对话历史。
- `reqlog.Event` / 面板新增 `session_source`、`jam_id`、`sticky`、`prompt_chars`、`instruction_changed`、
  `system_changed`；面板“会话”列显示“新对话/复用”，悬停可见 jam id、来源与本次发送字符数。
- `reqlog.Event.TTFTMs` / `/status` `ttft_p50_ms`/`ttft_p95_ms`/`ttft_samples` / `/metrics`
  `capy2api_ttft_p50_ms`、`capy2api_ttft_p95_ms` 按首个模型增量（reasoning/content/tool_calls）统计；
  `ttfb_ms` 保留为 HTTP 首字节。
- `upstream.reasoning_mode`（env `CAPY2API_REASONING_MODE`）可传 `none|instant|minimal|low|medium|high|xhigh|max|persistent`；
  为空则用模型默认。实测 `low` 比默认最快且工具调用正常。
- 剩余首字延迟的主要来源是 Capy 云端 `turn-start` 固定约 1.5s + 模型 prefill/思考；
  网关自身在暖轮次只发增量文本、setup 约 0.5–0.9s，无法把最终答案首字压到本地 App 的 1s 级。

### 11.4 分段延迟观测、账号 TTFT 加权、工具策略与错误分级（2026-12-17，借鉴 workbuddy-manager）

- **分段首字口径**：`trace` 记录 `firstFrame`（首个带推理/正文/工具负载的增量；`status`/`heartbeat`/
  `turn-start`/`step-start` 等无负载帧不计）、`firstReasoning`（首个 `reasoning_content`）、
  `firstContent`（首个对客户端可见的 `content` 或 `tool_calls`）。
  强制工具模式下被缓冲且最终丢弃的普通文本只记模型首 token（影响 `ttft_ms`），不记 `firstContent`。
  `reqlog.Event` 新增 `first_frame_ms` / `first_reasoning_ms` / `first_content_ms`；`/status.requests` 新增
  `first_frame_p50/p95/samples` 与 `first_content_p50/p95/samples`；面板“首字 / 正文”列与汇总卡分开展示。
- **账号级 TTFT 统计与选号加权**：每次成功尝试从开始到首个模型 token（reasoning/text/tool gate）的时延写入
  `Lease.NoteFirstToken`，`EntryStats` / `Snapshot` 新增 `ttft_p50_ms` / `ttft_p95_ms` / `ttft_samples`；
  `/metrics` 新增 `capy2api_account_ttft_p50_ms` / `capy2api_account_ttft_p95_ms`。自适应选号在有 TTFT 样本时
  按 `8/(8+p50秒)` 计算 speed（无样本回退整段耗时 `25/(25+p50秒)`），避免回答越长越被误判为慢号。
- **错误分级**：`pool.FailureClient`（`client_error`）覆盖 HTTP 400/404/405/413/415/422、`context.Canceled`
  和本地 `invalidToolCall` 校验错误（device offline / 401 / 403 / 429 仍走原有优先分类）。客户端/请求级错误
  不轮转账号、不增加 `fails`、不缩 AIMD limit、不拉熔断、不写入延迟/成功样本，也不走熔断阻塞路径；
  blocking 返回 HTTP 400 `invalid_request`（`invalid_tool_call` 仍为 422），stream 结束帧错误码区分
  `canceled` / `invalid_request` / `invalid_tool_call`。`retryableUpstream` 对客户端错误直接返回 false。
- **请求体上限**：`server.max_body_mb`（env `CAPY2API_MAX_BODY_MB`，默认 32）。`http.MaxBytesReader` 显式
  读体，超限返回 HTTP 413 `request_too_large`（提示上限字段），不再截断成误导性的 JSON 解析错误。
- **工具策略**：`tool_choice` 支持 `auto` / `none` / `required`(any) / `{"type":"function","function":{"name":...}}`
  （兼容顶层 `name`）；`parallel_tool_calls=false` 禁止多调用。`none` 禁用工具桥接；named 过滤到指定工具，
  未知工具或 required 无可用工具返回 400 `invalid_tool_choice`。强制模式下 `toolGate` 暂存全部文本直到
  收到 `tool_calls`，普通文本不泄漏给客户端，改为工具纠正提示重试一次，仍失败返回 422 `invalid_tool_call`；
  空回合恢复在强制模式下也使用工具纠正提示。
- **流式 usage 兼容**：请求带 `stream_options.include_usage=true` 时，在 `finish_reason` 帧与 `[DONE]`
  之间追加一个 `choices:[]` 的 usage 帧（token 计数与非流式一致填 0）。

### 11.5 realtime 直接 text-delta、思考回落正文与 SSE 保活（2026-12-17 续）

- **直接文本块流式**：realtime `llm-event` 除 `reasoning-delta` / `message_user` 工具参数外，还存在
  `text-start` → `text-delta` → `text-end` 的普通文本通道（实测 `particle/particle-1` 直接以 `text-delta`
  吐答案，未走 `message_user`；另有模型先发 text 块、再通过 `message_user` 重发同一答案）。`FinalTextTracker`
  现统一跟踪两条通道：
  - 未出现终态 `message_user` 时，`text-delta` 立即作为答案增量返回，早于公开 SSE 收尾；
  - `message_user` 的 `state` 为 `final` 或 `needs_you` 都视为终态并成为权威通道，按已发前缀对账，
    只补未见后缀；终态 `message_user` 之后的迟到 text 块被忽略，避免重复；
  - `progress` 与非 `message_user` 工具调用仍被忽略。
  实测：fresh 请求 41 个 `content` 分片、正文首字 5.17s / 总耗时 7.44s（此前公开 SSE 只在收尾给整段）；
  warm 请求 reasoning 10 个分片（首字 2.47s）、正文首字 3.03s / 总耗时 3.37s。
- **首帧指标修正**：realtime 仅在 `reasoning-delta` 非空或 tracker 产生答案增量时 `markFirstFrame`；
  public SSE 仅在 Accumulator 产生非空 delta 时标记；polling 仅在出现 `assistant` 事件时标记。此前的
  `first_frame` 会把 `turn-start` / `status` 当首帧（约 0.8s），掩盖真实正文延迟；修正后实测
  `first_frame` 与真实首个 reasoning/content 增量一致。
- **公开 SSE 心跳不续命看门狗**：`streamViaPublic` 对 `event: heartbeat` 帧不调用 `guard.Touch()`；
  `: keepalive` 注释本就被 `ReadSSE` 忽略。只有真实事件/内容才延后 `first_token_timeout`。
- **下游 SSE 注释保活**：`server.heartbeat_interval`（env `CAPY2API_HEARTBEAT_INTERVAL`，默认 10s，0/off 关闭）
  控制流式响应等待上游时的 `: keepalive\n\n` 注释，只在距上一个数据帧超过间隔时发送，带写锁与退出等待；
  注释无 `data:` 负载，OpenAI 客户端与网关自己的 `ReadSSE` 都会忽略。作用仅是防止中间代理/客户端空闲超时。
- **reasoning-only 回落正文（借鉴 workbuddy #135）**：`server.reasoning_as_content`（env
  `CAPY2API_REASONING_AS_CONTENT`，默认 true）开启时，若整轮既无正文也无工具调用、错误为 `errEmptyTurn`
  且已累计思考文本，则把思考文本作为正文下发（流式在 finish_reason 前补一帧 `delta.content`，非流式填
  `message.content`）；已有正文/工具调用、或 `tool_choice` 为 `required`/named 时不触发。

### 11.6 Anthropic Messages / OpenAI Responses 协议兼容层（2026-12-17 续，提交 `d71e08e`）

三种协议共用 `internal/server/protocol.go` 抽出的 `prepareChat`（提示词/模型校验、工具策略、模型权限、
会话选择）、`bindChatContext`（请求超时 + 会话上下文）、`runBlocking`（非流式聚合与错误分类）与
`runStreamChat`（SSE 头、心跳、reasoning-only 回落、流内错误、finish 原因），OpenAI Chat 的对外行为不变。

- **Anthropic Messages（`POST /v1/messages`）**：
  - 鉴权同时接受 `x-api-key`（Claude Code / Anthropic SDK 默认）与 `Authorization: Bearer`；
    错误统一为 Anthropic 信封 `{"type":"error","error":{"type":"...","message":"..."}}`，流内错误为
    `event: error` 且不再发 `message_stop`。
  - 请求转换：`system`（字符串或文本块数组）→ system 消息；user 文本块 → user 消息；
    assistant 的 `text`/`tool_use` → assistant 消息（tool_use 的 `input` 归一化为 JSON 参数字符串）；
    user 的 `tool_result` → `role=tool` 消息（`is_error` 加 `Error:` 前缀），同条消息中的文本留在 tool 之后；
    `thinking`/`redacted_thinking` 历史块忽略（Capy jam 已有线程记忆）。
  - 工具映射：`{name, description, input_schema}` → OpenAI function 定义；`tool_choice` 的
    `auto`→auto、`any`→required、`none`→none、`{type:tool,name}`→named；`disable_parallel_tool_use=true`
    → `parallel_tool_calls=false`。
  - 非流式响应：`content` 为块数组，依次为 `thinking`（有 reasoning 且未走回落时，`signature` 为思考
    文本的 base64，便于客户端原样回传）、`text`、每个工具调用一个 `tool_use`（`input` 为 JSON 对象）；
    `stop_reason` 为 `end_turn` 或 `tool_use`。
  - 流式响应：`message_start`；思考/正文/工具块按需 `content_block_start`，分别发
    `thinking_delta`（关闭前补 `signature_delta`）/`text_delta`/`input_json_delta`，每块
    `content_block_stop`；收尾 `message_delta`（`stop_reason`）+ `message_stop`。块 index 单调递增，
    思考块→文本块→工具块顺序关闭。`server.heartbeat_interval` 的空闲 `: keepalive` 注释对 Anthropic
    SSE 同样有效。
  - `POST /v1/messages/count_tokens`：本地估算（ASCII 约 4 字符/token，非 ASCII 约 1 字符/token），
    不访问上游、不计入请求日志。
- **OpenAI Responses（`POST /v1/responses`，另注册 `POST /responses` 兼容 baseURL 不带 `/v1` 的 SDK）**：
  - 请求转换：`instructions` → system 消息；`input` 为字符串时视为一条 user 消息，为数组时支持
    `message`（`input_text`/`output_text`/`text`/`input_image`）、`function_call`（连续调用合并进上一条
    assistant 的 `tool_calls`）、`function_call_output`（→ `role=tool`，支持字符串或内容块数组）；
    `reasoning` / `item_reference` 忽略。`tools` 支持扁平 `{type:"function",name,description,parameters}`
    与旧式嵌套 `function` 字段，非 function 内置工具忽略；`tool_choice` 支持 auto/none/required 与
    `{type:function,name}`。
  - 非流式响应：`{"id":"resp_...","object":"response","status":"completed","output":[...],"usage":...}`；
    `output` 依次包含 message（`output_text` 块）与 function_call（`call_id`/`name`/`arguments`）条目。
  - 流式响应：事件均带 `type` 与递增 `sequence_number`，且写 `event: <type>` 行：
    `response.created` → `response.in_progress`；文本按 `response.output_item.added`（message）→
    `response.content_part.added` → `response.output_text.delta` → `response.output_text.done` →
    `response.content_part.done` → `response.output_item.done`；工具调用按
    `response.output_item.added`（function_call）→ `response.function_call_arguments.delta/done` →
    `response.output_item.done`；收尾 `response.completed`。失败时发 `event: error` +
    `response.failed`（status=failed + error）。reasoning 仅用于 reason 回落与指标，不产生 Responses
    reasoning 条目。
  - 无状态限制：不支持 `previous_response_id` 服务端续聊；客户端须回传完整输入历史（或使用
    `X-Session-ID`/`prompt_cache_key` 等会话键复用暖会话）。
- **模型清单兼容**：`/v1/models` 每个条目补 `modalities: {"input":["text"]}` 与
  `supports_reasoning: true`（已有字段不覆盖）；新增 `GET /v1/models/{model...}`，支持含 `/` 的模型 id
  （如 `particle/particle-1`），隐藏或未知模型返回 404 `model_not_found`。
- **实测**：真实模型 e2e 覆盖 Anthropic
  非流式/流式/工具调用/工具结果续轮、Responses 非流式/流式/工具调用/工具结果续轮、OpenAI Chat 流式与
  工具回归、模型能力字段/单模型查询、count_tokens 与未鉴权错误信封。

### 11.7 多模态图片输入（2026-12-17 续，三协议已实测）

- **输入格式**：OpenAI Chat `content[].image_url`、Responses `input_image`（`image_url`）、Anthropic `image`
  块（base64 / url source）。`data:` URI 直接解码；公网 http(s) URL 由网关拉取（20s 超时，自定义 dialer
  拒绝 loopback/private/link-local/multicast，禁用代理防绕过）。限制：每轮最多 8 张、单图 20MB、总 40MB；
  畸形 base64/不支持 scheme/`file_id:` 返回 HTTP 400 `invalid_request`。纯图片无文本时用默认提示词。
- **上传链路**：`POST /api/v1/files` body `{"files":[{name,mediaType,sizeBytes}]}` → 返回 presign
  `targets`；网关对 `url` 直接 `PUT` 原始字节（精确 `Content-Type`/`Content-Length`，不带 Authorization）。
  结果按账号缓存在本次请求内，重试/恢复不重复上传。
- **App 端兼容坑**：桌面 `/app/.../jams` 与 `/message` 的 `files` 必须带
  `{fileId,name,mediaType,sizeBytes}` 全字段，只给 `fileId/name` 会 400；上传成功后已补齐。
- **会话语义**：图片摘要纳入 `promptKey` / `requestDigest`，避免同文不同图碰撞；纯图片轮次的
  `transcriptBlock` 记为 `[attached image]` / `[attached N images]`。
- **实测**：64×64 纯红 PNG data URI 经 OpenAI Chat（200，`Red`）、Anthropic（200，`Pink.`）、
  Responses（200，`Red.`）均能带图回答；畸形 base64 立即 400。模型元数据 `/v1/models` 仍可能标
  `modalities.input=["text"]`，实际图片能力在 Capy agent 层生效。
- **未支持**：非图片文件（PDF/音频/视频）、Responses/Chat 的 `file_id` 引用、内网 URL。