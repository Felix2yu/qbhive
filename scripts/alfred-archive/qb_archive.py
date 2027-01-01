#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""QBHive Alfred 6 Workflow：归档历史 + 活任务管理。

用法（由 Info.plist 中的对象调用，也可在终端手动调试）：

    python3 qb_archive.py filter [查询参数]   # Script Filter（qba）：归档账本检索
    python3 qb_archive.py torrents [查询参数]  # Script Filter（qbt）：活任务搜索
    python3 qb_archive.py menu <hash>          # Script Filter：任务操作菜单（qbt 回车进入）
    python3 qb_archive.py add [链接]           # Script Filter（qbadd）：添加磁力/种子链接
    python3 qb_archive.py stats                # Script Filter（qbstat）：全局状态速览
    python3 qb_archive.py run <动作>|<参数>     # Run Script：执行复制/开关/删除/添加等动作
    python3 qb_archive.py doctor              # 终端自检：地址、鉴权、接口连通性

查询参数支持（可任意组合）：

    关键词            不区分大小写子串，匹配名称与保存路径（多个词用空格连接）
    --all            合并视图：账本 + qB 当前任务（默认只看账本）
    --archived       仅已归档（账本已移除、qB 已无）
    --pending        仅待移除候选
    --live           仅 qB 中未归档任务
    --requeued       仅重新下载
    --orphan         仅候选已丢失
    --ledger         仅账本记录（默认）
    --tag:名称       按标签精确筛选
    --cat:名称       按分类精确筛选
    --q:短语         显式指定含空格的短语
    --limit:N        每页条数，默认 30
    --offset:N       分页偏移
    --stats          各状态命中数概览
    --help           参数说明
    40 位十六进制 hash  直接按 hash 查账本（分页扫描，最多 10000 条）
"""

from __future__ import annotations

import json
import os
import re
import subprocess
import sys
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime

TIMEOUT = float(os.environ.get("QBHIVE_TIMEOUT", "3"))

STATUS_LABEL = {
    "archived": "已归档",
    "pending": "待移除",
    "requeued": "重新下载",
    "live": "未归档",
    "orphan": "候选已丢失",
}

HELP_ITEMS = [
    ("qba 关键词", "查账本：名称/保存路径子串，多个词用空格连接"),
    ("--ledger", "仅账本记录（默认，含已归档/待移除/重新下载）"),
    ("--archived", "仅已归档：账本已移除且 qB 中已无"),
    ("--pending", "仅待移除候选（dryRun 核对用）"),
    ("--live", "仅 qB 中尚未归档的任务"),
    ("--requeued", "仅移除后又被加回的任务"),
    ("--orphan", "仅账本未回填但 qB 已找不到任务"),
    ("--all", "合并视图：账本 + qB 当前任务"),
    ("--tag:名称 / --cat:名称", "按标签或分类精确筛选"),
    ("--q:含空格短语", "显式指定短语，如 --q:Star Wars"),
    ("40 位 hash", "直接按 info hash 查账本"),
    ("--stats", "各状态命中数概览"),
    ("--limit:N / --offset:N", "分页，默认 30 条/页"),
    ("↵ 复制磁链 · ⌘↵ 复制路径 · ⌥↵ 打开历史页", "⌃↵ 删账本记录 · ⌘⌥↵ 从 qB 移除任务（均需确认）"),
]


# ---------------------------------------------------------------- 配置与请求

def config_path() -> str:
    """qbhive 配置文件路径：显式环境变量优先，其次生产 launchd 默认位置。"""
    return os.environ.get("QBHIVE_CONFIG") or os.path.expanduser(
        "~/Library/Application Support/qbhive/config.json"
    )


def base_url() -> str:
    """服务地址：QBHIVE_URL 优先，否则从 config.json 的 server.listen 读取。

    监听地址绑定局域网 IP 时不能改用 127.0.0.1——实测回环根本连不上。
    """
    explicit = os.environ.get("QBHIVE_URL", "").strip()
    if explicit:
        return explicit.rstrip("/")
    try:
        with open(config_path(), "r", encoding="utf-8") as fh:
            cfg = json.load(fh)
        listen = str((cfg.get("server") or {}).get("listen") or "").strip()
    except (OSError, ValueError):
        listen = ""
    if not listen:
        return "http://127.0.0.1:18099"
    if "://" in listen:
        return listen.rstrip("/")
    if listen.startswith(":"):
        listen = "127.0.0.1" + listen
    elif listen.startswith(("0.0.0.0:", "[::]:")):
        listen = "127.0.0.1:" + listen.split(":", 1)[1]
    return "http://" + listen


def auth_headers() -> dict:
    """令牌来自环境变量（与服务端 QBHIVE_TOKEN 一致），为空表示接口未开鉴权。"""
    token = os.environ.get("QBHIVE_TOKEN", "").strip()
    return {"Authorization": "Bearer " + token} if token else {}


def api_request(method: str, path: str, params: dict | None = None, body=None) -> dict:
    url = base_url() + path
    if params:
        url += "?" + urllib.parse.urlencode(params)
    headers = auth_headers()
    data = None
    if body is not None:
        data = json.dumps(body, ensure_ascii=False).encode("utf-8")
        headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    # 本地/局域网地址直连：某些环境注入的 HTTP_PROXY 会把回环与内网请求也转走，
    # 代理自身返回的 404 会被误判成「接口不存在」。
    host = urllib.parse.urlparse(url).hostname or ""
    direct = (
        host in ("127.0.0.1", "localhost")
        or host.startswith(("192.168.", "10."))
        or re.match(r"^172\.(1[6-9]|2\d|3[01])\.", host) is not None
        or os.environ.get("QBHIVE_NOPROXY") == "1"
    )
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({})) if direct else urllib.request.build_opener()
    try:
        with opener.open(req, timeout=TIMEOUT) as resp:
            payload = json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as exc:
        detail = exc.read().decode("utf-8", "replace")[:200]
        if exc.code == 401:
            raise RuntimeError("鉴权失败：请在 workflow 环境变量里设置 QBHIVE_TOKEN") from exc
        raise RuntimeError("接口 HTTP %d：%s" % (exc.code, detail)) from exc
    except urllib.error.URLError as exc:
        raise RuntimeError("连不上 %s：%s" % (url, exc.reason)) from exc
    except ValueError as exc:
        raise RuntimeError("接口返回的不是 JSON：%s" % exc) from exc
    if not payload.get("success"):
        raise RuntimeError(payload.get("message") or "接口返回失败")
    # data 可能是空列表（/api/torrents 无任务），不能用 or 兜底成 {}
    data = payload.get("data")
    return {} if data is None else data


# ---------------------------------------------------------------- 工具函数

def cache_dir() -> str:
    path = os.environ.get("alfred_workflow_cache") or os.path.join(
        os.path.expanduser("~"), ".cache", "qbhive-alfred"
    )
    os.makedirs(path, exist_ok=True)
    return path


def save_last_results(records: list) -> None:
    """动作只拿到 hash，详情从这份缓存回查，避免二次请求。"""
    try:
        with open(os.path.join(cache_dir(), "last_results.json"), "w", encoding="utf-8") as fh:
            json.dump({r.get("hash", "").lower(): r for r in records}, fh, ensure_ascii=False)
    except OSError:
        pass


def load_last_results() -> dict:
    try:
        with open(os.path.join(cache_dir(), "last_results.json"), "r", encoding="utf-8") as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return {}


def save_last_torrents(records: list) -> None:
    """活任务详情缓存，动作（tt-*）只拿 hash，从这里回查。"""
    try:
        with open(os.path.join(cache_dir(), "last_torrents.json"), "w", encoding="utf-8") as fh:
            json.dump({str(r.get("hash", "")).lower(): r for r in records}, fh, ensure_ascii=False)
    except OSError:
        pass


def load_last_torrents() -> dict:
    try:
        with open(os.path.join(cache_dir(), "last_torrents.json"), "r", encoding="utf-8") as fh:
            return json.load(fh)
    except (OSError, ValueError):
        return {}


def fmt_time(ts) -> str:
    try:
        n = int(ts)
    except (TypeError, ValueError):
        return "—"
    if n <= 0:
        return "—"
    return datetime.fromtimestamp(n).strftime("%Y-%m-%d")


def fmt_size(n) -> str:
    try:
        v = float(n)
    except (TypeError, ValueError):
        return "—"
    for unit in ("B", "KB", "MB", "GB", "TB"):
        if v < 1024 or unit == "TB":
            return "%.1f %s" % (v, unit) if unit != "B" else "%d B" % int(v)
        v /= 1024
    return "—"


def build_magnet(rec: dict) -> str:
    h = rec.get("hash", "")
    parts = ["magnet:?xt=urn:btih:" + h]
    if rec.get("name"):
        parts.append("dn=" + urllib.parse.quote(str(rec["name"])))
    if rec.get("tracker"):
        parts.append("tr=" + urllib.parse.quote(str(rec["tracker"])))
    return "&".join(parts)


def fmt_speed(n) -> str:
    try:
        v = float(n)
    except (TypeError, ValueError):
        return "—"
    if v <= 0:
        return "0 B/s"
    return fmt_size(v) + "/s"


# qB 5.x 任务状态 → 短标签（与前端 STATE_TAGS 一致）
STATE_LABEL = {
    "downloading": "下载", "forcedDL": "下载",
    "stalledDL": "停滞",
    "stoppedDL": "停止", "stoppedUP": "已完成",
    "stalledUP": "做种停滞",
    "uploading": "做种", "forcedUP": "做种",
    "queuedUP": "排队", "queuedDL": "排队",
    "checkingUP": "校验", "checkingDL": "校验",
    "metaDL": "元数据", "forcedMetaDL": "元数据",
    "moving": "移动", "checkingResumeData": "恢复",
    "missingFiles": "缺文件", "error": "错误",
}


def state_label(state: str) -> str:
    return STATE_LABEL.get(state, state or "—")


def is_stopped_state(state: str) -> bool:
    """stopped*/paused* 视为可恢复的停止态（与前端 isStoppedState 一致）。"""
    return bool(re.match(r"^(stopped|paused)", state or ""))


def esc(s) -> str:
    """osascript 双引号字符串转义。"""
    return str(s).replace("\\", "\\\\").replace('"', '\\"').replace("\n", " ").replace("\r", " ")


def confirm(title: str, message: str) -> bool:
    script = (
        'display dialog "%s" with title "%s" '
        'buttons {"取消", "确认"} default button "取消" cancel button "取消"'
    ) % (esc(message), esc(title))
    proc = subprocess.run(["osascript", "-e", script], capture_output=True, text=True)
    return proc.returncode == 0 and "确认" in proc.stdout


def notify(title: str, message: str) -> None:
    subprocess.run(
        ["osascript", "-e", 'display notification "%s" with title "%s"' % (esc(message), esc(title))],
        capture_output=True,
    )


def pbcopy(text: str) -> None:
    subprocess.run(["pbcopy"], input=str(text).encode("utf-8"), check=True)


def emit(items: list) -> None:
    sys.stdout.write(json.dumps({"items": items}, ensure_ascii=False))


def notice_item(title: str, subtitle: str) -> dict:
    return {"uid": "notice", "title": title, "subtitle": subtitle, "valid": False}


# ---------------------------------------------------------------- 查询解析

def parse_query(raw: str) -> dict:
    opts = {
        "q": "",
        "status": "ledger",
        "category": "",
        "tag": "",
        "limit": 30,
        "offset": 0,
        "hash": "",
        "stats": False,
        "help": False,
    }
    parts = []
    for token in raw.split():
        low = token.lower()
        if low in ("--help", "-h"):
            opts["help"] = True
        elif low in ("--all", "-a"):
            opts["status"] = "all"
        elif low in ("--archived", "-d"):
            opts["status"] = "archived"
        elif low in ("--pending", "-p"):
            opts["status"] = "pending"
        elif low in ("--live", "-l"):
            opts["status"] = "live"
        elif low in ("--requeued", "-r"):
            opts["status"] = "requeued"
        elif low in ("--orphan"):
            opts["status"] = "orphan"
        elif low in ("--ledger", "-g"):
            opts["status"] = "ledger"
        elif low == "--stats":
            opts["stats"] = True
        elif low.startswith("--q:"):
            parts.append(token[4:])
        elif low.startswith("--tag:"):
            opts["tag"] = token[6:]
        elif low.startswith(("--cat:", "--category:")):
            opts["category"] = token.split(":", 1)[1]
        elif low.startswith("--limit:"):
            try:
                opts["limit"] = max(1, min(100, int(token.split(":", 1)[1])))
            except ValueError:
                pass
        elif low.startswith("--offset:"):
            try:
                opts["offset"] = max(0, int(token.split(":", 1)[1]))
            except ValueError:
                pass
        elif re.fullmatch(r"[0-9a-fA-F]{40}", token):
            opts["hash"] = token.lower()
        elif not token.startswith("--"):
            parts.append(token)
    opts["q"] = " ".join(parts).strip()
    return opts


def find_by_hash(h: str) -> tuple:
    """接口无 hash 过滤参数，按页扫描账本；上限 1 万条，防止 Alfred 卡死。"""
    found = []
    offset = 0
    total = 0
    while offset < 10000:
        data = api_request("GET", "/api/archive", {
            "status": "ledger", "limit": 1000, "offset": offset
        })
        total = int(data.get("total") or 0)
        rows = data.get("records") or []
        found.extend([r for r in rows if str(r.get("hash", "")).lower() == h])
        if len(rows) < 1000 or offset + 1000 >= total:
            break
        offset += 1000
    return found, total


def stats_items() -> list:
    items = []
    for status in ("ledger", "archived", "pending", "live", "requeued", "orphan", "inqb"):
        data = api_request("GET", "/api/archive", {"status": status, "limit": 1})
        label = STATUS_LABEL.get(status, status)
        if not data.get("liveReady") and status in ("live", "inqb"):
            label += "（qB 快照未就绪）"
        items.append({
            "uid": "stat-" + status,
            "title": "%s：%s 条" % (label, data.get("total", 0)),
            "subtitle": "status=%s" % status,
            "valid": False,
        })
    return items


def record_item(rec: dict) -> dict:
    h = str(rec.get("hash") or "")
    name = str(rec.get("name") or h)
    status = str(rec.get("status") or "")
    label = STATUS_LABEL.get(status, status or "账本")
    subtitle_parts = [label]
    if rec.get("category"):
        subtitle_parts.append(str(rec["category"]))
    subtitle_parts.append("完成 " + fmt_time(rec.get("completedOn")))
    if rec.get("removedAt"):
        subtitle_parts.append("移除 " + fmt_time(rec.get("removedAt")))
    if rec.get("savePath"):
        subtitle_parts.append(str(rec["savePath"]))
    magnet = str(rec.get("magnet") or build_magnet(rec))
    detail = "\n".join([
        "名称：" + name,
        "状态：" + label,
        "分类：" + str(rec.get("category") or "—"),
        "标签：" + str(rec.get("tags") or "—"),
        "完成：" + fmt_time(rec.get("completedOn")),
        "移除：" + fmt_time(rec.get("removedAt")),
        "大小：" + fmt_size(rec.get("size")),
        "路径：" + str(rec.get("savePath") or "—"),
        "追踪器：" + str(rec.get("tracker") or "—"),
        "Hash：" + h,
        "磁链：" + magnet,
    ])
    return {
        "uid": h or name,
        "title": name,
        "subtitle": " · ".join(subtitle_parts),
        "arg": "copy-magnet|" + h,
        "match": name + " " + str(rec.get("savePath") or "") + " " + h,
        "text": {"copy": magnet, "largetype": detail},
        "mods": {
            "cmd": {"arg": "copy-path|" + h, "subtitle": "复制保存路径：" + str(rec.get("savePath") or "—")},
            "alt": {"arg": "open-web|" + h, "subtitle": "在浏览器打开历史页"},
            "ctrl": {"arg": "delete|" + h, "subtitle": "删除账本记录（二次确认，守卫不再拦此磁链）"},
            "shift": {"arg": "copy-name|" + h, "subtitle": "复制任务名称"},
            "cmd+alt": {"arg": "remove-task|" + h, "subtitle": "从 qB 移除任务（双重确认，文件保留）"},
        },
    }


# ---------------------------------------------------------------- 活任务（qbt）

# 状态分组（供 --dl/--seed/--stop/--stall/--err 筛选）
DL_STATES = {"downloading", "forcedDL", "metaDL", "forcedMetaDL", "queuedDL"}
SEED_STATES = {"uploading", "forcedUP", "queuedUP", "stalledUP"}
STOP_STATES = {"stoppedUP", "stoppedDL"}
STALL_STATES = {"stalledDL", "stalledUP"}
ERR_STATES = {"error", "missingFiles"}

TORRENT_HELP_ITEMS = [
    ("qbt 关键词", "按名称/分类/标签/hash 搜索全部任务"),
    ("--dl / --seed / --stop", "仅下载中 / 做种中 / 已停止"),
    ("--stall / --err", "仅停滞 / 仅异常（错误、缺文件）"),
    ("--limit:N", "最多显示条数，默认 50"),
    ("--help", "参数说明"),
    ("↵ 打开操作菜单", "暂停/恢复、复制、Finder、校验、移除均在菜单内；修饰键可直达"),
]


def parse_torrent_query(raw: str) -> dict:
    opts = {"q": "", "states": set(), "limit": 50, "help": False}
    parts = []
    for token in raw.split():
        low = token.lower()
        if low in ("--help", "-h"):
            opts["help"] = True
        elif low in ("--dl", "-d"):
            opts["states"] |= DL_STATES
        elif low in ("--seed", "-s"):
            opts["states"] |= SEED_STATES
        elif low in ("--stop", "-p"):
            opts["states"] |= STOP_STATES
        elif low == "--stall":
            opts["states"] |= STALL_STATES
        elif low in ("--err", "-e"):
            opts["states"] |= ERR_STATES
        elif low.startswith("--limit:"):
            try:
                opts["limit"] = max(1, min(200, int(token.split(":", 1)[1])))
            except ValueError:
                pass
        elif not token.startswith("--"):
            parts.append(token)
    opts["q"] = " ".join(parts).strip().lower()
    return opts


def torrent_item(t: dict) -> dict:
    h = str(t.get("hash") or "")
    name = str(t.get("name") or h)
    state = str(t.get("state") or "")
    label = state_label(state)
    progress = float(t.get("progress") or 0) * 100
    parts = ["%.0f%%" % progress]
    dl, up = int(t.get("dlspeed") or 0), int(t.get("upspeed") or 0)
    if dl > 0:
        parts.append("↓" + fmt_speed(dl))
    if up > 0:
        parts.append("↑" + fmt_speed(up))
    parts.append(label)
    if t.get("category"):
        parts.append(str(t["category"]))
    if t.get("tags"):
        parts.append(str(t["tags"]))
    magnet = build_magnet(t)
    detail = "\n".join([
        "名称：" + name,
        "状态：" + label + "（" + state + "）",
        "进度：%.1f%%" % progress,
        "大小：" + fmt_size(t.get("size")),
        "下载：" + fmt_speed(dl) + " · 已下 " + fmt_size(t.get("downloaded")),
        "上传：" + fmt_speed(up) + " · 已传 " + fmt_size(t.get("uploaded")),
        "分享率：%.2f" % float(t.get("ratio") or 0),
        "连接：做种 %s · 下载 %s" % (t.get("num_seeds", 0), t.get("num_leechs", 0)),
        "分类：" + str(t.get("category") or "—"),
        "标签：" + str(t.get("tags") or "—"),
        "路径：" + str(t.get("save_path") or "—"),
        "添加：" + fmt_time(t.get("added_on")),
        "完成：" + fmt_time(t.get("completion_on")),
        "Hash：" + h,
        "磁链：" + magnet,
    ])
    return {
        "uid": h or name,
        "title": name,
        "subtitle": " · ".join(parts),
        "arg": "menu|" + h,
        "match": name + " " + str(t.get("category") or "") + " " + str(t.get("tags") or "") + " " + h,
        "text": {"copy": magnet, "largetype": detail},
        "mods": {
            "cmd": {"arg": "tt-copy-path|" + h, "subtitle": "复制保存路径：" + str(t.get("save_path") or "—")},
            "alt": {"arg": "tt-open|" + h, "subtitle": "在 Finder 打开保存目录"},
            "shift": {"arg": "tt-copy-magnet|" + h, "subtitle": "复制磁力链接"},
            "ctrl": {"arg": "tt-recheck|" + h, "subtitle": "强制校验（需确认）"},
            "cmd+shift": {"arg": "tt-copy-hash|" + h, "subtitle": "复制任务 hash"},
            "cmd+alt": {"arg": "tt-delete|" + h, "subtitle": "从 qB 移除任务（保留文件，双重确认）"},
            "cmd+ctrl": {"arg": "tt-delete-files|" + h, "subtitle": "删除任务与磁盘文件（三重确认）"},
        },
    }


def do_torrents(raw: str) -> None:
    try:
        opts = parse_torrent_query(raw)
        if opts["help"]:
            emit([{"uid": "thelp-" + str(i), "title": k, "subtitle": v, "valid": False}
                  for i, (k, v) in enumerate(TORRENT_HELP_ITEMS)])
            return
        data = api_request("GET", "/api/torrents", {
            "filter": "all", "limit": 2000, "sort": "added_on", "reverse": "true",
        })
        if not isinstance(data, list):
            raise RuntimeError("任务接口返回了意外结构")
        rows = data
        if opts["states"]:
            rows = [t for t in rows if str(t.get("state") or "") in opts["states"]]
        if opts["q"]:
            terms = opts["q"].split()
            def matched(t: dict) -> bool:
                hay = " ".join([
                    str(t.get("name") or ""),
                    str(t.get("category") or ""),
                    str(t.get("tags") or ""),
                    str(t.get("hash") or ""),
                ]).lower()
                return all(term in hay for term in terms)
            rows = [t for t in rows if matched(t)]
        total = len(rows)
        shown = rows[: opts["limit"]]
        save_last_torrents(shown)
        scope = "全部任务"
        if opts["states"]:
            labels = sorted({state_label(s) for s in opts["states"]})
            scope = "/".join(labels[:4]) + ("…" if len(labels) > 4 else "")
        if opts["q"]:
            scope += " · 搜索：" + opts["q"]
        items = [notice_item(
            "命中 %d 条 · %s" % (total, scope),
            "↵ 操作菜单 · ⌘↵ 路径 · ⌥↵ Finder · ⇧↵ 磁链 · ⌃↵ 校验 · ⌘⌥↵ 移除 · --help",
        )]
        items.extend(torrent_item(t) for t in shown)
        if total > len(shown):
            items.append(notice_item(
                "本页 %d / 共 %d 条" % (len(shown), total),
                "用 --limit:%d 显示更多" % min(200, max(opts["limit"] * 2, 100)),
            ))
        emit(items)
    except Exception as exc:  # Alfred 里必须始终有可显示的 JSON
        emit([notice_item("任务查询失败", str(exc))])


def do_menu(raw: str) -> None:
    """qbt 回车进入的操作菜单：按 hash 从缓存取详情，列出可执行动作。"""
    try:
        spec = (raw or "").strip()
        h = spec.split("|", 1)[1].strip() if "|" in spec else spec
        h = h.lower()
        if not re.fullmatch(r"[0-9a-f]{40,64}", h):
            emit([notice_item("无效的任务 hash", spec[:80] or "（空）")])
            return
        rec = load_last_torrents().get(h)
        if not rec:
            emit([notice_item("任务缓存已过期", "返回上一步重新执行 qbt 搜索")])
            return
        name = str(rec.get("name") or h)
        state = str(rec.get("state") or "")
        stopped = is_stopped_state(state)
        progress = float(rec.get("progress") or 0) * 100
        dl, up = int(rec.get("dlspeed") or 0), int(rec.get("upspeed") or 0)
        head = "%.0f%% · %s" % (progress, state_label(state))
        if dl > 0:
            head += " · ↓" + fmt_speed(dl)
        if up > 0:
            head += " · ↑" + fmt_speed(up)
        path = str(rec.get("save_path") or "")
        items = [notice_item(name, head + " · 选择操作")]

        def act(uid: str, title: str, subtitle: str, arg: str) -> dict:
            return {"uid": uid, "title": title, "subtitle": subtitle, "arg": arg}

        items.append(act(
            "m-toggle",
            "恢复任务" if stopped else "暂停任务",
            "当前：" + state_label(state),
            "tt-toggle|" + h,
        ))
        items.append(act(
            "m-path", "复制保存路径", path or "该任务没有保存路径", "tt-copy-path|" + h,
        ))
        items.append(act(
            "m-open", "在 Finder 打开保存目录", path or "该任务没有保存路径", "tt-open|" + h,
        ))
        items.append(act(
            "m-magnet", "复制磁力链接", name, "tt-copy-magnet|" + h,
        ))
        items.append(act(
            "m-hash", "复制任务 hash", h, "tt-copy-hash|" + h,
        ))
        items.append(act(
            "m-recheck", "强制校验（需确认）", "重新校验数据完整性，期间任务可能暂停", "tt-recheck|" + h,
        ))
        items.append(act(
            "m-delete", "从 qB 移除任务（保留文件）", "双重确认，磁盘文件不受影响", "tt-delete|" + h,
        ))
        items.append(act(
            "m-delete-files", "删除任务与磁盘文件（三重确认）", path or "不可恢复", "tt-delete-files|" + h,
        ))
        emit(items)
    except Exception as exc:
        emit([notice_item("操作菜单打开失败", str(exc))])


# ---------------------------------------------------------------- 添加（qbadd）

URL_RE = re.compile(r"(?:magnet:[^\s\"'<>]+|https?://[^\s\"'<>]+)", re.IGNORECASE)


def extract_urls(text: str) -> list:
    """按出现顺序去重提取 magnet / http(s) 链接。"""
    seen = set()
    urls = []
    for m in URL_RE.finditer(text or ""):
        u = m.group(0).rstrip(".,;，。；)）]】\"'")
        if u.lower() not in seen:
            seen.add(u.lower())
            urls.append(u)
    return urls


def clipboard_text() -> str:
    try:
        proc = subprocess.run(["pbpaste"], capture_output=True, text=True, timeout=2)
        return proc.stdout if proc.returncode == 0 else ""
    except (OSError, subprocess.SubprocessError):
        return ""


def add_item(url: str) -> dict:
    short = url if len(url) <= 80 else url[:77] + "…"
    return {
        "uid": "add-" + url[:64],
        "title": "添加任务：" + short,
        "subtitle": "↵ 提交到 qBittorrent · ⌘↵ 添加并保持暂停",
        "arg": "tt-add|" + url,
        "mods": {
            "cmd": {"arg": "tt-add-paused|" + url, "subtitle": "添加后保持暂停状态"},
        },
    }


def do_add(raw: str) -> None:
    try:
        urls = extract_urls(raw)
        source = "输入"
        if not urls:
            clip = clipboard_text().strip()
            urls = extract_urls(clip)
            source = "剪贴板"
        if not urls:
            emit([notice_item(
                "粘贴磁力链接或 http(s) 种子地址",
                "输入框留空时自动读取剪贴板；⌘↵ 可添加后保持暂停",
            )])
            return
        items = [notice_item(
            "准备添加 %d 个链接（%s）" % (len(urls), source),
            "重复链接由 qB 幂等处理，不会重复添加",
        )]
        items.extend(add_item(u) for u in urls)
        emit(items)
    except Exception as exc:
        emit([notice_item("无法解析链接", str(exc))])


# ---------------------------------------------------------------- 状态速览（qbstat）

def do_stats() -> None:
    try:
        data = api_request("GET", "/api/torrents/stats")
        if not isinstance(data, dict):
            raise RuntimeError("统计接口返回了意外结构")

        def cnt(key: str) -> int:
            try:
                return int(data.get(key) or 0)
            except (TypeError, ValueError):
                return 0

        dl, up = cnt("dlSpeed"), cnt("upSpeed")
        dll, ul = cnt("dlSpeedLimit"), cnt("upSpeedLimit")
        items = [
            {
                "uid": "st-dl",
                "title": "↓ 下载速度：%s" % fmt_speed(dl),
                "subtitle": "全局限制 %s" % (fmt_speed(dll) if dll > 0 else "未设置"),
                "valid": False,
            },
            {
                "uid": "st-up",
                "title": "↑ 上传速度：%s" % fmt_speed(up),
                "subtitle": "全局限制 %s" % (fmt_speed(ul) if ul > 0 else "未设置"),
                "valid": False,
            },
            {
                "uid": "st-active",
                "title": "传输中：%d · 下载中：%d · 做种中：%d" % (
                    cnt("activeCount"), cnt("downloadingCount"), cnt("seedingCount")),
                "subtitle": "active = 当前有实际传输速度的任务",
                "valid": False,
            },
            {
                "uid": "st-rest",
                "title": "停滞：%d · 停止完成：%d · 停止未完成：%d" % (
                    cnt("stalledCount"), cnt("stoppedUP"), cnt("stoppedDL")),
                "subtitle": "停滞 = 有任务但无对端活动",
                "valid": False,
            },
            {
                "uid": "st-err",
                "title": "异常任务：%d" % cnt("erroredCount"),
                "subtitle": "错误与缺文件任务，>0 建议用 qbt --err 查看",
                "valid": False,
            },
            {
                "uid": "st-open",
                "title": "打开 WebUI 概览页",
                "subtitle": base_url(),
                "arg": "open-overview|",
            },
        ]
        emit(items)
    except Exception as exc:
        emit([notice_item("状态获取失败", str(exc))])


# ---------------------------------------------------------------- 入口

def do_filter(raw: str) -> None:
    try:
        opts = parse_query(raw)
        if opts["help"]:
            emit([{"uid": "help-" + str(i), "title": k, "subtitle": v, "valid": False}
                  for i, (k, v) in enumerate(HELP_ITEMS)])
            return
        if opts["stats"]:
            emit(stats_items())
            return
        if opts["hash"]:
            records, _ = find_by_hash(opts["hash"])
            total = len(records)
            scope = "按 hash 查账本"
        else:
            params = {
                "q": opts["q"],
                "status": opts["status"],
                "limit": opts["limit"],
                "offset": opts["offset"],
            }
            if opts["category"]:
                params["category"] = opts["category"]
            if opts["tag"]:
                params["tag"] = opts["tag"]
            data = api_request("GET", "/api/archive", params)
            records = data.get("records") or []
            total = int(data.get("total") or 0)
            scope = STATUS_LABEL.get(opts["status"], opts["status"])
            if opts["q"]:
                scope += " · 搜索：" + opts["q"]
            if not data.get("liveReady") and opts["status"] in ("all", "live", "inqb"):
                scope += "（qB 快照未就绪，仅账本）"
        save_last_results(records)
        items = [notice_item(
            "命中 %d 条 · %s" % (total, scope),
            "↵ 复制磁链 · ⌘↵ 路径 · ⌥↵ 网页 · ⌃↵ 删账本 · ⌘⌥↵ 移除任务 · --help 查看筛选"
        )]
        items.extend(record_item(r) for r in records)
        if total > len(records):
            items.append(notice_item(
                "本页 %d / 共 %d 条" % (len(records), total),
                "用 --offset:%d 看下一页" % (opts["offset"] + opts["limit"]),
            ))
        emit(items)
    except Exception as exc:  # Alfred 里必须始终有可显示的 JSON
        emit([notice_item("查询失败", str(exc))])


def do_torrent_run(action: str, h: str) -> None:
    """qbt 列表项触发的活任务动作（tt-*）。"""
    rec = load_last_torrents().get(h, {})
    name = str(rec.get("name") or h)
    path = str(rec.get("save_path") or "")
    magnet = build_magnet(rec)
    action_url = "/api/torrents/" + urllib.parse.quote(h) + "/action"

    if action == "tt-toggle":
        if not rec:
            raise RuntimeError("任务缓存已过期，请重新执行 qbt 搜索")
        next_action = "resume" if is_stopped_state(str(rec.get("state") or "")) else "pause"
        api_request("POST", action_url, body={"action": next_action})
        notify("任务已恢复" if next_action == "resume" else "任务已暂停", name)
    elif action == "tt-recheck":
        if not confirm("强制校验", "「%s」\n将重新校验数据完整性，校验期间任务可能被暂停。" % name):
            return
        api_request("POST", action_url, body={"action": "recheck"})
        notify("已开始强制校验", name)
    elif action == "tt-copy-path":
        if not path:
            raise RuntimeError("该任务没有保存路径")
        pbcopy(path)
        notify("路径已复制", path)
    elif action == "tt-copy-magnet":
        pbcopy(magnet)
        notify("磁链已复制", name)
    elif action == "tt-copy-hash":
        pbcopy(h)
        notify("Hash 已复制", h)
    elif action == "tt-open":
        if not path:
            raise RuntimeError("该任务没有保存路径")
        subprocess.run(["open", path], check=True)
    elif action == "tt-delete":
        if not confirm("从 qB 移除任务", "「%s」\n磁盘文件保留，仅移除任务。此操作不可回退。" % name):
            return
        if not confirm("再次确认", "确实要从 qB 移除「%s」吗？" % name):
            return
        api_request("DELETE", "/api/torrents/" + urllib.parse.quote(h), params={"deleteFiles": "false"})
        notify("任务已移除（文件保留）", name)
    elif action == "tt-delete-files":
        if not confirm("删除任务与文件", "「%s」\n将同时删除磁盘上的数据文件，不可恢复！" % name):
            return
        if not confirm("再次确认", "磁盘文件将被永久删除：\n%s" % path):
            return
        if not confirm("最后确认", "真的要删除「%s」及其全部文件吗？" % name):
            return
        api_request("DELETE", "/api/torrents/" + urllib.parse.quote(h), params={"deleteFiles": "true"})
        notify("任务与文件已删除", name)
    else:
        raise RuntimeError("未知任务动作：" + action)


def do_add_run(action: str, url: str) -> None:
    if not url:
        raise RuntimeError("缺少链接")
    if not re.match(r"^(magnet:|https?://)", url, re.IGNORECASE):
        raise RuntimeError("只支持 magnet 或 http(s) 链接")
    stopped = action == "tt-add-paused"
    api_request("POST", "/api/torrents/add", body={
        "urls": url,
        "stopped": stopped,
    })
    notify("已提交添加（保持暂停）" if stopped else "已提交添加", url if len(url) <= 70 else url[:67] + "…")


def do_run(spec: str) -> None:
    try:
        action, _, rest = spec.partition("|")
        rest = rest.strip()
        if action in ("tt-add", "tt-add-paused"):
            do_add_run(action, rest)
            return
        if action == "open-overview":
            subprocess.run(["open", base_url() + "/"], check=True)
            return
        h = rest.lower()
        if not h:
            raise RuntimeError("缺少任务 hash")
        if action.startswith("tt-"):
            do_torrent_run(action, h)
            return
        rec = load_last_results().get(h, {})
        name = str(rec.get("name") or h)
        path = str(rec.get("savePath") or "")
        magnet = str(rec.get("magnet") or build_magnet(rec))

        if action == "copy-magnet":
            pbcopy(magnet)
            notify("磁链已复制", name)
        elif action == "copy-path":
            if not path:
                raise RuntimeError("该记录没有保存路径")
            pbcopy(path)
            notify("路径已复制", path)
        elif action == "copy-name":
            pbcopy(name)
            notify("名称已复制", name)
        elif action == "open-web":
            subprocess.run(["open", base_url() + "/#/archive"], check=True)
        elif action == "delete":
            if not confirm("删除账本记录", "「%s」\n删除后重复下载守卫不再拦截此磁链；qB 任务与磁盘文件不受影响。" % name):
                return
            api_request("DELETE", "/api/archive/" + urllib.parse.quote(h))
            notify("账本记录已删除", name)
        elif action == "remove-task":
            if not confirm("从 qB 移除任务", "「%s」\n将调用批量移除接口，磁盘文件保留。此操作不可回退。" % name):
                return
            if not confirm("再次确认", "确实要从 qB 移除「%s」吗？" % name):
                return
            api_request("POST", "/api/archive/remove", {"hashes": [h]})
            notify("已提交移除任务", name)
        else:
            raise RuntimeError("未知动作：" + action)
    except Exception as exc:
        notify("qbhive 操作失败", str(exc))
        sys.stderr.write(str(exc) + "\n")
        sys.exit(1)


def do_doctor() -> None:
    print("配置文件：", config_path())
    print("服务地址：", base_url())
    print("鉴权令牌：", "已设置" if auth_headers() else "未设置（接口未开鉴权则无需设置）")
    try:
        data = api_request("GET", "/api/archive", {"limit": 1})
        print("接口连通：正常，账本/合并视图命中 %s 条，qB 快照 %s" % (
            data.get("total", 0), "就绪" if data.get("liveReady") else "未就绪"
        ))
    except Exception as exc:
        print("接口连通：失败，", exc)
    try:
        data = api_request("GET", "/api/torrents/stats")
        print("任务统计：下载 %s · 上传 %s · 异常 %s 条" % (
            fmt_speed(data.get("dlSpeed")), fmt_speed(data.get("upSpeed")), data.get("erroredCount", 0)
        ))
    except Exception as exc:
        print("任务统计：失败，", exc)
    try:
        data = api_request("GET", "/api/torrents", {"filter": "all", "limit": 1})
        print("活任务列表：正常（示例返回 %d 条）" % (len(data) if isinstance(data, list) else -1))
    except Exception as exc:
        print("活任务列表：失败，", exc)


if __name__ == "__main__":
    mode = sys.argv[1] if len(sys.argv) > 1 else "filter"
    if mode == "filter":
        do_filter(sys.argv[2] if len(sys.argv) > 2 else "")
    elif mode == "torrents":
        do_torrents(sys.argv[2] if len(sys.argv) > 2 else "")
    elif mode == "menu":
        do_menu(sys.argv[2] if len(sys.argv) > 2 else "")
    elif mode == "add":
        do_add(sys.argv[2] if len(sys.argv) > 2 else "")
    elif mode == "stats":
        do_stats()
    elif mode == "run":
        do_run(sys.argv[2] if len(sys.argv) > 2 else "")
    elif mode == "doctor":
        do_doctor()
    else:
        sys.stderr.write("未知模式：%s\n" % mode)
        sys.exit(2)
