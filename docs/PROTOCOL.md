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
`strategy=email_code&code=<6位>`；gateway 里两条路都实现了，但验证码那条只做了
单元测试，没有真机跑过。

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

## 8. 尚未验证

- **工具调用透传**：OpenAI 的 `tools` / `tool_calls` 与 Capy 的 agent 工具
  不是一回事，网关目前忽略客户端的 `tools` 参数。
- **多模态输入**：`POST /api/v1/files` 会返回 presign `targets`，逐个 `PUT` 上传后
  把 `fileId` 放进消息的 `files`。流程在文档里很清楚（§9），但没实测过。
- **增量粒度**：**免费模型没有 token 级流式**，实测确认（§9.3）。一次
  `assistant` 帧给整段文本。这不是网关的限制，是上游 agent 的行为。
- **`reasoningMode`**：`low` / `medium` / `high` / `max` 按模型不同，
  可选值全集未逐一验证。
- **多组织切换**：当前账号只有一个 org。
- **其他账号的免费集合**：免费模型集合是按账号/地区下发的，
  换账号后需要重新发现，未验证跨账号差异。
- **`POST /api/v1/threads`**：需要 project，当前 org 没有 project，未能打通（§9.4）。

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
| `worktree_list` | — | 返回空列表 |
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