#!/usr/bin/env bash
# webssh one-click installer
#   curl -fsSL https://raw.githubusercontent.com/kof99zip/webssh/main/install.sh | bash
# Env knobs (all optional):
#   WEBSSH_BIND=127.0.0.1  WEBSSH_PORT=10000  WEBSSH_DATA=/var/lib/webssh
#   WEBSSH_VERSION=1.5.1   WEBSSH_REPO=kof99zip/webssh   PREFIX=/usr/local/bin
set -euo pipefail

REPO="${WEBSSH_REPO:-kof99zip/webssh}"
BIN_DIR="${PREFIX:-/usr/local/bin}"
DATA_DIR="${WEBSSH_DATA:-/var/lib/webssh}"
BIND="${WEBSSH_BIND:-127.0.0.1}"
PORT="${WEBSSH_PORT:-10000}"
UNIT_DIR="${WEBSSH_UNIT_DIR:-/etc/systemd/system}"
ENV_FILE="${WEBSSH_ENV_FILE:-/etc/default/webssh}"
SERVICE="$UNIT_DIR/webssh.service"

say() { printf '\033[1;36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[1;31m!!\033[0m %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || die "请用 root 运行（或 sudo bash install.sh）"
mkdir -p "$BIN_DIR" "$UNIT_DIR"

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
[ "$OS" = linux ] || die "只支持 Linux，当前 $OS"
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  armv7l|armv7) ARCH=armv7 ;;
  armv6l|armv6) ARCH=armv6 ;;
  i686|i386|x86) ARCH=386 ;;
  *) die "不支持的架构: $(uname -m)" ;;
esac

TMP=$(mktemp -d); trap 'rm -rf "$TMP"' EXIT

resolve_version() {
  [ -n "${WEBSSH_VERSION:-}" ] && { echo "$WEBSSH_VERSION"; return; }
  local v
  v=$(curl -fsSL --max-time 10 "https://api.github.com/repos/$REPO/releases/latest" 2>/dev/null \
        | sed -n 's/.*"tag_name": *"v\{0,1\}\([^"]*\)".*/\1/p' | head -1 || true)
  [ -n "$v" ] && echo "$v" || echo "main"
}

install_binary() {
  if [ -n "${WEBSSH_LOCAL_DIR:-}" ]; then
    if [ -f "$WEBSSH_LOCAL_DIR/go.mod" ]; then
      say "离线安装：从本地源码目录 $WEBSSH_LOCAL_DIR 编译"
      command -v go >/dev/null 2>&1 || die "本机没有 Go；离线安装需要 Go 1.23+"
      ( cd "$WEBSSH_LOCAL_DIR" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$TMP/webssh" . ) || die "编译失败"
      install -m 0755 "$TMP/webssh" "$BIN_DIR/webssh"
      return
    fi
    local pre="$WEBSSH_LOCAL_DIR/webssh-linux-$ARCH"
    [ -f "$pre" ] || die "离线目录既没有 go.mod，也没有 $pre"
    say "离线安装：直接用本地预编译包 $pre"
    install -m 0755 "$pre" "$BIN_DIR/webssh"
    return
  fi

  local ver; ver=$(resolve_version)
  local url="https://github.com/$REPO/releases/download/v$ver/webssh-linux-$ARCH"
  say "尝试下载预编译二进制 v$ver ($ARCH)"
  if curl -fsSL --max-time 60 -o "$TMP/webssh" "$url" 2>/dev/null && [ -s "$TMP/webssh" ]; then
    chmod +x "$TMP/webssh"
  elif curl -fsSL --max-time 60 -o "$TMP/webssh" \
        "https://raw.githubusercontent.com/$REPO/main/webssh-linux-$ARCH" 2>/dev/null && [ -s "$TMP/webssh" ]; then
    say "release 没有产物，改用仓库内预编译包 webssh-linux-$ARCH"
    chmod +x "$TMP/webssh"
  else
    say "没有可用二进制，改为源码编译"
    command -v go >/dev/null 2>&1 || die "本机没有 Go 也没有预编译包；请安装 Go 1.23+ 后重试"
    local src
    if [ "$ver" = main ]; then
      src="https://github.com/$REPO/archive/refs/heads/main.tar.gz"
    else
      src="https://github.com/$REPO/archive/refs/tags/v$ver.tar.gz"
      curl -fsI --max-time 20 "$src" >/dev/null 2>&1 || src="https://github.com/$REPO/archive/refs/heads/$ver.tar.gz"
    fi
    curl -fsSL --max-time 120 -o "$TMP/src.tar.gz" "$src" || die "源码下载失败: $src"
    mkdir -p "$TMP/src" && tar -xzf "$TMP/src.tar.gz" -C "$TMP/src" --strip-components=1
    ( cd "$TMP/src" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$TMP/webssh" . ) || die "编译失败"
  fi
  install -m 0755 "$TMP/webssh" "$BIN_DIR/webssh"
}

install_binary
mkdir -p "$DATA_DIR" && chmod 700 "$DATA_DIR"

say "首次初始化数据目录（生成 master.key 与 admin 账号）"
"$BIN_DIR/webssh" -bind "$BIND" -port "$PORT" -data "$DATA_DIR" >"$TMP/first.log" 2>&1 &
FIRST=$!
for _ in $(seq 1 40); do
  grep -q "listening on" "$TMP/first.log" 2>/dev/null && break
  kill -0 $FIRST 2>/dev/null || break
  sleep 0.1
done
kill $FIRST 2>/dev/null || true; wait $FIRST 2>/dev/null || true
grep -q "listening on" "$TMP/first.log" || { cat "$TMP/first.log"; die "初始化失败"; }

if [ ! -f "$ENV_FILE" ]; then
  mkdir -p "$(dirname "$ENV_FILE")"
  {
    cat <<EOF
# webssh 运行参数（改完 systemctl restart webssh）
WEBSSH_BIND=$BIND
WEBSSH_PORT=$PORT
WEBSSH_DATA=$DATA_DIR
EOF
    if [ -n "${WEBSSH_WEB_DIR:-}" ]; then
      echo "WEBSSH_WEB_DIR=$WEBSSH_WEB_DIR"
    else
      echo "#WEBSSH_WEB_DIR=   # 设置后前端从该目录直读：改 JS 刷新浏览器即生效，免编译免重启"
    fi
  } >"$ENV_FILE"
  chmod 600 "$ENV_FILE"
fi

cat >"$SERVICE" <<END
[Unit]
Description=WebSSH panel
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
EnvironmentFile=$ENV_FILE
ExecStart=$BIN_DIR/webssh
Restart=always
RestartSec=2
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
END
chmod 644 "$SERVICE"

if [ -z "${WEBSSH_SKIP_SYSTEMCTL:-}" ]; then
  systemctl daemon-reload
  systemctl enable webssh >/dev/null 2>&1 || true
  systemctl restart webssh
  sleep 0.8
  systemctl is-active --quiet webssh || { journalctl -u webssh -n 30 --no-pager; die "服务启动失败"; }
else
  say "跳过 systemctl（WEBSSH_SKIP_SYSTEMCTL 已设置），手工启动："
  echo "    WEBSSH_BIND=$BIND WEBSSH_PORT=$PORT WEBSSH_DATA=$DATA_DIR $BIN_DIR/webssh"
fi

IP=$BIND
[ "$IP" = 0.0.0.0 ] && IP="<本机IP>"
cat <<EOF

$(printf '\033[1;32m✓ 部署完成\033[0m')
  面板地址 : http://$IP:$PORT
  默认账号 : admin / admin   （登录后立刻改密码）
  数据目录 : $DATA_DIR     （master.key 必须备份，丢了已存密码全部无法解密）
  配置文件 : $ENV_FILE
  服务管理 : systemctl {status|restart|stop} webssh
  外部访问 : 默认只监听 127.0.0.1，用隧道进入
             ssh -N -L $PORT:127.0.0.1:$PORT user@你的服务器
             然后本地浏览器打开 http://127.0.0.1:$PORT
  改端口   : 编辑 $ENV_FILE 里的 WEBSSH_PORT，然后
             systemctl restart webssh
             （改完记得同步隧道 -L 的端口）

EOF
