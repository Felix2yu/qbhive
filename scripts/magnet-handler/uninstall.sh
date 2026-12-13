#!/usr/bin/env bash
# 卸载 QBHive 磁链接管：把 magnet: 的默认处理器交回 qBittorrent 并删除包装 App。
# 用法：scripts/magnet-handler/uninstall.sh
set -euo pipefail

BUNDLE_ID="com.felix2yu.qbhive.magnet"
APP="${QBHIVE_MAGNET_APP_DIR:-$HOME/Applications}/QBHiveMagnet.app"
LSREGISTER="/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"

say() { printf '  %s\n' "$*"; }

# 找 qBittorrent：优先常见安装位置，其次用 LaunchServices 按 bundle id 查
QB_APP=""
for candidate in /Applications/qbittorrent.app /Applications/qBittorrent.app "$HOME/Applications/qbittorrent.app"; do
  if [ -d "$candidate" ]; then QB_APP="$candidate"; break; fi
done
if [ -z "$QB_APP" ]; then
  QB_APP="$(mdfind "kMDItemCFBundleIdentifier == 'org.qbittorrent.qBittorrent'" 2>/dev/null | head -1)"
fi

if [ -n "$QB_APP" ] && [ -d "$QB_APP" ]; then
  TMP="$(mktemp -d)"
  trap 'rm -rf "$TMP"' EXIT
  cat > "$TMP/setdef.swift" <<'SWIFT'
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
  if [ "$(swift "$TMP/setdef.swift" "$QB_APP" 2>/dev/null | tail -1)" = "ok" ]; then
    say "magnet: 默认处理器已交回：$QB_APP"
  else
    say "交回失败，请手动指定（右键任一 magnet 链接 → 打开方式 → 其他）"
  fi
else
  say "未找到 qBittorrent，magnet: 默认处理器留空，系统会让你下次手动选择"
fi

if [ -d "$APP" ]; then
  "$LSREGISTER" -u "$APP" >/dev/null 2>&1 || true
  rm -rf "$APP"
  say "已删除：$APP"
else
  say "未安装：$APP"
fi

LOG="$HOME/Library/Application Support/qbhive/magnet.log"
[ -f "$LOG" ] && say "转发日志保留在：$LOG"
say "完成。bundle id $BUNDLE_ID 已注销。"
