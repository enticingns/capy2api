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
- 多账号轮转：加权随机 / 轮询 / 顺序耗尽，带冷却、熔断、连败降权
- 会话粘性：同一对话复用同一个 Capy thread
- **只反代免费模型**：付费模型一律 403，不会打到上游

## 快速开始

### 1. 从本机 Capy 导入账号

```powershell
# 需要已登录的 Capy 桌面端
go build -o capy2api-import.exe ./cmd/import
.\capy2api-import.exe -profile "$env:APPDATA\Capy" -auths .\auths
```

导入工具用 DPAPI + AES-256-GCM 解开 Capy 的 safeStorage 凭证，
取出长期 client JWT 写入 `auths/`。**这个目录就是账号钥匙，别提交、别外传。**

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

## 文档

- [`docs/PROTOCOL.md`](docs/PROTOCOL.md) —— 逆向出的完整协议：
  两级 token 与 `azp` 陷阱、`/app` 路径前缀、头族、事件结构、
  `message_user` 工具、免费模型双源判定、三个模型的差异与去重
- [`docs/DEPLOY.md`](docs/DEPLOY.md) —— 部署与运维、systemd 沙箱、升级、换账号
- [`capture/README.md`](capture/README.md) —— 抓包套件使用说明

## 目录

```
cmd/
  server/      主程序
  import/      从 Capy 桌面端导入账号（Windows）
  verify/      协议预检 / 只读自检
internal/
  capyauth/    Clerk client JWT → session JWT
  upstream/    Capy 业务 API 客户端、事件解析、模型判定
  pool/        多账号池
  server/      OpenAI 兼容面
  store/       账号持久化
  config/      配置（含可读时长类型）
capture/       mitmproxy 抓包套件
scripts/       privacy_scan.py
docs/          协议与部署文档
```

## 已知限制

- **不是 token 级流式**：Capy 事件按消息推送，流式粒度是一次 `message_user`。
- **工具调用未透传**：客户端传的 `tools` 会被忽略；Capy 的 agent 工具体系与之不同。
- **多模态未验证**：`files` 的 presign 上传流程未打通。
- **run 在你自己机器上执行**：thread 绑定 `deviceId`，agent 会在你登录 Capy 的那台机器上跑。

## 隐私防护

提交前必须跑：

```bash
python scripts/privacy_scan.py            # 已跟踪 + 已暂存
python scripts/privacy_scan.py --all      # 整个工作树
python scripts/privacy_scan.py --msg "提交信息"
python scripts/scan_history.py            # 全部历史 blob（改文件不抹历史）
```

命中即停：修掉、重扫、再提交。CI 里跑 `privacy_scan.py`（`.github/workflows/privacy-scan.yml`）。

`scan_history.py` 是单独的一道：**修掉当前文件不会让旧提交里的内容消失**，
按 SHA 仍可取到。所以把仓库改成公开之前，必须扫一遍全部历史。

两个脚本都只报 `文件:行号 [规则名]`，**从不打印命中的值**——
扫描脚本本身是公开的，它不能成为泄露源。扫到 0 个文件时它们会报错退出
（退出码 2），而不是报告 "OK"：静默空扫是最危险的失败方式，它给的是虚假保证。

`.gitignore` 挡住的目录：`auths/`（账号 client JWT）、`config.json`（api_key）、
`_test/`、`dist/`、`capture/out/`（抓包原始数据）、`data/`。
