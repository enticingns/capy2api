#!/usr/bin/env bash
# capy2api 一键安装（Debian / Ubuntu）
#
# 做四件事：
#   1. 建系统用户 capy2api、目录、systemd 单元
#   2. 安装二进制（找不到就用 go 构建）
#   3. 写 config.json —— 推荐配置（见 docs/DEPLOY.md「推荐配置」）
#   4. 启动服务，打印 api_key 和后续步骤
#
# 用法（root）：
#   bash scripts/install.sh [--bin dist/capy2api-linux-amd64] [--dir /opt/capy2api]
#                           [--port 8791] [--allow-bash] [--no-start] [--unit PATH]
#
# 已存在 config.json 时不会覆盖（保留你已有的 api_key 和账号配置）。

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN=""
DIR="/opt/capy2api"
PORT="8791"
ALLOW_BASH="false"
NO_START="0"
UNIT="/etc/systemd/system/capy2api.service"

usage() {
  sed -n '2,15p' "$0"
  exit 0
}

while [ $# -gt 0 ]; do
  case "$1" in
    --bin) BIN="${2:-}"; shift 2 ;;
    --dir) DIR="${2:-}"; shift 2 ;;
    --port) PORT="${2:-}"; shift 2 ;;
    --allow-bash) ALLOW_BASH="true"; shift ;;
    --no-start) NO_START="1"; shift ;;
    --unit) UNIT="${2:-}"; shift 2 ;;
    -h|--help) usage ;;
    *) echo "未知参数: $1" >&2; exit 1 ;;
  esac
done

if [ "$(id -u)" -ne 0 ]; then
  echo "请用 root 运行（systemd 单元和 /opt 目录需要 root）" >&2
  exit 1
fi

# ---- 1. 二进制 ------------------------------------------------------------

if [ -z "$BIN" ]; then
  for cand in "$ROOT/dist/capy2api-linux-amd64" "$ROOT/dist/capy2api-linux" "$ROOT/capy2api"; do
    if [ -f "$cand" ]; then BIN="$cand"; break; fi
  done
fi

if [ -z "$BIN" ] || [ ! -f "$BIN" ]; then
  if command -v go >/dev/null 2>&1; then
    echo "==> 没找到二进制，用 go 构建 linux/amd64"
    (cd "$ROOT" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "-s -w" -o dist/capy2api-linux-amd64 ./cmd/server)
    BIN="$ROOT/dist/capy2api-linux-amd64"
  else
    echo "找不到二进制，也没有 go。先在本地构建 dist/capy2api-linux-amd64，或用 --bin 指定。" >&2
    exit 1
  fi
fi

# ---- 2. 用户与目录 --------------------------------------------------------

if ! id -u capy2api >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin capy2api
  echo "==> 创建系统用户 capy2api"
fi

mkdir -p "$DIR" "$DIR/auths" "$DIR/data/worktrees"
install -m 755 -o root -g root "$BIN" "$DIR/capy2api"
echo "==> 安装二进制到 $DIR/capy2api"

# ---- 3. config.json（推荐配置） ------------------------------------------

CONFIG="$DIR/config.json"
if [ -f "$CONFIG" ]; then
  echo "==> 已有 $CONFIG，保留不动"
else
  echo "==> 写 $CONFIG（推荐配置）"
  python3 - "$CONFIG" "$PORT" "$DIR" "$ALLOW_BASH" "$ROOT/config.example.json" <<'PY'
import json, os, secrets, sys

dst, port, d, allow_bash, example = sys.argv[1:6]

# Start from config.example.json when the script runs from the repo; otherwise
# build the same defaults here so the script works standalone.
if example and os.path.isfile(example):
    c = json.load(open(example, encoding='utf-8'))
else:
    c = {
        'server': {'read_timeout': '300s'},
        'clerk': {
            'frontend_api': 'https://clerk.capy.ai',
            'publishable_key': 'pk_live_Y2xlcmsuY2FweS5haSQ',
            'origin': 'capy://app',
        },
        'api': {
            'base': 'https://api.capy.ai',
            'prefix': '/app',
            'user_agent': ('Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 '
                           '(KHTML, like Gecko) Capy/0.10.0 Chrome/156.0.8078.80 '
                           'Electron/45.2.3 Safari/537.36'),
            'client_id': '',
            'client_surface': 'desktop',
            'client_features': 'message-edit,visual,ads-models',
            'timezone': 'Asia/Shanghai',
        },
        'pool': {'strategy': 'weighted_random', 'max_in_flight': 2,
                 'session_sticky': True, 'sticky_ttl': '30m'},
        'upstream': {
            'timeout': '300s', 'header_timeout': '30s',
            'default_model': 'deepseek/deepseek-v4.1-flash-ads',
            'default_delivery': 'queue', 'max_rotate': 3,
            'poll_interval': '1200ms', 'turn_timeout': '10m',
            'request_timeout': '180s', 'plain_text_directive': True,
        },
        'models': {'ads_only': True, 'allow': [], 'hidden': [], 'allow_unknown': False},
        'log': {'archive': False, 'retention_days': 7, 'max_mb': 64},
    }

c['listen'] = ':' + port
c['api_key'] = secrets.token_hex(24)          # 48 位十六进制
c['auth_dir'] = d + '/auths'
c['data_dir'] = d + '/data'

# 推荐：只反代免费模型
c.setdefault('models', {})['ads_only'] = True
c['models']['allow_unknown'] = False

# 推荐：180s 请求超时（比上游 10m 短，卡住时调用方能收到原因）
c.setdefault('upstream', {})['request_timeout'] = '180s'
c['upstream']['poll_interval'] = '1200ms'

# 推荐：打开请求归档（只写元数据，不写提示词）
c.setdefault('log', {})['archive'] = True

# 推荐：网关自己当 Capy 设备（不需要桌面端）
dt = c.setdefault('device_tunnel', {})
dt['enabled'] = True
dt['allow_bash'] = (allow_bash == 'true')
dt['worktree_base'] = d + '/data/worktrees'
dt['randomize_name'] = True

# 渠道默认关闭，填好凭据再打开
c.setdefault('channels', {
    'telegram': {'enabled': False, 'token': '', 'allow': [], 'model': ''},
    'feishu': {
        'enabled': False, 'app_id': '', 'app_secret': '',
        'verification_token': '', 'encrypt_key': '', 'allow': [], 'model': '',
    },
})

json.dump(c, open(dst, 'w', encoding='utf-8'), ensure_ascii=False, indent=2)
print('api_key: ' + c['api_key'])
PY
  chmod 600 "$CONFIG"
  chown capy2api:capy2api "$CONFIG"
fi

# ---- 4. systemd 单元 ------------------------------------------------------

cat > "$UNIT" <<EOF
[Unit]
Description=capy2api — OpenAI-compatible gateway fronting Capy free models
Documentation=file://$DIR/config.json
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=capy2api
Group=capy2api
WorkingDirectory=$DIR
ExecStart=$DIR/capy2api -config $DIR/config.json
Restart=on-failure
RestartSec=5s
LimitNOFILE=65536

# The gateway holds Capy account credentials (client JWTs) in $DIR/auths,
# so keep it unprivileged and unable to touch the rest of the filesystem.
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
ProtectSystem=strict
ProtectHome=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
ProtectProc=invisible
ProcSubset=pid
RestrictSUIDSGID=true
RestrictRealtime=true
RestrictNamespaces=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
LockPersonality=true
MemoryDenyWriteExecute=true
SystemCallArchitectures=native
# Only the state the panel manages may be written: accounts, the config it
# edits, and its data directory. The binary itself stays read-only.
ReadWritePaths=$DIR/data $DIR/auths $DIR/config.json
ReadOnlyPaths=$DIR/capy2api

StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

chown -R capy2api:capy2api "$DIR/auths" "$DIR/data"
chmod 700 "$DIR/auths"
chmod 750 "$DIR/data"
echo "==> 写入 $UNIT"

systemctl daemon-reload

if [ "$NO_START" = "1" ]; then
  echo "==> --no-start：跳过启动。启动：systemctl start capy2api"
  exit 0
fi

systemctl enable capy2api >/dev/null 2>&1 || true
systemctl restart capy2api
sleep 2

if ! systemctl is-active --quiet capy2api; then
  echo "启动失败，看日志：" >&2
  journalctl -u capy2api -n 30 --no-pager >&2
  exit 1
fi

API_KEY="$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["api_key"])' "$CONFIG")"

cat <<EOF

==> 安装完成

  监听      : :$PORT
  配置      : $CONFIG
  面板      : http://<本机地址>:$PORT/panel/
  api_key   : $API_KEY

接下来：

  1. 加账号
     · 面板「本机导入」（网关和 Capy 桌面在同一台 Windows 时）
     · 或把别的机器导出的 auths/capy-*.json 放进 $DIR/auths/
       （capy2api-import.exe -profile "%APPDATA%\\Capy" -auths .\\auths）

  2. 绑定设备（device_tunnel 已开）
     · 面板 → 账号行 → 「绑定设备」
     · 几秒后日志出现 device tunnel: online as ...

  3. 渠道（可选）
     · 编辑 $CONFIG 的 channels 段，或面板 /panel/api/config
     · 飞书回调地址：https://<你的域名>/channels/feishu/event
     · 改完重启：systemctl restart capy2api

  4. 调用
     curl http://127.0.0.1:$PORT/v1/chat/completions \\
       -H "Authorization: Bearer $API_KEY" \\
       -H "Content-Type: application/json" \\
       -d '{"model":"deepseek/deepseek-v4.1-flash-ads","messages":[{"role":"user","content":"你好"}]}'

  常用：
     systemctl status capy2api
     journalctl -u capy2api -f
     systemctl restart capy2api
EOF
