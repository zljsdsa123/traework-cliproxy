#!/usr/bin/env bash
# install.sh — 编译 traework 插件并安装到本地 CPA（CLIProxyAPI）host。
#
# 用法: ./install.sh
# 可覆盖: CLIPROXY_PLUGIN_DIR / CLIPROXY_CONF / PLUGIN_ARCH
set -euo pipefail

PLUGIN_SRC="$(cd "$(dirname "$0")" && pwd)"
PLUGIN_DIR="${CLIPROXY_PLUGIN_DIR:-$HOME/.cli-proxy-api/plugins}"
CONF="${CLIPROXY_CONF:-/opt/homebrew/etc/cliproxyapi.conf}"
PLUGIN_ID="traework"
# 编译架构需与 CPA 实例一致(arm64 / amd64);CGO 必须开启才能产出 c-shared 库
PLUGIN_ARCH="${PLUGIN_ARCH:-$(uname -m)}"
EXT="dylib"

echo "==> Build $PLUGIN_ID (arch=$PLUGIN_ARCH)"
mkdir -p "$PLUGIN_DIR"
(
  cd "$PLUGIN_SRC"
  CGO_ENABLED=1 GOARCH="$PLUGIN_ARCH" \
    go build -buildmode=c-shared -o "$PLUGIN_DIR/${PLUGIN_ID}.${EXT}" .
  rm -f "$PLUGIN_DIR/${PLUGIN_ID}.h"
)
ls -la "$PLUGIN_DIR/${PLUGIN_ID}.${EXT}"

echo "==> Update $CONF"
python3 - "$CONF" <<'PY'
from pathlib import Path
import re
import sys

path = Path(sys.argv[1])
text = path.read_text()
block = """  configs:
    traework:
      enabled: true
      priority: 100
"""
if re.search(r"(?m)^\s*traework:\s*$", text):
    print("config already contains traework; leave as-is")
elif re.search(r"(?m)^  configs:\s*\{\}\s*$", text):
    text2, n = re.subn(r"(?m)^  configs:\s*\{\}\s*$", block.rstrip("\n"), text, count=1)
    if n != 1:
        raise SystemExit("failed to replace configs: {}")
    path.write_text(text2)
    print("replaced empty configs: {}")
elif re.search(r"(?m)^  configs:\s*$", text):
    text2 = re.sub(
        r"(?m)^(  configs:\s*\n)",
        r"\1    traework:\n      enabled: true\n      priority: 100\n",
        text,
        count=1,
    )
    if text2 == text:
        raise SystemExit("failed to insert under configs:")
    path.write_text(text2)
    print("inserted under configs:")
else:
    raise SystemExit("could not find plugins.configs in config; edit manually")
PY

if command -v brew >/dev/null 2>&1; then
  echo "==> Restart cliproxyapi"
  brew services restart cliproxyapi
else
  echo "brew not found; restart cliproxyapi manually"
fi

echo "==> Done"
echo "插件已安装到 $PLUGIN_DIR/${PLUGIN_ID}.${EXT}"
echo "到 CPA 面板登入（OAuth 登录页会列出支持 OAuth 的插件）:"
echo "Open: http://127.0.0.1:8317/management.html   →  左侧菜单「OAuth 登录」→ 找到 ${PLUGIN_ID} 卡片"
echo "登录完成后，认证文件落在 CPA 的 auth 目录（默认 ~/.cli-proxy-api/auths/trae-{uid}.json）"
