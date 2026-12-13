#!/usr/bin/env bash
# 把 magnet: 链接的默认处理器换成本仓库的包装 App：
# 点击磁链不再拉活 qBittorrent 窗口，而是后台转投 qbhive 的 /api/torrents/add。
#
# 用法：
#   scripts/magnet-handler/install.sh               # 构建 + 安装 + 设为默认处理器
#   scripts/magnet-handler/install.sh --dry-run     # 只构建并校验，不改系统默认
#   scripts/magnet-handler/uninstall.sh             # 卸载并把默认处理器交回 qBittorrent
#
# 可覆盖的环境变量：
#   QBHIVE_CONFIG              config.json 路径（默认优先生产路径，其次仓库根目录）
#   QBHIVE_TOKEN               启用了 QBHIVE_TOKEN 认证时必填，会写进 App
#   QBHIVE_MAGNET_APP_DIR      App 安装目录（默认 ~/Applications）
#   QBHIVE_MAGNET_FALLBACK     回退目标的 bundle id（默认 org.qbittorrent.qBittorrent，留空则只提示不下载）
#
# 依赖：Xcode Command Line Tools（swiftc / codesign）。App 必须落在 LaunchServices
# 索引的目录（~/Applications、/Applications），放 /tmp 会导致系统报「无法打开该 URL」。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"

BUNDLE_ID="com.felix2yu.qbhive.magnet"
APP_NAME="QBHiveMagnet.app"
APP_DIR="${QBHIVE_MAGNET_APP_DIR:-$HOME/Applications}"
APP="$APP_DIR/$APP_NAME"
FALLBACK_BUNDLE="${QBHIVE_MAGNET_FALLBACK-org.qbittorrent.qBittorrent}"
DRY_RUN=0
[ "${1:-}" = "--dry-run" ] && DRY_RUN=1

LSREGISTER="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

say() { printf '  %s\n' "$*"; }
fail() { printf '错误：%s\n' "$*" >&2; exit 1; }

command -v swiftc >/dev/null 2>&1 || fail "缺少 swiftc，请先安装 Xcode Command Line Tools（xcode-select --install）"

# 配置路径：优先 QBHIVE_CONFIG，其次生产路径，最后仓库根目录（开发环境）
CONFIG="${QBHIVE_CONFIG:-}"
if [ -z "$CONFIG" ]; then
  if [ -f "$HOME/Library/Application Support/qbhive/config.json" ]; then
    CONFIG="$HOME/Library/Application Support/qbhive/config.json"
  else
    CONFIG="$REPO_ROOT/config.json"
  fi
fi
[ -f "$CONFIG" ] || fail "找不到 config.json：$CONFIG"
LISTEN="$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["server"]["listen"])' "$CONFIG")" \
  || fail "解析 $CONFIG 的 server.listen 失败"

printf '构建 %s\n' "$APP_NAME"
say "源码：$SCRIPT_DIR/main.swift"
say "配置：${CONFIG}（server.listen = ${LISTEN}）"
say "回退：${FALLBACK_BUNDLE:-不设置（qbhive 不可达时只提示）}"

BUILD="$(mktemp -d)"
trap 'rm -rf "$BUILD"' EXIT
BUNDLE="$BUILD/$APP_NAME"
mkdir -p "$BUNDLE/Contents/MacOS" "$BUNDLE/Contents/Resources"

swiftc -O -module-name QBHiveMagnet "$SCRIPT_DIR/main.swift" -o "$BUNDLE/Contents/MacOS/QBHiveMagnet" \
  || fail "Swift 编译失败"

# 图标：复用仓库里的 PWA 图标，缺 sips 就跳过（纯装饰）
if command -v sips >/dev/null 2>&1 && [ -f "$REPO_ROOT/web/static/icon-512.png" ]; then
  ICONSET="$BUILD/AppIcon.iconset"
  mkdir -p "$ICONSET"
  for size in 16 32 64 128 256 512; do
    sips -z "$size" "$size" "$REPO_ROOT/web/static/icon-512.png" \
      --out "$ICONSET/icon_${size}x${size}.png" >/dev/null 2>&1 || true
    sips -z "$((size * 2))" "$((size * 2))" "$REPO_ROOT/web/static/icon-512.png" \
      --out "$ICONSET/icon_${size}x${size}@2x.png" >/dev/null 2>&1 || true
  done
  iconutil -c icns "$ICONSET" -o "$BUNDLE/Contents/Resources/AppIcon.icns" >/dev/null 2>&1 || true
fi
[ -f "$BUNDLE/Contents/Resources/AppIcon.icns" ] && ICON_KEY="<key>CFBundleIconFile</key><string>AppIcon</string>" || ICON_KEY=""

cat > "$BUNDLE/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleExecutable</key><string>QBHiveMagnet</string>
  <key>CFBundleIdentifier</key><string>$BUNDLE_ID</string>
  <key>CFBundleName</key><string>QBHive 磁链</string>
  <key>CFBundleDisplayName</key><string>QBHive 磁链</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleShortVersionString</key><string>1.0</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>LSMinimumSystemVersion</key><string>12.0</string>
  <key>LSUIElement</key><true/>
  $ICON_KEY
  <key>CFBundleURLTypes</key>
  <array>
    <dict>
      <key>CFBundleURLName</key><string>BitTorrent Magnet URL</string>
      <key>CFBundleURLSchemes</key><array><string>magnet</string></array>
    </dict>
  </array>
  <key>QBHiveConfigPath</key><string>$CONFIG</string>
  <key>QBHiveToken</key><string>${QBHIVE_TOKEN:-}</string>
  <key>QBHiveFallbackBundleID</key><string>$FALLBACK_BUNDLE</string>
</dict>
</plist>
PLIST

plutil -lint "$BUNDLE/Contents/Info.plist" >/dev/null || fail "Info.plist 格式非法"
codesign --force --sign - "$BUNDLE" >/dev/null 2>&1 || fail "ad-hoc 签名失败"

if [ "$DRY_RUN" -eq 1 ]; then
  say "dry-run：已构建 ${BUNDLE}，未改动系统默认处理器"
  exit 0
fi

mkdir -p "$APP_DIR"
# 只清自己的 App 目录，路径不含目标名时直接退出，避免误删
case "$APP" in
  */QBHiveMagnet.app) ;;
  *) fail "App 路径异常：$APP" ;;
esac
rm -rf "$APP"
cp -R "$BUNDLE" "$APP"
"$LSREGISTER" -f "$APP"
say "已安装：$APP"

# 设置默认处理器：NSWorkspace 的官方接口（macOS 12+）。
# 实测 duti 对 URL scheme 会报 -50，故不经它。
SETDEF="$BUILD/setdef.swift"
cat > "$SETDEF" <<'SWIFT'
import AppKit
let path = CommandLine.arguments[1]
do {
  try NSWorkspace.shared.setDefaultApplication(at: URL(fileURLWithPath: path), toOpenURLsWithScheme: "magnet")
  print("ok")
} catch {
  print("fail:\(error.localizedDescription)")
  exit(2)
}
SWIFT
RESULT="$(swift "$SETDEF" "$APP" 2>/dev/null | tail -1)"
[ "$RESULT" = "ok" ] || fail "设置默认处理器失败：$RESULT"

printf '\n完成。当前 magnet: 默认处理器：\n'
swift - <<'SWIFT' 2>/dev/null | tail -1
import AppKit
if let url = URL(string: "magnet:?xt=urn:btih:0"),
   let app = NSWorkspace.shared.urlForApplication(toOpen: url) {
  print("  " + app.path)
} else {
  print("  （未识别，可在「系统设置 → 桌面与程序坞」或 duti 里手动指定）")
}
SWIFT

cat <<EOF

验证：
  open "magnet:?xt=urn:btih:<40 位 hash>&dn=test"   # 点击后 qB 窗口不应跳到前台
  tail -n 5 "$HOME/Library/Application Support/qbhive/magnet.log"

恢复：scripts/magnet-handler/uninstall.sh
EOF
