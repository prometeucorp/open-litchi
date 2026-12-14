import AppKit
import Foundation
import Security
import WebKit

// MARK: - Configuration & Environment Helpers

struct LitchiRuntimeConfig {
    let dataDir: String
    let envFilePath: String
    let logFilePath: String
    let listenAddr: String
    let listenPort: Int
    let authToken: String
    let envPairs: [String: String]

    var localBaseURL: String {
        "http://127.0.0.1:\(listenPort)"
    }

    func buildAutoLoginURL(serverBinaryPath: String?) -> URL {
        if let bin = serverBinaryPath, FileManager.default.isExecutableFile(atPath: bin) {
            if let out = Self.captureLoginURLFromBinary(
                binaryPath: bin,
                dataDir: dataDir,
                extraEnv: envPairs
            ), let url = URL(string: out) {
                return url
            }
        }
        if authToken.isEmpty {
            return URL(string: localBaseURL)!
        }
        var allowed = CharacterSet.alphanumerics
        allowed.insert(charactersIn: "-._~")
        let encoded = authToken.addingPercentEncoding(withAllowedCharacters: allowed) ?? authToken
        return URL(string: "\(localBaseURL)/#token=\(encoded)")!
    }

    private static func captureLoginURLFromBinary(
        binaryPath: String,
        dataDir: String,
        extraEnv: [String: String]
    ) -> String? {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: binaryPath)
        proc.arguments = ["--data-dir", dataDir, "--login-url"]
        var env = ProcessInfo.processInfo.environment
        for (k, v) in extraEnv where env[k] == nil {
            env[k] = v
        }
        proc.environment = env
        let pipe = Pipe()
        proc.standardOutput = pipe
        proc.standardError = Pipe()
        do {
            try proc.run()
            proc.waitUntilExit()
            guard proc.terminationStatus == 0 else { return nil }
            let data = pipe.fileHandleForReading.readDataToEndOfFile()
            let str = String(data: data, encoding: .utf8)?
                .trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            return str.hasPrefix("http") ? str : nil
        } catch {
            return nil
        }
    }

    static func loadOrInitialize() -> LitchiRuntimeConfig {
        let fm = FileManager.default
        let procEnv = ProcessInfo.processInfo.environment
        let homeDir = fm.homeDirectoryForCurrentUser.path

        let resolvedDataDir: String = {
            if let override = procEnv["LITCHI_DATA_DIR"]?.trimmingCharacters(in: .whitespacesAndNewlines),
               !override.isEmpty {
                return (override as NSString).expandingTildeInPath
            }
            return (homeDir as NSString).appendingPathComponent(".open-litchi")
        }()

        let envFile = (resolvedDataDir as NSString).appendingPathComponent("server.env")
        let logFile = (resolvedDataDir as NSString).appendingPathComponent("server.log")

        if !fm.fileExists(atPath: resolvedDataDir) {
            try? fm.createDirectory(
                atPath: resolvedDataDir,
                withIntermediateDirectories: true,
                attributes: [.posixPermissions: 0o700]
            )
        }

        if !fm.fileExists(atPath: envFile) {
            let token = generateHex32()
            let initialContent = """
            # Open Litchi Control Tower configuration
            # Listens on all interfaces so remote homelabs can connect over Tailscale/LAN,
            # protected by an operator auth token for safety on untrusted Wi-Fi.
            LITCHI_LISTEN=0.0.0.0:8090
            LITCHI_DATA_DIR=\(resolvedDataDir)
            LITCHI_AUTH_TOKEN=\(token)
            """ + "\n"
            fm.createFile(
                atPath: envFile,
                contents: initialContent.data(using: .utf8),
                attributes: [.posixPermissions: 0o600]
            )
        }

        let parsed = parseEnvFile(atPath: envFile)
        let listen = procEnv["LITCHI_LISTEN"] ?? parsed["LITCHI_LISTEN"] ?? "127.0.0.1:8090"
        let token = procEnv["LITCHI_AUTH_TOKEN"] ?? parsed["LITCHI_AUTH_TOKEN"] ?? ""
        let port = extractPort(fromListen: listen)

        return LitchiRuntimeConfig(
            dataDir: resolvedDataDir,
            envFilePath: envFile,
            logFilePath: logFile,
            listenAddr: listen,
            listenPort: port,
            authToken: token,
            envPairs: parsed
        )
    }

    private static func generateHex32() -> String {
        var bytes = [UInt8](repeating: 0, count: 16)
        let status = SecRandomCopyBytes(kSecRandomDefault, bytes.count, &bytes)
        if status == errSecSuccess {
            return bytes.map { String(format: "%02x", $0) }.joined()
        }
        return UUID().uuidString.replacingOccurrences(of: "-", with: "").lowercased()
    }

    private static func extractPort(fromListen raw: String) -> Int {
        let trimmed = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if let colonIdx = trimmed.lastIndex(of: ":") {
            let portStr = String(trimmed[trimmed.index(after: colonIdx)...])
            if let p = Int(portStr), p > 0 && p <= 65535 {
                return p
            }
        }
        return 8090
    }

    static func parseEnvFile(atPath path: String) -> [String: String] {
        guard let content = try? String(contentsOfFile: path, encoding: .utf8) else {
            return [:]
        }
        var out: [String: String] = [:]
        var isFirstLine = true
        for rawLine in content.components(separatedBy: .newlines) {
            var line = rawLine
            if isFirstLine {
                isFirstLine = false
                if line.hasPrefix("\u{feff}") {
                    line.removeFirst()
                }
            }
            var trimmed = line.trimmingCharacters(in: .whitespacesAndNewlines)
            if trimmed.isEmpty || trimmed.hasPrefix("#") {
                continue
            }
            if trimmed.hasPrefix("export ") || trimmed.hasPrefix("export\t") {
                trimmed = String(trimmed.dropFirst("export".count))
                    .trimmingCharacters(in: .whitespaces)
            }
            guard let eqIdx = trimmed.firstIndex(of: "=") else { continue }
            let key = String(trimmed[..<eqIdx]).trimmingCharacters(in: .whitespaces)
            guard !key.isEmpty else { continue }
            let rawVal = String(trimmed[trimmed.index(after: eqIdx)...])
            out[key] = parseEnvValue(rawVal)
        }
        return out
    }

    private static func parseEnvValue(_ raw: String) -> String {
        let s = raw.drop { $0 == " " || $0 == "\t" }
        guard let first = s.first else { return "" }
        if first == "'" {
            let rest = s.dropFirst()
            if let end = rest.firstIndex(of: "'") {
                return String(rest[..<end])
            }
            return String(rest).trimmingCharacters(in: .whitespaces)
        }
        if first == "\"" {
            var result = ""
            var iterator = s.dropFirst().makeIterator()
            while let c = iterator.next() {
                if c == "\\" {
                    if let next = iterator.next() {
                        switch next {
                        case "n": result.append("\n")
                        case "r": result.append("\r")
                        case "t": result.append("\t")
                        case "\"", "\\", "$": result.append(next)
                        default:
                            result.append("\\")
                            result.append(next)
                        }
                    }
                    continue
                }
                if c == "\"" {
                    return result
                }
                result.append(c)
            }
            return result
        }
        if first == "#" { return "" }
        let chars = Array(s)
        var cutIndex = chars.count
        for i in 1..<chars.count {
            if chars[i] == "#" && (chars[i - 1] == " " || chars[i - 1] == "\t") {
                cutIndex = i
                break
            }
        }
        return String(chars[..<cutIndex]).trimmingCharacters(in: .whitespaces)
    }
}

// MARK: - Server Supervision & LaunchAgent Controller

enum ServerSupervisionMode: Equatable {
    case appProcess
    case launchAgent
    case externalDaemon

    var label: String {
        switch self {
        case .appProcess: return "Background App"
        case .launchAgent: return "LaunchAgent"
        case .externalDaemon: return "Daemon Externo"
        }
    }
}

enum ServerState: Equatable {
    case starting
    case running(version: String, mode: ServerSupervisionMode)
    case error(String)
}

final class ServerController {
    static let launchAgentLabel = "io.openlitchi.server"

    private(set) var config: LitchiRuntimeConfig
    private(set) var state: ServerState = .starting {
        didSet {
            if oldValue != state {
                onStateChange?(state)
            }
        }
    }

    var onStateChange: ((ServerState) -> Void)?
    var onServerReady: ((URL) -> Void)?

    private var childProcess: Process?
    private var logFileHandle: FileHandle?
    private var healthTimer: Timer?
    private var isQuitting = false
    private var isRestarting = false
    private var notifiedInitialReady = false

    init() {
        self.config = LitchiRuntimeConfig.loadOrInitialize()
    }

    var launchAgentPlistPath: String {
        let home = FileManager.default.homeDirectoryForCurrentUser.path
        return (home as NSString).appendingPathComponent("Library/LaunchAgents/\(Self.launchAgentLabel).plist")
    }

    var isLaunchAgentInstalled: Bool {
        FileManager.default.fileExists(atPath: launchAgentPlistPath)
    }

    var bundledBinDir: String? {
        if let resURL = Bundle.main.resourceURL {
            let dir = resURL.appendingPathComponent("bin").path
            if FileManager.default.fileExists(atPath: dir) {
                return dir
            }
        }
        return nil
    }

    var serverBinaryPath: String? {
        let fm = FileManager.default
        if let dir = bundledBinDir {
            let p = (dir as NSString).appendingPathComponent("litchi-server")
            if fm.isExecutableFile(atPath: p) { return p }
        }
        let home = fm.homeDirectoryForCurrentUser.path
        let fallbacks = [
            (FileManager.default.currentDirectoryPath as NSString).appendingPathComponent("bin/litchi-server"),
            (home as NSString).appendingPathComponent(".local/bin/litchi-server"),
            "/opt/homebrew/bin/litchi-server",
            "/usr/local/bin/litchi-server",
        ]
        return fallbacks.first { fm.isExecutableFile(atPath: $0) }
    }

    var cliBinaryPath: String? {
        let fm = FileManager.default
        if let dir = bundledBinDir {
            let p = (dir as NSString).appendingPathComponent("litchi")
            if fm.isExecutableFile(atPath: p) { return p }
        }
        let home = fm.homeDirectoryForCurrentUser.path
        let fallbacks = [
            (FileManager.default.currentDirectoryPath as NSString).appendingPathComponent("bin/litchi"),
            (home as NSString).appendingPathComponent(".local/bin/litchi"),
            "/opt/homebrew/bin/litchi",
            "/usr/local/bin/litchi",
        ]
        return fallbacks.first { fm.isExecutableFile(atPath: $0) }
    }

    var autoLoginURL: URL {
        config.buildAutoLoginURL(serverBinaryPath: serverBinaryPath)
    }

    func start() {
        config = LitchiRuntimeConfig.loadOrInitialize()
        state = .starting

        if shouldAutoSyncInstalledLaunchAgent() {
            setLaunchAgentEnabled(true) { [weak self] _ in
                self?.startHealthTimer()
            }
            return
        }

        probeHealth { [weak self] healthy, version in
            guard let self = self else { return }
            if healthy {
                let mode: ServerSupervisionMode = self.isLaunchAgentRunning()
                    ? .launchAgent
                    : (self.childProcess?.isRunning == true ? .appProcess : .externalDaemon)
                self.markRunning(version: version, mode: mode)
            } else {
                self.spawnManagedProcess()
            }
        }

        startHealthTimer()
    }

    private func startHealthTimer() {
        healthTimer?.invalidate()
        healthTimer = Timer.scheduledTimer(withTimeInterval: 5.0, repeats: true) { [weak self] _ in
            self?.periodicHealthCheck()
        }
    }

    private func shouldAutoSyncInstalledLaunchAgent() -> Bool {
        guard isLaunchAgentInstalled,
              let serverBin = serverBinaryPath else {
            return false
        }
        let bundlePath = Bundle.main.bundlePath
        let homeApps = (FileManager.default.homeDirectoryForCurrentUser.path as NSString)
            .appendingPathComponent("Applications/")
        let isInstalledInApplications = bundlePath.hasPrefix("/Applications/") || bundlePath.hasPrefix(homeApps)
        guard isInstalledInApplications else {
            return false
        }
        guard let plistContent = try? String(contentsOfFile: launchAgentPlistPath, encoding: .utf8) else {
            return false
        }
        return !plistContent.contains(serverBin)
    }

    private func markRunning(version: String, mode: ServerSupervisionMode) {
        let cleanVer = version.isEmpty ? "online" : version
        state = .running(version: cleanVer, mode: mode)
        if !notifiedInitialReady {
            notifiedInitialReady = true
            onServerReady?(autoLoginURL)
        }
    }

    private func periodicHealthCheck() {
        guard !isQuitting && !isRestarting else { return }
        probeHealth { [weak self] healthy, version in
            guard let self = self, !self.isQuitting, !self.isRestarting else { return }
            if healthy {
                let mode: ServerSupervisionMode
                if self.childProcess?.isRunning == true {
                    mode = .appProcess
                } else if self.isLaunchAgentRunning() {
                    mode = .launchAgent
                } else {
                    mode = .externalDaemon
                }
                self.markRunning(version: version, mode: mode)
            } else if self.childProcess == nil && !self.isLaunchAgentRunning() {
                self.spawnManagedProcess()
            }
        }
    }

    private func spawnManagedProcess() {
        guard !isQuitting else { return }
        guard let binPath = serverBinaryPath else {
            state = .error("Binário litchi-server não encontrado no bundle do aplicativo.")
            return
        }

        if let existing = childProcess, existing.isRunning {
            return
        }

        state = .starting
        let fm = FileManager.default
        if !fm.fileExists(atPath: config.logFilePath) {
            fm.createFile(atPath: config.logFilePath, contents: nil, attributes: [.posixPermissions: 0o600])
        }
        try? logFileHandle?.close()
        logFileHandle = FileHandle(forWritingAtPath: config.logFilePath)
        _ = try? logFileHandle?.seekToEnd()

        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: binPath)
        proc.arguments = ["--data-dir", config.dataDir]
        proc.currentDirectoryURL = URL(fileURLWithPath: config.dataDir)

        var env = ProcessInfo.processInfo.environment
        let home = fm.homeDirectoryForCurrentUser.path
        env["HOME"] = home
        let binSearchPaths = [
            bundledBinDir,
            (home as NSString).appendingPathComponent(".local/bin"),
            "/opt/homebrew/bin",
            "/usr/local/bin",
            "/Applications/Tailscale.app/Contents/MacOS",
            "/usr/bin",
            "/bin",
            "/usr/sbin",
            "/sbin",
        ].compactMap { $0 }
        env["PATH"] = binSearchPaths.joined(separator: ":")

        for (k, v) in config.envPairs where env[k] == nil {
            env[k] = v
        }
        // Never auto-open external browser from managed background daemon
        env["LITCHI_OPEN"] = "false"
        proc.environment = env

        if let fh = logFileHandle {
            proc.standardOutput = fh
            proc.standardError = fh
        }

        proc.terminationHandler = { [weak self] terminated in
            DispatchQueue.main.async {
                guard let self = self else { return }
                if self.childProcess === terminated {
                    self.childProcess = nil
                }
                guard !self.isQuitting && !self.isRestarting else { return }
                // Check if another instance (e.g. LaunchAgent) took the port
                self.probeHealth { [weak self] healthy, version in
                    guard let self = self else { return }
                    if healthy {
                        let mode: ServerSupervisionMode = self.isLaunchAgentRunning() ? .launchAgent : .externalDaemon
                        self.markRunning(version: version, mode: mode)
                    } else {
                        self.state = .error("litchi-server encerrou (código \(terminated.terminationStatus)). Reiniciando…")
                        DispatchQueue.main.asyncAfter(deadline: .now() + 2.0) { [weak self] in
                            guard let self = self, !self.isQuitting, !self.isRestarting else { return }
                            self.spawnManagedProcess()
                        }
                    }
                }
            }
        }

        do {
            try proc.run()
            childProcess = proc
            waitForServerReady(attemptsLeft: 45)
        } catch {
            state = .error("Falha ao iniciar litchi-server: \(error.localizedDescription)")
        }
    }

    private func waitForServerReady(attemptsLeft: Int) {
        guard !isQuitting else { return }
        probeHealth { [weak self] healthy, version in
            guard let self = self, !self.isQuitting else { return }
            if healthy {
                let mode: ServerSupervisionMode = (self.childProcess?.isRunning == true)
                    ? .appProcess
                    : (self.isLaunchAgentRunning() ? .launchAgent : .externalDaemon)
                self.markRunning(version: version, mode: mode)
                return
            }
            if attemptsLeft <= 1 {
                self.state = .error(
                    "Servidor não respondeu em \(self.config.localBaseURL). Verifique \(self.config.logFilePath)."
                )
                return
            }
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.2) { [weak self] in
                self?.waitForServerReady(attemptsLeft: attemptsLeft - 1)
            }
        }
    }

    func restart(completion: ((Bool) -> Void)? = nil) {
        isRestarting = true
        config = LitchiRuntimeConfig.loadOrInitialize()
        state = .starting
        notifiedInitialReady = false

        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            guard let self = self else { return }
            if self.isLaunchAgentRunning() {
                let uid = getuid()
                _ = Self.runCommand("/bin/launchctl", ["kickstart", "-k", "gui/\(uid)/\(Self.launchAgentLabel)"])
            } else {
                self.stopChildProcessSync()
            }

            DispatchQueue.main.async {
                self.isRestarting = false
                if self.isLaunchAgentInstalled && self.isLaunchAgentRunning() {
                    self.waitForServerReady(attemptsLeft: 45)
                    completion?(true)
                } else {
                    self.spawnManagedProcess()
                    completion?(true)
                }
            }
        }
    }

    func setLaunchAgentEnabled(_ enabled: Bool, completion: @escaping (Result<Void, Error>) -> Void) {
        guard let serverBin = serverBinaryPath else {
            completion(.failure(NSError(
                domain: "OpenLitchi",
                code: 1,
                userInfo: [NSLocalizedDescriptionKey: "Binário litchi-server não encontrado."]
            )))
            return
        }

        isRestarting = true
        state = .starting

        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            guard let self = self else { return }
            let uid = getuid()
            let plistPath = self.launchAgentPlistPath
            let fm = FileManager.default

            if enabled {
                self.stopChildProcessSync()
                let agentsDir = (plistPath as NSString).deletingLastPathComponent
                try? fm.createDirectory(atPath: agentsDir, withIntermediateDirectories: true)

                let home = fm.homeDirectoryForCurrentUser.path
                let binDir = (serverBin as NSString).deletingLastPathComponent
                let pathVal = "\(binDir):\(home)/.local/bin:/opt/homebrew/bin:/usr/local/bin:/Applications/Tailscale.app/Contents/MacOS:/usr/bin:/bin:/usr/sbin:/sbin"

                let plistXML = """
                <?xml version="1.0" encoding="UTF-8"?>
                <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
                <plist version="1.0">
                <dict>
                  <key>Label</key>
                  <string>\(Self.launchAgentLabel)</string>
                  <key>ProgramArguments</key>
                  <array>
                    <string>/bin/sh</string>
                    <string>-c</string>
                    <string>set -a; [ -f "$HOME/.open-litchi/server.env" ] &amp;&amp; . "$HOME/.open-litchi/server.env"; set +a; exec "\(serverBin)"</string>
                  </array>
                  <key>EnvironmentVariables</key>
                  <dict>
                    <key>HOME</key>
                    <string>\(home)</string>
                    <key>PATH</key>
                    <string>\(pathVal)</string>
                  </dict>
                  <key>WorkingDirectory</key>
                  <string>\(self.config.dataDir)</string>
                  <key>RunAtLoad</key>
                  <true/>
                  <key>KeepAlive</key>
                  <true/>
                  <key>StandardOutPath</key>
                  <string>\(self.config.logFilePath)</string>
                  <key>StandardErrorPath</key>
                  <string>\(self.config.logFilePath)</string>
                </dict>
                </plist>
                """ + "\n"

                do {
                    try plistXML.write(toFile: plistPath, atomically: true, encoding: .utf8)
                } catch {
                    DispatchQueue.main.async {
                        self.isRestarting = false
                        completion(.failure(error))
                    }
                    return
                }

                _ = Self.runCommand("/bin/launchctl", ["bootout", "gui/\(uid)", plistPath])
                if Self.runCommand("/bin/launchctl", ["bootstrap", "gui/\(uid)", plistPath]) != 0 {
                    _ = Self.runCommand("/bin/launchctl", ["load", "-w", plistPath])
                }

                DispatchQueue.main.async {
                    self.isRestarting = false
                    self.notifiedInitialReady = false
                    self.waitForServerReady(attemptsLeft: 45)
                    completion(.success(()))
                }
            } else {
                _ = Self.runCommand("/bin/launchctl", ["bootout", "gui/\(uid)", plistPath])
                _ = Self.runCommand("/bin/launchctl", ["unload", plistPath])
                try? fm.removeItem(atPath: plistPath)

                DispatchQueue.main.async {
                    self.isRestarting = false
                    self.notifiedInitialReady = false
                    self.spawnManagedProcess()
                    completion(.success(()))
                }
            }
        }
    }

    func shutdownForAppQuit() {
        isQuitting = true
        healthTimer?.invalidate()
        healthTimer = nil
        stopChildProcessSync()
        try? logFileHandle?.close()
        logFileHandle = nil
    }

    private func stopChildProcessSync() {
        guard let proc = childProcess else { return }
        if proc.isRunning {
            proc.terminate()
            let deadline = Date().addingTimeInterval(3.0)
            while proc.isRunning && Date() < deadline {
                Thread.sleep(forTimeInterval: 0.05)
            }
            if proc.isRunning {
                kill(proc.processIdentifier, SIGKILL)
            }
        }
        childProcess = nil
    }

    private func isLaunchAgentRunning() -> Bool {
        let uid = getuid()
        return Self.runCommand("/bin/launchctl", ["print", "gui/\(uid)/\(Self.launchAgentLabel)"]) == 0
    }

    private func probeHealth(completion: @escaping (Bool, String) -> Void) {
        guard let url = URL(string: "\(config.localBaseURL)/api/v1/health") else {
            completion(false, "")
            return
        }
        var req = URLRequest(url: url)
        req.timeoutInterval = 1.2
        req.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData

        URLSession.shared.dataTask(with: req) { data, response, error in
            guard error == nil,
                  let http = response as? HTTPURLResponse,
                  http.statusCode == 200,
                  let data = data,
                  let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
                  (obj["ok"] as? Bool) == true else {
                DispatchQueue.main.async { completion(false, "") }
                return
            }
            let ver = (obj["version"] as? String) ?? ""
            DispatchQueue.main.async { completion(true, ver) }
        }.resume()
    }

    @discardableResult
    private static func runCommand(_ launchPath: String, _ arguments: [String]) -> Int32 {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: launchPath)
        proc.arguments = arguments
        proc.standardOutput = Pipe()
        proc.standardError = Pipe()
        do {
            try proc.run()
            proc.waitUntilExit()
            return proc.terminationStatus
        } catch {
            return -1
        }
    }
}

// MARK: - Secondary Window for Authenticated Previews / Artifacts

final class SecondaryPreviewWindowController: NSObject, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate {
    let window: NSWindow
    let webView: WKWebView
    private var currentURL: URL?
    var onClose: ((SecondaryPreviewWindowController) -> Void)?

    init(configuration: WKWebViewConfiguration, initialURL: URL?) {
        let contentRect = NSRect(x: 0, y: 0, width: 1120, height: 760)
        self.webView = WKWebView(frame: contentRect, configuration: configuration)
        self.webView.autoresizingMask = [.width, .height]
        if #available(macOS 13.3, *) {
            self.webView.isInspectable = true
        }

        self.window = NSWindow(
            contentRect: contentRect,
            styleMask: [.titled, .closable, .miniaturizable, .resizable],
            backing: .buffered,
            defer: false
        )
        self.window.title = initialURL?.path ?? "Open Litchi Preview"
        self.window.minSize = NSSize(width: 640, height: 420)
        self.window.backgroundColor = NSColor(calibratedRed: 0.051, green: 0.055, blue: 0.067, alpha: 1.0)
        self.window.isReleasedWhenClosed = false
        self.window.contentView = self.webView
        self.currentURL = initialURL

        super.init()

        self.window.delegate = self
        self.webView.navigationDelegate = self
        self.webView.uiDelegate = self
        self.window.center()

        let openBrowserBtn = NSButton(
            title: "Abrir no Navegador",
            target: self,
            action: #selector(openCurrentInBrowser)
        )
        openBrowserBtn.bezelStyle = .texturedRounded
        openBrowserBtn.controlSize = .small

        let accessory = NSTitlebarAccessoryViewController()
        let container = NSView(frame: NSRect(x: 0, y: 0, width: 148, height: 28))
        openBrowserBtn.frame = NSRect(x: 4, y: 3, width: 136, height: 22)
        container.addSubview(openBrowserBtn)
        accessory.view = container
        accessory.layoutAttribute = .right
        self.window.addTitlebarAccessoryViewController(accessory)

        if let url = initialURL {
            self.webView.load(URLRequest(url: url))
        }
    }

    @objc private func openCurrentInBrowser() {
        if let url = webView.url ?? currentURL {
            NSWorkspace.shared.open(url)
        }
    }

    func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
        currentURL = webView.url
        if let title = webView.title, !title.isEmpty {
            window.title = title
        } else if let url = webView.url {
            window.title = url.absoluteString
        }
    }

    func webView(
        _ webView: WKWebView,
        createWebViewWith configuration: WKWebViewConfiguration,
        for navigationAction: WKNavigationAction,
        windowFeatures: WKWindowFeatures
    ) -> WKWebView? {
        if let url = navigationAction.request.url {
            NSWorkspace.shared.open(url)
        }
        return nil
    }

    func windowWillClose(_ notification: Notification) {
        onClose?(self)
    }
}

// MARK: - Main Application Delegate

final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate, WKDownloadDelegate {
    private let server = ServerController()
    private var mainWindow: NSWindow!
    private var webView: WKWebView!
    private var statusItem: NSStatusItem!
    private var statusMenuHeaderItem: NSMenuItem!
    private var launchAgentMenuItem: NSMenuItem!
    private var secondaryWindows: [SecondaryPreviewWindowController] = []
    private var downloadDestinations: [ObjectIdentifier: URL] = [:]
    private var hasLoadedControlTower = false

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.regular)

        setupMainMenu()
        setupStatusItem()
        setupMainWindow()

        server.onStateChange = { [weak self] newState in
            self?.handleServerStateChange(newState)
        }
        server.onServerReady = { [weak self] loginURL in
            self?.loadControlTower(url: loginURL)
        }

        renderLoadingScreen(message: "Iniciando Open Litchi Control Tower…", errorDetail: nil)
        showMainWindow()
        server.start()
    }

    func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool {
        // Keep litchi-server and Menu Bar icon alive when closing the window!
        return false
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        if !flag {
            showMainWindow()
        } else {
            mainWindow.makeKeyAndOrderFront(nil)
        }
        return true
    }

    func applicationWillTerminate(_ notification: Notification) {
        server.shutdownForAppQuit()
    }

    // MARK: - Window & WebView

    private func setupMainWindow() {
        let config = WKWebViewConfiguration()
        config.websiteDataStore = .default()
        config.preferences.setValue(true, forKey: "developerExtrasEnabled")

        let initialRect = NSRect(x: 0, y: 0, width: 1360, height: 860)
        webView = WKWebView(frame: initialRect, configuration: config)
        webView.autoresizingMask = [.width, .height]
        webView.navigationDelegate = self
        webView.uiDelegate = self
        webView.setValue(false, forKey: "drawsBackground")
        if #available(macOS 13.3, *) {
            webView.isInspectable = true
        }

        mainWindow = NSWindow(
            contentRect: initialRect,
            styleMask: [.titled, .closable, .miniaturizable, .resizable],
            backing: .buffered,
            defer: false
        )
        mainWindow.title = "Open Litchi"
        mainWindow.minSize = NSSize(width: 960, height: 620)
        mainWindow.backgroundColor = NSColor(calibratedRed: 0.051, green: 0.055, blue: 0.067, alpha: 1.0)
        mainWindow.isReleasedWhenClosed = false
        mainWindow.delegate = self
        mainWindow.contentView = webView
        mainWindow.collectionBehavior = [.fullScreenPrimary]

        if !mainWindow.setFrameUsingName("OpenLitchiMainWindow") {
            mainWindow.center()
        }
        mainWindow.setFrameAutosaveName("OpenLitchiMainWindow")
    }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        if sender === mainWindow {
            // Hide main window instead of destroying live WebView / terminal sessions
            mainWindow.orderOut(nil)
            return false
        }
        return true
    }

    private func loadControlTower(url: URL) {
        hasLoadedControlTower = true
        webView.load(URLRequest(url: url))
    }

    private func renderLoadingScreen(message: String, errorDetail: String?) {
        let escapedMsg = Self.escapeHTML(message)
        let errorBlock: String
        if let err = errorDetail {
            let escapedErr = Self.escapeHTML(err)
            errorBlock = """
            <div class="err">\(escapedErr)</div>
            """
        } else {
            errorBlock = ""
        }

        let html = """
        <!doctype html>
        <html lang="pt-BR">
        <head>
          <meta charset="utf-8" />
          <style>
            * { box-sizing: border-box; }
            html, body {
              margin: 0; padding: 0; height: 100%;
              background: #0D0E11; color: #F2F4F8;
              font-family: -apple-system, BlinkMacSystemFont, "Inter", sans-serif;
              -webkit-font-smoothing: antialiased;
              user-select: none;
            }
            .wrap {
              display: flex; flex-direction: column;
              align-items: center; justify-content: center;
              height: 100%; gap: 16px; padding: 32px; text-align: center;
            }
            .mark {
              width: 52px; height: 52px; border-radius: 14px;
              background: rgba(232, 93, 117, 0.12);
              border: 1px solid rgba(232, 93, 117, 0.30);
              display: flex; align-items: center; justify-content: center;
              animation: pulse 1.8s ease-in-out infinite;
            }
            @keyframes pulse {
              0%, 100% { transform: scale(1); opacity: 0.92; }
              50% { transform: scale(1.05); opacity: 1; }
            }
            .title { font-size: 14px; font-weight: 500; color: #F2F4F8; }
            .sub { font-size: 12px; color: #9CA3B2; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
            .err {
              margin-top: 6px; max-width: 520px; padding: 10px 14px;
              border-radius: 8px; background: rgba(229, 72, 77, 0.14);
              border: 1px solid rgba(229, 72, 77, 0.35);
              color: #F28B8E; font-size: 12px; line-height: 1.45;
            }
          </style>
        </head>
        <body>
          <div class="wrap">
            <div class="mark">
              <svg width="26" height="26" viewBox="0 0 24 24" fill="none">
                <path d="M12 3.2L19.2 8.2V15.8L12 20.8L4.8 15.8V8.2L12 3.2Z" stroke="#E85D75" stroke-width="1.9" stroke-linejoin="round"/>
                <circle cx="12" cy="12" r="2.75" fill="#E85D75"/>
              </svg>
            </div>
            <div class="title">\(escapedMsg)</div>
            <div class="sub">\(Self.escapeHTML(server.config.localBaseURL))</div>
            \(errorBlock)
          </div>
        </body>
        </html>
        """
        webView.loadHTMLString(html, baseURL: nil)
    }

    private static func escapeHTML(_ text: String) -> String {
        text
            .replacingOccurrences(of: "&", with: "&amp;")
            .replacingOccurrences(of: "<", with: "&lt;")
            .replacingOccurrences(of: ">", with: "&gt;")
            .replacingOccurrences(of: "\"", with: "&quot;")
    }

    // MARK: - Menu Bar Status Item

    private func setupStatusItem() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        if let button = statusItem.button {
            button.image = Self.makeStatusBarTemplateIcon()
            button.image?.isTemplate = true
            button.toolTip = "Open Litchi"
        }

        let menu = NSMenu()

        statusMenuHeaderItem = NSMenuItem(title: "Open Litchi · Iniciando…", action: nil, keyEquivalent: "")
        statusMenuHeaderItem.isEnabled = false
        menu.addItem(statusMenuHeaderItem)

        menu.addItem(.separator())

        let openItem = NSMenuItem(title: "Abrir Control Tower", action: #selector(showMainWindow), keyEquivalent: "o")
        openItem.target = self
        menu.addItem(openItem)

        let reloadItem = NSMenuItem(title: "Recarregar Interface", action: #selector(reloadControlTower), keyEquivalent: "r")
        reloadItem.target = self
        menu.addItem(reloadItem)

        menu.addItem(.separator())

        let openBrowserItem = NSMenuItem(title: "Abrir no Navegador Padrão", action: #selector(openInDefaultBrowser), keyEquivalent: "")
        openBrowserItem.target = self
        menu.addItem(openBrowserItem)

        let copyLoginItem = NSMenuItem(title: "Copiar Link de Auto-Login", action: #selector(copyAutoLoginLink), keyEquivalent: "")
        copyLoginItem.target = self
        menu.addItem(copyLoginItem)

        menu.addItem(.separator())

        launchAgentMenuItem = NSMenuItem(
            title: "Manter Servidor Ativo no Login (LaunchAgent)",
            action: #selector(toggleLaunchAgent),
            keyEquivalent: ""
        )
        launchAgentMenuItem.target = self
        launchAgentMenuItem.state = server.isLaunchAgentInstalled ? .on : .off
        menu.addItem(launchAgentMenuItem)

        let restartItem = NSMenuItem(title: "Reiniciar Servidor", action: #selector(restartServerAction), keyEquivalent: "")
        restartItem.target = self
        menu.addItem(restartItem)

        let installCLIItem = NSMenuItem(title: "Instalar CLI 'litchi' no Terminal…", action: #selector(installCLIToPathAction), keyEquivalent: "")
        installCLIItem.target = self
        menu.addItem(installCLIItem)

        menu.addItem(.separator())

        let logsItem = NSMenuItem(title: "Ver Logs do Servidor", action: #selector(openServerLogs), keyEquivalent: "")
        logsItem.target = self
        menu.addItem(logsItem)

        let dataDirItem = NSMenuItem(title: "Abrir Pasta ~/.open-litchi", action: #selector(openDataDirectory), keyEquivalent: "")
        dataDirItem.target = self
        menu.addItem(dataDirItem)

        menu.addItem(.separator())

        let quitItem = NSMenuItem(title: "Encerrar Open Litchi", action: #selector(quitApp), keyEquivalent: "q")
        quitItem.target = self
        menu.addItem(quitItem)

        statusItem.menu = menu
    }

    private static func makeStatusBarTemplateIcon() -> NSImage {
        let size = NSSize(width: 18, height: 18)
        let img = NSImage(size: size, flipped: false) { rect in
            let center = CGPoint(x: rect.midX, y: rect.midY)
            let r: CGFloat = 7.1
            let path = NSBezierPath()
            let angles: [CGFloat] = [90, 30, -30, -90, -150, 150].map { $0 * .pi / 180.0 }
            for (i, a) in angles.enumerated() {
                let pt = NSPoint(x: center.x + r * cos(a), y: center.y + r * sin(a))
                if i == 0 {
                    path.move(to: pt)
                } else {
                    path.line(to: pt)
                }
            }
            path.close()
            path.lineWidth = 1.55
            path.lineJoinStyle = .round
            NSColor.black.setStroke()
            path.stroke()

            let dotR: CGFloat = 2.1
            let dotRect = NSRect(x: center.x - dotR, y: center.y - dotR, width: dotR * 2, height: dotR * 2)
            NSColor.black.setFill()
            NSBezierPath(ovalIn: dotRect).fill()
            return true
        }
        img.isTemplate = true
        return img
    }

    private func handleServerStateChange(_ state: ServerState) {
        launchAgentMenuItem?.state = server.isLaunchAgentInstalled ? .on : .off

        switch state {
        case .starting:
            statusMenuHeaderItem?.title = "● Servidor iniciando (:\(server.config.listenPort))…"
            statusItem.button?.toolTip = "Open Litchi — Iniciando servidor…"
        case .running(let version, let mode):
            statusMenuHeaderItem?.title = "● Online · \(version) (:\(server.config.listenPort) · \(mode.label))"
            statusItem.button?.toolTip = "Open Litchi — Online (\(version))"
        case .error(let msg):
            statusMenuHeaderItem?.title = "● Erro no servidor (:\(server.config.listenPort))"
            statusItem.button?.toolTip = "Open Litchi — \(msg)"
            if !hasLoadedControlTower {
                renderLoadingScreen(message: "Não foi possível iniciar o servidor local", errorDetail: msg)
            }
        }
    }

    // MARK: - Main macOS Menu Bar

    private func setupMainMenu() {
        let mainMenu = NSMenu()

        // 1. App Menu
        let appMenuItem = NSMenuItem()
        mainMenu.addItem(appMenuItem)
        let appMenu = NSMenu()
        appMenuItem.submenu = appMenu

        appMenu.addItem(withTitle: "Sobre o Open Litchi", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        appMenu.addItem(.separator())

        let hideItem = NSMenuItem(title: "Ocultar Open Litchi", action: #selector(NSApplication.hide(_:)), keyEquivalent: "h")
        appMenu.addItem(hideItem)

        let hideOthersItem = NSMenuItem(title: "Ocultar Outros", action: #selector(NSApplication.hideOtherApplications(_:)), keyEquivalent: "h")
        hideOthersItem.keyEquivalentModifierMask = [.command, .option]
        appMenu.addItem(hideOthersItem)

        appMenu.addItem(withTitle: "Mostrar Todos", action: #selector(NSApplication.unhideAllApplications(_:)), keyEquivalent: "")
        appMenu.addItem(.separator())

        let quitItem = NSMenuItem(title: "Encerrar Open Litchi", action: #selector(quitApp), keyEquivalent: "q")
        quitItem.target = self
        appMenu.addItem(quitItem)

        // 2. File Menu
        let fileMenuItem = NSMenuItem()
        mainMenu.addItem(fileMenuItem)
        let fileMenu = NSMenu(title: "Arquivo")
        fileMenuItem.submenu = fileMenu

        let openWindowItem = NSMenuItem(title: "Mostrar Control Tower", action: #selector(showMainWindow), keyEquivalent: "o")
        openWindowItem.target = self
        fileMenu.addItem(openWindowItem)

        let openBrowserItem = NSMenuItem(title: "Abrir no Navegador Padrão", action: #selector(openInDefaultBrowser), keyEquivalent: "b")
        openBrowserItem.keyEquivalentModifierMask = [.command, .shift]
        openBrowserItem.target = self
        fileMenu.addItem(openBrowserItem)

        fileMenu.addItem(.separator())
        fileMenu.addItem(withTitle: "Fechar Janela", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")

        // 3. Edit Menu (required for Cmd+C/V/X/A/Z in WKWebView & xterm.js)
        let editMenuItem = NSMenuItem()
        mainMenu.addItem(editMenuItem)
        let editMenu = NSMenu(title: "Editar")
        editMenuItem.submenu = editMenu

        editMenu.addItem(withTitle: "Desfazer", action: Selector(("undo:")), keyEquivalent: "z")
        let redoItem = NSMenuItem(title: "Refazer", action: Selector(("redo:")), keyEquivalent: "Z")
        redoItem.keyEquivalentModifierMask = [.command, .shift]
        editMenu.addItem(redoItem)
        editMenu.addItem(.separator())
        editMenu.addItem(withTitle: "Recortar", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        editMenu.addItem(withTitle: "Copiar", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        editMenu.addItem(withTitle: "Colar", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        editMenu.addItem(withTitle: "Selecionar Tudo", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")

        // 4. View Menu
        let viewMenuItem = NSMenuItem()
        mainMenu.addItem(viewMenuItem)
        let viewMenu = NSMenu(title: "Visualizar")
        viewMenuItem.submenu = viewMenu

        let reloadItem = NSMenuItem(title: "Recarregar", action: #selector(reloadControlTower), keyEquivalent: "r")
        reloadItem.target = self
        viewMenu.addItem(reloadItem)

        viewMenu.addItem(.separator())

        let zoomIn = NSMenuItem(title: "Aumentar Zoom", action: #selector(zoomInAction), keyEquivalent: "+")
        zoomIn.target = self
        viewMenu.addItem(zoomIn)

        let zoomOut = NSMenuItem(title: "Diminuir Zoom", action: #selector(zoomOutAction), keyEquivalent: "-")
        zoomOut.target = self
        viewMenu.addItem(zoomOut)

        let zoomReset = NSMenuItem(title: "Tamanho Real", action: #selector(zoomResetAction), keyEquivalent: "0")
        zoomReset.target = self
        viewMenu.addItem(zoomReset)

        viewMenu.addItem(.separator())
        let fullScreenItem = NSMenuItem(title: "Alternar Tela Cheia", action: #selector(NSWindow.toggleFullScreen(_:)), keyEquivalent: "f")
        fullScreenItem.keyEquivalentModifierMask = [.command, .control]
        viewMenu.addItem(fullScreenItem)

        // 5. Server Menu
        let serverMenuItem = NSMenuItem()
        mainMenu.addItem(serverMenuItem)
        let serverMenu = NSMenu(title: "Servidor")
        serverMenuItem.submenu = serverMenu

        let restartItem = NSMenuItem(title: "Reiniciar litchi-server", action: #selector(restartServerAction), keyEquivalent: "")
        restartItem.target = self
        serverMenu.addItem(restartItem)

        let copyLinkItem = NSMenuItem(title: "Copiar Link de Auto-Login", action: #selector(copyAutoLoginLink), keyEquivalent: "C")
        copyLinkItem.keyEquivalentModifierMask = [.command, .shift]
        copyLinkItem.target = self
        serverMenu.addItem(copyLinkItem)

        let installCLI = NSMenuItem(title: "Instalar CLI 'litchi' no Terminal…", action: #selector(installCLIToPathAction), keyEquivalent: "")
        installCLI.target = self
        serverMenu.addItem(installCLI)

        serverMenu.addItem(.separator())

        let logsItem = NSMenuItem(title: "Ver Logs (~/.open-litchi/server.log)", action: #selector(openServerLogs), keyEquivalent: "")
        logsItem.target = self
        serverMenu.addItem(logsItem)

        let folderItem = NSMenuItem(title: "Abrir Pasta de Dados (~/.open-litchi)", action: #selector(openDataDirectory), keyEquivalent: "")
        folderItem.target = self
        serverMenu.addItem(folderItem)

        // 6. Window Menu
        let windowMenuItem = NSMenuItem()
        mainMenu.addItem(windowMenuItem)
        let windowMenu = NSMenu(title: "Janela")
        windowMenuItem.submenu = windowMenu
        windowMenu.addItem(withTitle: "Minimizar", action: #selector(NSWindow.performMiniaturize(_:)), keyEquivalent: "m")
        windowMenu.addItem(withTitle: "Zoom", action: #selector(NSWindow.performZoom(_:)), keyEquivalent: "")
        windowMenu.addItem(.separator())
        windowMenu.addItem(withTitle: "Trazer Todas para a Frente", action: #selector(NSApplication.arrangeInFront(_:)), keyEquivalent: "")

        NSApp.mainMenu = mainMenu
        NSApp.windowsMenu = windowMenu
    }

    // MARK: - Actions

    @objc private func showMainWindow() {
        mainWindow.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc private func reloadControlTower() {
        if hasLoadedControlTower {
            webView.reload()
        } else {
            loadControlTower(url: server.autoLoginURL)
        }
    }

    @objc private func zoomInAction() {
        webView.pageZoom = min(2.5, webView.pageZoom + 0.1)
    }

    @objc private func zoomOutAction() {
        webView.pageZoom = max(0.6, webView.pageZoom - 0.1)
    }

    @objc private func zoomResetAction() {
        webView.pageZoom = 1.0
    }

    @objc private func openInDefaultBrowser() {
        NSWorkspace.shared.open(server.autoLoginURL)
    }

    @objc private func copyAutoLoginLink() {
        let pb = NSPasteboard.general
        pb.clearContents()
        pb.setString(server.autoLoginURL.absoluteString, forType: .string)
    }

    @objc private func restartServerAction() {
        hasLoadedControlTower = false
        renderLoadingScreen(message: "Reiniciando litchi-server…", errorDetail: nil)
        server.restart()
    }

    @objc private func toggleLaunchAgent() {
        let targetState = !server.isLaunchAgentInstalled
        server.setLaunchAgentEnabled(targetState) { [weak self] result in
            guard let self = self else { return }
            self.launchAgentMenuItem?.state = self.server.isLaunchAgentInstalled ? .on : .off
            if case .failure(let err) = result {
                let alert = NSAlert()
                alert.alertStyle = .warning
                alert.messageText = "Falha ao atualizar o LaunchAgent"
                alert.informativeText = err.localizedDescription
                alert.runModal()
            }
        }
    }

    @objc private func installCLIToPathAction() {
        let fm = FileManager.default
        guard let cliSrc = server.cliBinaryPath else {
            let alert = NSAlert()
            alert.alertStyle = .warning
            alert.messageText = "Binário 'litchi' não encontrado no pacote do app."
            alert.runModal()
            return
        }

        let targetDir: String
        if fm.isWritableFile(atPath: "/usr/local/bin") {
            targetDir = "/usr/local/bin"
        } else {
            targetDir = (fm.homeDirectoryForCurrentUser.path as NSString).appendingPathComponent(".local/bin")
            try? fm.createDirectory(atPath: targetDir, withIntermediateDirectories: true)
        }

        let cliDest = (targetDir as NSString).appendingPathComponent("litchi")
        do {
            if fm.fileExists(atPath: cliDest) || (try? fm.attributesOfItem(atPath: cliDest)) != nil {
                try fm.removeItem(atPath: cliDest)
            }
            try fm.createSymbolicLink(atPath: cliDest, withDestinationPath: cliSrc)

            if let srvSrc = server.serverBinaryPath {
                let srvDest = (targetDir as NSString).appendingPathComponent("litchi-server")
                if fm.fileExists(atPath: srvDest) || (try? fm.attributesOfItem(atPath: srvDest)) != nil {
                    try? fm.removeItem(atPath: srvDest)
                }
                try? fm.createSymbolicLink(atPath: srvDest, withDestinationPath: srvSrc)
            }

            let alert = NSAlert()
            alert.alertStyle = .informational
            alert.messageText = "CLI instalado com sucesso"
            alert.informativeText = "Link criado em \(cliDest).\n\nAgora você pode usar `litchi ssh <env>` diretamente no terminal ou no Remote-SSH do seu editor."
            alert.runModal()
        } catch {
            let alert = NSAlert()
            alert.alertStyle = .warning
            alert.messageText = "Não foi possível instalar o CLI em \(cliDest)"
            alert.informativeText = error.localizedDescription
            alert.runModal()
        }
    }

    @objc private func openServerLogs() {
        let logURL = URL(fileURLWithPath: server.config.logFilePath)
        if !FileManager.default.fileExists(atPath: logURL.path) {
            FileManager.default.createFile(atPath: logURL.path, contents: nil)
        }
        NSWorkspace.shared.open(logURL)
    }

    @objc private func openDataDirectory() {
        let dirURL = URL(fileURLWithPath: server.config.dataDir, isDirectory: true)
        NSWorkspace.shared.open(dirURL)
    }

    @objc private func quitApp() {
        NSApp.terminate(nil)
    }

    // MARK: - WKNavigationDelegate & WKUIDelegate

    private func isLocalServerURL(_ url: URL) -> Bool {
        guard let host = url.host?.lowercased() else { return false }
        let isLocalHost = (host == "127.0.0.1" || host == "localhost")
        let port = url.port ?? (url.scheme == "https" ? 443 : 80)
        return isLocalHost && port == server.config.listenPort
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor navigationAction: WKNavigationAction,
        preferences: WKWebpagePreferences,
        decisionHandler: @escaping (WKNavigationActionPolicy, WKWebpagePreferences) -> Void
    ) {
        if navigationAction.shouldPerformDownload {
            decisionHandler(.download, preferences)
            return
        }

        if let url = navigationAction.request.url,
           let scheme = url.scheme?.lowercased(),
           (scheme == "http" || scheme == "https") {
            if navigationAction.targetFrame?.isMainFrame == true && !isLocalServerURL(url) {
                NSWorkspace.shared.open(url)
                decisionHandler(.cancel, preferences)
                return
            }
        }

        decisionHandler(.allow, preferences)
    }

    func webView(
        _ webView: WKWebView,
        decidePolicyFor navigationResponse: WKNavigationResponse,
        decisionHandler: @escaping (WKNavigationResponsePolicy) -> Void
    ) {
        if let http = navigationResponse.response as? HTTPURLResponse,
           let disp = http.value(forHTTPHeaderField: "Content-Disposition"),
           disp.lowercased().contains("attachment") {
            decisionHandler(.download)
            return
        }
        if !navigationResponse.canShowMIMEType {
            decisionHandler(.download)
            return
        }
        decisionHandler(.allow)
    }

    func webView(
        _ webView: WKWebView,
        createWebViewWith configuration: WKWebViewConfiguration,
        for navigationAction: WKNavigationAction,
        windowFeatures: WKWindowFeatures
    ) -> WKWebView? {
        guard let url = navigationAction.request.url else {
            return nil
        }

        // Same-origin previews (/preview/...) and authenticated artifact views share cookies inside a secondary app window
        if isLocalServerURL(url) {
            let ctrl = SecondaryPreviewWindowController(configuration: configuration, initialURL: url)
            ctrl.onClose = { [weak self] closed in
                self?.secondaryWindows.removeAll { $0 === closed }
            }
            secondaryWindows.append(ctrl)
            ctrl.window.makeKeyAndOrderFront(nil)
            return nil
        }

        // External links (GitHub, signed wildcard preview URLs, docs) open in the default macOS browser
        NSWorkspace.shared.open(url)
        return nil
    }

    func webView(
        _ webView: WKWebView,
        runOpenPanelWith parameters: WKOpenPanelParameters,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping ([URL]?) -> Void
    ) {
        let panel = NSOpenPanel()
        panel.allowsMultipleSelection = parameters.allowsMultipleSelection
        panel.canChooseDirectories = parameters.allowsDirectories
        panel.canChooseFiles = true
        panel.beginSheetModal(for: mainWindow) { response in
            completionHandler(response == .OK ? panel.urls : nil)
        }
    }

    func webView(
        _ webView: WKWebView,
        runJavaScriptAlertPanelWithMessage message: String,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping () -> Void
    ) {
        let alert = NSAlert()
        alert.messageText = "Open Litchi"
        alert.informativeText = message
        alert.addButton(withTitle: "OK")
        alert.beginSheetModal(for: mainWindow) { _ in completionHandler() }
    }

    func webView(
        _ webView: WKWebView,
        runJavaScriptConfirmPanelWithMessage message: String,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping (Bool) -> Void
    ) {
        let alert = NSAlert()
        alert.messageText = "Confirmar"
        alert.informativeText = message
        alert.addButton(withTitle: "Confirmar")
        alert.addButton(withTitle: "Cancelar")
        alert.beginSheetModal(for: mainWindow) { resp in
            completionHandler(resp == .alertFirstButtonReturn)
        }
    }

    func webView(
        _ webView: WKWebView,
        runJavaScriptTextInputPanelWithPrompt prompt: String,
        defaultText: String?,
        initiatedByFrame frame: WKFrameInfo,
        completionHandler: @escaping (String?) -> Void
    ) {
        let alert = NSAlert()
        alert.messageText = prompt
        let input = NSTextField(frame: NSRect(x: 0, y: 0, width: 280, height: 24))
        input.stringValue = defaultText ?? ""
        alert.accessoryView = input
        alert.addButton(withTitle: "OK")
        alert.addButton(withTitle: "Cancelar")
        alert.beginSheetModal(for: mainWindow) { resp in
            completionHandler(resp == .alertFirstButtonReturn ? input.stringValue : nil)
        }
    }

    // MARK: - Downloads

    func webView(_ webView: WKWebView, navigationAction: WKNavigationAction, didBecome download: WKDownload) {
        download.delegate = self
    }

    func webView(_ webView: WKWebView, navigationResponse: WKNavigationResponse, didBecome download: WKDownload) {
        download.delegate = self
    }

    func download(
        _ download: WKDownload,
        decideDestinationUsing response: URLResponse,
        suggestedFilename: String,
        completionHandler: @escaping (URL?) -> Void
    ) {
        let savePanel = NSSavePanel()
        savePanel.nameFieldStringValue = suggestedFilename
        savePanel.canCreateDirectories = true
        savePanel.beginSheetModal(for: mainWindow) { [weak self] res in
            guard res == .OK, let dest = savePanel.url else {
                completionHandler(nil)
                return
            }
            try? FileManager.default.removeItem(at: dest)
            self?.downloadDestinations[ObjectIdentifier(download)] = dest
            completionHandler(dest)
        }
    }

    func downloadDidFinish(_ download: WKDownload) {
        if let dest = downloadDestinations.removeValue(forKey: ObjectIdentifier(download)) {
            NSWorkspace.shared.activateFileViewerSelecting([dest])
        }
    }

    func download(_ download: WKDownload, didFailWithError error: Error, resumeData: Data?) {
        downloadDestinations.removeValue(forKey: ObjectIdentifier(download))
    }
}

// MARK: - Entry Point

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.run()
