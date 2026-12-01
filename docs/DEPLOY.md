# 部署

目标机：一台 Debian 13（trixie）x86_64 小机器，2 核 / 1GB 内存即可
（实测 962MB 内存下稳定运行，常驻约 20MB）。

## 目录布局

```
/opt/capy2api/
  capy2api                # 主程序（linux/amd64，静态链接）
  capy2api-verify         # 预检工具：验证账号与读路径
  config.json             # 600，含 api_key
  auths/                  # 700，含账号 client JWT
    capy-<uid>.json       # 600
  data/                   # 750，可写
/etc/systemd/system/capy2api.service
```

## 服务

以专用系统用户 `capy2api` 运行（非 root），并启用 systemd 沙箱：

| 项 | 值 |
|---|---|
| 用户 | `capy2api`（`--system --no-create-home --shell /usr/sbin/nologin`） |
| 监听 | `*:8791` |
| 自启 | `systemctl enable capy2api` 已开启 |
| 崩溃重启 | `Restart=on-failure`，`RestartSec=5s` |
| 文件系统 | `ProtectSystem=strict`；只有 `data/`、`auths/`、`config.json` 可写，二进制只读 |

> `auths/` **必须**可写：面板要增删账号、启停、补齐 `device_id` 和 `api_key`。
> 早期版本把它设成只读，结果面板每次保存都报 `read-only file system`
> ——加号、测试回填、启用禁用全部失效。
| 其他 | `NoNewPrivileges` / `PrivateTmp` / `PrivateDevices` / `ProtectHome` / `MemoryDenyWriteExecute` / `RestrictNamespaces` / `LockPersonality` |

## 常用命令

```bash
systemctl status capy2api
journalctl -u capy2api -f          # 看日志
systemctl restart capy2api         # 重启
curl -s http://127.0.0.1:8791/healthz
```

## 升级

```bash
# 本地交叉编译
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-s -w" -o dist/capy2api-linux-amd64 ./cmd/server

# 传到 .new，再原子替换
pscp dist/capy2api-linux-amd64 root@YOUR_HOST:/opt/capy2api/capy2api.new
ssh root@YOUR_HOST '
  cd /opt/capy2api &&
  systemctl stop capy2api &&
  mv -f capy2api.new capy2api && chmod +x capy2api && chown root:root capy2api &&
  systemctl start capy2api && systemctl is-active capy2api'
```

注意 `config.json` 与 `auths/` 属于 `capy2api` 用户、权限 600/700，
替换二进制后保持 `root:root` + `755` 即可（只读挂载，服务不需要写它）。

## 配置要点

`config.json` 里两个字段决定这个网关的定位：

```jsonc
"models": {
  "ads_only": true,      // 只服务 Capy 的免费模型（自动发现）
  "allow": [],           // 非空则手动指定，覆盖自动发现
  "allow_unknown": false // false = 付费模型一律 403
}
```

免费模型集合是**按账号动态发现**的（见 `docs/PROTOCOL.md` 第 4 节），
所以换账号或换地区后无需改配置，重启即可重新发现。

时长字段支持人类可读字符串（`"300s"` / `"1500ms"`），也接受纳秒整数。

## 套域名与 TLS

网关只监听 HTTP。想在域名上跑 HTTPS 就前面放一层反向代理，Caddy 最省事：

```
api.example.com {
	reverse_proxy 127.0.0.1:8791
}
```

```bash
caddy validate --config /etc/caddy/Caddyfile --adapter caddyfile
systemctl reload caddy
```

Caddy 会自己申请 Let's Encrypt 证书并续期，日志里看到
`certificate obtained successfully` 即可。

三点注意：

1. **改共享的 Caddyfile 前先备份**。如果这台机器还服务别的站点，
   一个语法错误会让所有站点一起下线：
   `cp -a /etc/caddy/Caddyfile /etc/caddy/Caddyfile.bak.$(date +%Y%m%d-%H%M%S)`
2. 证书签发需要 80 端口能被外部访问到（HTTP-01）。走 Cloudflare 代理时
   一般也能通过，但要确认 Cloudflare 没有拦截 `/.well-known/acme-challenge/`。
3. **Cloudflare 的 Bot Fight Mode 会拦截部分客户端**。实测（Cloudflare 代理 +
   默认安全设置）：

   | 客户端 | 结果 |
   |---|---|
   | Python `urllib` 默认 UA | ❌ 403 `error code: 1010` |
   | `OpenAI/Python 1.30.0` | ✅ 200 |
   | `Go-http-client/1.1` | ✅ 200 |
   | `curl/8.5.0` | ✅ 200 |
   | `node-fetch` | ✅ 200 |
   | 浏览器 UA | ✅ 200 |

   主流 SDK 都能过，只有裸 `urllib` 不带 UA 时会被判成机器人。自己写脚本测试时
   记得带 `User-Agent`，否则会误以为是网关的问题。

无论是否套域名，**唯一的访问控制就是 `config.json` 里的 `api_key`**。暴露到公网前
先确认它足够强（默认生成的就是 48 位十六进制随机串）。


## 换账号

```bash
# 在装有 Capy 的 Windows 机器上导出
capy2api-import.exe -profile "%APPDATA%\Capy" -auths .\auths

# 传到服务器（client JWT 是明文凭证，走 SSH 加密通道）
pscp auths/capy-*.json root@YOUR_HOST:/opt/capy2api/auths/
ssh root@YOUR_HOST 'chown capy2api:capy2api /opt/capy2api/auths/*.json &&
                    chmod 600 /opt/capy2api/auths/*.json &&
                    systemctl restart capy2api'
```

## 安全提醒

- `auths/*.json` 里的 `client_jwt` 是**明文长期凭证**，等同于账号钥匙。
  不要提交到任何仓库，不要贴进聊天记录。
- 8791 端口对公网开放，唯一的访问控制是 `config.json` 里的 `api_key`。
  如需收紧，可用云安全组限制来源 IP，或在前面加一层反代。
- mitmproxy 抓包用的 CA 若还留在 Windows 的 `CurrentUser\Root` 里，
  用 `capture/remove-ca.ps1` 移除——那是中间人能力，不该长期保留。
