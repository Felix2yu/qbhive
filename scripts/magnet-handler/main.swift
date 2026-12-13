// QBHive 磁链接管包装 App。
//
// 背景：macOS 只允许「bundle 声明了 CFBundleURLTypes 的应用」注册 URL scheme，
// qbhive 本身是 launchd 守护进程（无 bundle），所以由本 App 顶替 magnet: 的默认处理器：
// 收到磁链后直接 POST 到 qbhive 的 /api/torrents/add，由 qbhive 转投 qBittorrent。
// 全程 LSUIElement + accessory 激活策略，没有 Dock 图标、不抢前台、不会拉活 qB 窗口。
//
// 安装期（scripts/magnet-handler/install.sh）把下列键写进 Info.plist：
//   QBHiveConfigPath        生产 config.json 路径，运行时读它拿 server.listen
//   QBHiveToken             可选，认证令牌（QBHIVE_TOKEN）；未启用认证时留空
//   QBHiveFallbackBundleID  可选，qbhive 不可达时把磁链交回哪个 App；留空表示只提示不下载
//   QBHiveBaseURL           可选，直接指定 API 地址（覆盖从 config 推导）

import AppKit
import Foundation

private let info = Bundle.main.infoDictionary ?? [:]

/// 读取安装期注入的字符串键；空值与缺键一律返回 nil。
private func infoString(_ key: String) -> String? {
  guard let raw = info[key] as? String else { return nil }
  let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
  return trimmed.isEmpty ? nil : trimmed
}

/// 运行日志落在生产数据目录，与 qbhive 的 server.log 同处，便于排查「点了没反应」。
/// 超过 512KB 直接重建，避免无限增长。
private let logPath = ("~/Library/Application Support/qbhive/magnet.log" as NSString).expandingTildeInPath

private func log(_ message: String) {
  let stamp = ISO8601DateFormatter().string(from: Date())
  let line = "[\(stamp)] \(message)\n"
  let fm = FileManager.default
  try? fm.createDirectory(atPath: (logPath as NSString).deletingLastPathComponent,
                          withIntermediateDirectories: true)
  if let attrs = try? fm.attributesOfItem(atPath: logPath),
     let size = attrs[.size] as? NSNumber, size.intValue > 512 * 1024 {
    try? fm.removeItem(atPath: logPath)
  }
  if let handle = FileHandle(forWritingAtPath: logPath) {
    handle.seekToEndOfFile()
    handle.write(line.data(using: .utf8)!)
    handle.closeFile()
  } else {
    try? line.write(toFile: logPath, atomically: true, encoding: .utf8)
  }
}

private func configPath() -> String {
  if let p = infoString("QBHiveConfigPath") { return (p as NSString).expandingTildeInPath }
  if let p = ProcessInfo.processInfo.environment["QBHIVE_CONFIG"], !p.isEmpty { return p }
  return ("~/Library/Application Support/qbhive/config.json" as NSString).expandingTildeInPath
}

/// 把 config.json 的 server.listen 转成本机可达的 host:port。
/// 监听在通配地址（空 / 0.0.0.0 / ::）时只能走回环；监听在具体 IP 时直接用该 IP——
/// 生产实例绑的就是局域网地址（如 192.168.0.200:18099），回环连不上。
private func reachableHost(_ listen: String) -> String {
  var host = listen
  var port = ""
  if listen.hasPrefix("["), let close = listen.firstIndex(of: "]") {
    host = String(listen[listen.index(after: listen.startIndex)..<close])
    let rest = String(listen[listen.index(after: close)...])
    port = rest.hasPrefix(":") ? String(rest.dropFirst()) : ""
  } else if let colon = listen.lastIndex(of: ":") {
    host = String(listen[..<colon])
    port = String(listen[listen.index(after: colon)...])
  }
  switch host {
  case "", "0.0.0.0", "::", "*": host = "127.0.0.1"
  default: break
  }
  return port.isEmpty ? host : "\(host):\(port)"
}

private func apiBase() -> String? {
  if let override = infoString("QBHiveBaseURL") { return override }
  let path = configPath()
  guard let data = FileManager.default.contents(atPath: path),
        let root = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
        let server = root["server"] as? [String: Any],
        let listen = (server["listen"] as? String)?.trimmingCharacters(in: .whitespaces),
        !listen.isEmpty
  else { return nil }
  return "http://" + reachableHost(listen)
}

/// 单次提交。超时上限压在 8 秒，宁可回退也不让用户对着无响应的点击发呆。
private func submit(_ magnet: String, base: String) -> (ok: Bool, detail: String) {
  guard let url = URL(string: base + "/api/torrents/add") else {
    return (false, "接口地址无效：\(base)")
  }
  var request = URLRequest(url: url)
  request.httpMethod = "POST"
  request.timeoutInterval = 5
  request.setValue("application/json", forHTTPHeaderField: "Content-Type")
  if let token = infoString("QBHiveToken") {
    request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization")
  }
  request.httpBody = try? JSONSerialization.data(withJSONObject: ["urls": magnet])

  var outcome: (ok: Bool, detail: String) = (false, "请求未返回")
  let semaphore = DispatchSemaphore(value: 0)
  URLSession.shared.dataTask(with: request) { data, response, error in
    defer { semaphore.signal() }
    if let error = error {
      outcome = (false, "请求失败：\(error.localizedDescription)")
      return
    }
    guard let http = response as? HTTPURLResponse else {
      outcome = (false, "无 HTTP 响应")
      return
    }
    let text = data.flatMap { String(data: $0, encoding: .utf8) } ?? ""
    // 409 表示同一个 info hash 已在 qB 里：重复点击磁链属于正常操作，不能算失败，
    // 更不能据此回退把 qB 窗口拉到前台。
    if http.statusCode == 409 {
      outcome = (true, "任务已存在（未重复添加）")
      return
    }
    guard http.statusCode == 200 else {
      outcome = (false, "HTTP \(http.statusCode) \(text.prefix(200))")
      return
    }
    if let data = data,
       let body = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
       let success = body["success"] as? Bool, !success {
      outcome = (false, (body["message"] as? String) ?? "qbhive 拒绝")
      return
    }
    outcome = (true, "已提交到 qbhive")
  }.resume()

  if semaphore.wait(timeout: .now() + 8) == .timedOut {
    return (false, "qbhive 响应超时")
  }
  return outcome
}

/// 服务重启窗口内的抖动用 3 次短重试吸收；仍失败才走回退。
private func submitWithRetry(_ magnet: String) -> (ok: Bool, detail: String) {
  guard let base = apiBase() else {
    return (false, "读不到 qbhive 配置：\(configPath())")
  }
  var last: (ok: Bool, detail: String) = (false, "未尝试")
  for attempt in 1...3 {
    last = submit(magnet, base: base)
    if last.ok { return (true, "\(base) \(last.detail)") }
    if attempt < 3 { Thread.sleep(forTimeInterval: 0.6) }
  }
  return (false, "\(base) \(last.detail)")
}

/// AppleScript 字面量转义：反斜杠与双引号。
private func scriptLiteral(_ text: String) -> String {
  "\"" + text.replacingOccurrences(of: "\\", with: "\\\\")
            .replacingOccurrences(of: "\"", with: "\\\"") + "\""
}

/// 系统通知不抢焦点，是「后台失败」最合适的告知方式。
private func notify(title: String, body: String) {
  let script = "display notification \(scriptLiteral(body)) with title \(scriptLiteral(title))"
  let task = Process()
  task.executableURL = URL(fileURLWithPath: "/usr/bin/osascript")
  task.arguments = ["-e", script]
  try? task.run()
  task.waitUntilExit()
}

/// 回退：qbhive 不可达时把磁链交回 qBittorrent。
/// 必须用 open -b 指定 bundle，否则会再次落到本 App 上形成死循环。
private func fallback(_ magnet: String, reason: String) {
  guard let bundleID = infoString("QBHiveFallbackBundleID") else {
    log("未配置回退目标，磁链丢弃（\(reason)）")
    notify(title: "qbhive 未响应，磁链未提交", body: reason)
    return
  }
  let task = Process()
  task.executableURL = URL(fileURLWithPath: "/usr/bin/open")
  task.arguments = ["-b", bundleID, magnet]
  do {
    try task.run()
  } catch {
    log("回退启动失败（\(bundleID)）：\(error.localizedDescription)")
    notify(title: "qbhive 未响应，回退也失败", body: error.localizedDescription)
    return
  }
  task.waitUntilExit()
  if task.terminationStatus != 0 {
    log("回退失败（\(bundleID)）：open 退出码 \(task.terminationStatus)")
    notify(title: "qbhive 未响应，回退也失败", body: "open -b \(bundleID) 退出码 \(task.terminationStatus)")
    return
  }
  log("已回退给 \(bundleID)（\(reason)）")
  notify(title: "qbhive 未响应，已交给 qBittorrent", body: reason)
}

final class Delegate: NSObject, NSApplicationDelegate {
  private var pending: [String] = []
  private var started = false
  private let lock = NSLock()

  /// LaunchServices 的标准投递路径：一次点击一批 URL。
  func application(_ app: NSApplication, open urls: [URL]) {
    lock.lock()
    pending.append(contentsOf: urls.map { $0.absoluteString })
    lock.unlock()
    // 事件可能在启动过程中成批到达，等一拍再统一处理，避免每条都单独起一轮
    DispatchQueue.main.asyncAfter(deadline: .now() + 0.25) { self.drain() }
  }

  func applicationDidFinishLaunching(_ notification: Notification) {
    // 少数情况下 LaunchServices 会以命令行参数投递
    let argv = CommandLine.arguments.dropFirst().filter { $0.lowercased().hasPrefix("magnet:") }
    if !argv.isEmpty {
      lock.lock()
      pending.append(contentsOf: argv)
      lock.unlock()
    }
    // 兜底：2 秒内一条磁链都没收到，说明是被误拉起，直接退出
    DispatchQueue.main.asyncAfter(deadline: .now() + 2.0) {
      self.lock.lock()
      let empty = self.pending.isEmpty
      self.lock.unlock()
      if empty && !self.started {
        log("未收到磁链，退出")
        NSApp.terminate(nil)
      }
    }
  }

  private func drain() {
    lock.lock()
    if started || pending.isEmpty {
      lock.unlock()
      return
    }
    started = true
    let batch = pending
    pending.removeAll()
    lock.unlock()

    DispatchQueue.global().async {
      for magnet in batch {
        let preview = magnet.count > 90 ? String(magnet.prefix(90)) + "…" : magnet
        let result = submitWithRetry(magnet)
        if result.ok {
          log("提交成功 \(preview) → \(result.detail)")
        } else {
          log("提交失败 \(preview) → \(result.detail)")
          fallback(magnet, reason: result.detail)
        }
      }
      DispatchQueue.main.async { NSApp.terminate(nil) }
    }
  }
}

let application = NSApplication.shared
application.setActivationPolicy(.accessory)
let delegate = Delegate()
application.delegate = delegate
application.run()
