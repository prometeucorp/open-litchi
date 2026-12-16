import AppKit
import CryptoKit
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
    private var cachedBundledIdentity: (version: String, commit: String)?
    private var didCheckBundledIdentity = false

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
            (home as NSString).appendingPathComponent(".homebrew/bin/litchi-server"),
            (home as NSString).appendingPathComponent("homebrew/bin/litchi-server"),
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
            (home as NSString).appendingPathComponent(".homebrew/bin/litchi"),
            (home as NSString).appendingPathComponent("homebrew/bin/litchi"),
            "/opt/homebrew/bin/litchi",
            "/usr/local/bin/litchi",
        ]
        return fallbacks.first { fm.isExecutableFile(atPath: $0) }
    }

    private static func buildServerSearchPath(
        home: String,
        primaryBinDir: String?,
        inheritedPath: String? = nil,
        configuredPath: String? = nil
    ) -> String {
        var candidates: [String] = []
        if let primary = primaryBinDir, !primary.isEmpty {
            candidates.append(primary)
        }
        if let cfgPath = configuredPath, !cfgPath.isEmpty {
            candidates.append(contentsOf: cfgPath.split(separator: ":").map(String.init))
        }
        candidates.append(contentsOf: [
            (home as NSString).appendingPathComponent(".local/bin"),
            (home as NSString).appendingPathComponent(".homebrew/bin"),
            (home as NSString).appendingPathComponent("homebrew/bin"),
            (home as NSString).appendingPathComponent(".bun/bin"),
            (home as NSString).appendingPathComponent(".cargo/bin"),
            (home as NSString).appendingPathComponent("go/bin"),
            "/opt/homebrew/bin",
            "/usr/local/bin",
        ])
        if let inherited = inheritedPath, !inherited.isEmpty {
            candidates.append(contentsOf: inherited.split(separator: ":").map(String.init))
        }
        candidates.append(contentsOf: [
            "/Applications/Tailscale.app/Contents/MacOS",
            "/usr/bin",
            "/bin",
            "/usr/sbin",
            "/sbin",
        ])

        var seen = Set<String>()
        var unique: [String] = []
        for entry in candidates {
            let trimmed = entry.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !trimmed.isEmpty, !seen.contains(trimmed) else { continue }
            seen.insert(trimmed)
            unique.append(trimmed)
        }
        return unique.joined(separator: ":")
    }

    var autoLoginURL: URL {
        config.buildAutoLoginURL(serverBinaryPath: serverBinaryPath)
    }

    private func bundledServerIdentity() -> (version: String, commit: String)? {
        if didCheckBundledIdentity {
            return cachedBundledIdentity
        }
        didCheckBundledIdentity = true
        guard let dir = bundledBinDir else { return nil }
        let bin = (dir as NSString).appendingPathComponent("litchi-server")
        guard FileManager.default.isExecutableFile(atPath: bin) else { return nil }

        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: bin)
        proc.arguments = ["--version"]
        let outPipe = Pipe()
        proc.standardOutput = outPipe
        proc.standardError = Pipe()
        do {
            try proc.run()
            let data = outPipe.fileHandleForReading.readDataToEndOfFile()
            proc.waitUntilExit()
            guard proc.terminationStatus == 0,
                  let raw = String(data: data, encoding: .utf8)?
                      .trimmingCharacters(in: .whitespacesAndNewlines),
                  !raw.isEmpty else {
                return nil
            }
            // Format: "v0.4.1 (commit c5d209a, built ...)"
            let verPart = raw.split(separator: " ").first.map(String.init) ?? ""
            var commitPart = ""
            if let range = raw.range(of: "commit ") {
                let after = raw[range.upperBound...]
                commitPart = after.split { $0 == "," || $0 == ")" || $0 == " " }.first.map(String.init) ?? ""
            }
            let identity = (version: verPart, commit: commitPart)
            cachedBundledIdentity = identity
            return identity
        } catch {
            return nil
        }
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

        probeHealth { [weak self] healthy, version, commit in
            guard let self = self else { return }
            if healthy {
                let launchAgentActive = self.isLaunchAgentRunning()
                if launchAgentActive,
                   self.isLaunchAgentInstalled,
                   let serverBin = self.serverBinaryPath,
                   self.launchAgentPlistMentionsServerBinary(serverBin),
                   let bundled = self.bundledServerIdentity(),
                   ((!bundled.version.isEmpty && bundled.version != version) ||
                    (!bundled.commit.isEmpty && !commit.isEmpty && bundled.commit != commit)) {
                    // Bundled litchi-server was upgraded in-place; restart LaunchAgent so new server & Web UI load.
                    self.restart()
                    return
                }
                let mode: ServerSupervisionMode = launchAgentActive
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

    private func launchAgentPlistMentionsServerBinary(_ serverBin: String) -> Bool {
        if let data = try? Data(contentsOf: URL(fileURLWithPath: launchAgentPlistPath)),
           let plist = try? PropertyListSerialization.propertyList(from: data, options: [], format: nil) as? [String: Any],
           let args = plist["ProgramArguments"] as? [String] {
            return args.contains { $0.contains(serverBin) }
        }
        guard let plistContent = try? String(contentsOfFile: launchAgentPlistPath, encoding: .utf8) else {
            return false
        }
        return plistContent.contains(serverBin)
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
        guard FileManager.default.fileExists(atPath: launchAgentPlistPath) else {
            return false
        }
        return !launchAgentPlistMentionsServerBinary(serverBin)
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
        probeHealth { [weak self] healthy, version, _ in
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
        let inheritedPath = env["PATH"]
        // Preserve inherited environment precedence so health checks, login URL capture,
        // and the spawned litchi-server daemon agree on LITCHI_LISTEN and LITCHI_AUTH_TOKEN.
        for (k, v) in config.envPairs where k != "PATH" && env[k] == nil {
            env[k] = v
        }
        env["HOME"] = home
        env["PATH"] = Self.buildServerSearchPath(
            home: home,
            primaryBinDir: bundledBinDir,
            inheritedPath: inheritedPath,
            configuredPath: config.envPairs["PATH"]
        )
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
                self.probeHealth { [weak self] healthy, version, _ in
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
        probeHealth { [weak self] healthy, version, _ in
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
                let agentsDir = (plistPath as NSString).deletingLastPathComponent
                try? fm.createDirectory(atPath: agentsDir, withIntermediateDirectories: true)

                let home = fm.homeDirectoryForCurrentUser.path
                let binDir = (serverBin as NSString).deletingLastPathComponent
                let pathVal = Self.buildServerSearchPath(
                    home: home,
                    primaryBinDir: binDir,
                    inheritedPath: ProcessInfo.processInfo.environment["PATH"],
                    configuredPath: self.config.envPairs["PATH"]
                )

                let plistDict: [String: Any] = [
                    "Label": Self.launchAgentLabel,
                    "ProgramArguments": [
                        "/bin/sh",
                        "-c",
                        "set -a; [ -f \"$HOME/.open-litchi/server.env\" ] && . \"$HOME/.open-litchi/server.env\"; set +a; exec \"\(serverBin)\"",
                    ],
                    "EnvironmentVariables": [
                        "HOME": home,
                        "PATH": pathVal,
                    ],
                    "WorkingDirectory": self.config.dataDir,
                    "RunAtLoad": true,
                    "KeepAlive": true,
                    "StandardOutPath": self.config.logFilePath,
                    "StandardErrorPath": self.config.logFilePath,
                ]

                do {
                    let plistData = try PropertyListSerialization.data(
                        fromPropertyList: plistDict,
                        format: .xml,
                        options: 0
                    )
                    try plistData.write(to: URL(fileURLWithPath: plistPath), options: .atomic)
                } catch {
                    DispatchQueue.main.async {
                        self.isRestarting = false
                        self.periodicHealthCheck()
                        completion(.failure(error))
                    }
                    return
                }

                self.stopChildProcessSync()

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

    private func probeHealth(completion: @escaping (Bool, String, String) -> Void) {
        guard let url = URL(string: "\(config.localBaseURL)/api/v1/health") else {
            completion(false, "", "")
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
                DispatchQueue.main.async { completion(false, "", "") }
                return
            }
            let ver = (obj["version"] as? String) ?? ""
            let commit = (obj["commit"] as? String) ?? ""
            DispatchQueue.main.async { completion(true, ver, commit) }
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

// MARK: - Native Auto-Updater (GitHub Releases + SHA-256 + Apple Team ID Pinning)

struct SemVer: Comparable, Equatable, CustomStringConvertible {
    let major: Int
    let minor: Int
    let patch: Int
    let prerelease: String?

    var description: String {
        if let pre = prerelease, !pre.isEmpty {
            return "\(major).\(minor).\(patch)-\(pre)"
        }
        return "\(major).\(minor).\(patch)"
    }

    init?(parsing raw: String) {
        var cleaned = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        if cleaned.hasPrefix("v") || cleaned.hasPrefix("V") {
            cleaned.removeFirst()
        }
        if let plusIdx = cleaned.firstIndex(of: "+") {
            cleaned = String(cleaned[..<plusIdx])
        }
        var prePart: String? = nil
        if let dashIdx = cleaned.firstIndex(of: "-") {
            let suffix = String(cleaned[cleaned.index(after: dashIdx)...])
            prePart = suffix.isEmpty ? nil : suffix
            cleaned = String(cleaned[..<dashIdx])
        }
        let comps = cleaned.split(separator: ".")
        guard comps.count >= 2 && comps.count <= 3 else { return nil }
        guard let maj = Int(comps[0]), let min = Int(comps[1]) else { return nil }
        let pat: Int
        if comps.count == 3 {
            guard let p = Int(comps[2]) else { return nil }
            pat = p
        } else {
            pat = 0
        }
        self.major = maj
        self.minor = min
        self.patch = pat
        self.prerelease = prePart
    }

    static func < (lhs: SemVer, rhs: SemVer) -> Bool {
        if lhs.major != rhs.major { return lhs.major < rhs.major }
        if lhs.minor != rhs.minor { return lhs.minor < rhs.minor }
        if lhs.patch != rhs.patch { return lhs.patch < rhs.patch }
        switch (lhs.prerelease, rhs.prerelease) {
        case (nil, nil):
            return false
        case (.some, nil):
            // Pre-release has lower precedence than normal release (1.0.0-rc1 < 1.0.0)
            return true
        case (nil, .some):
            return false
        case (.some(let a), .some(let b)):
            return a.localizedStandardCompare(b) == .orderedAscending
        }
    }
}

struct ReleaseUpdateCandidate {
    let tagName: String
    let version: SemVer
    let htmlURL: URL
    let releaseNotes: String
    let dmgName: String
    let dmgURL: URL
    let dmgSizeBytes: Int64
    let checksumsURL: URL?
}

enum UpdaterError: LocalizedError {
    case invalidResponse(String)
    case missingDMGAsset(String)
    case checksumMismatch(expected: String, actual: String)
    case checksumEntryMissing(String)
    case mountFailed(String)
    case appBundleMissingInDMG
    case signatureInvalid(String)
    case teamIDMismatch(expected: String, actual: String)
    case bundleIDMismatch(expected: String, actual: String)
    case copyFailed(String)
    case cancelled

    var errorDescription: String? {
        switch self {
        case .invalidResponse(let detail):
            return "Resposta inválida ao consultar releases no GitHub: \(detail)"
        case .missingDMGAsset(let arch):
            return "Esta release ainda não possui um instalador .dmg publicado para macOS (\(arch))."
        case .checksumMismatch(let expected, let actual):
            return "Falha na verificação de integridade SHA-256 do .dmg (esperado \(expected.prefix(12))…, recebido \(actual.prefix(12))…)."
        case .checksumEntryMissing(let name):
            return "O arquivo checksums.txt da release não contém o hash de '\(name)'."
        case .mountFailed(let detail):
            return "Não foi possível montar a imagem de disco (.dmg): \(detail)"
        case .appBundleMissingInDMG:
            return "O pacote 'Open Litchi.app' não foi encontrado dentro do .dmg baixado."
        case .signatureInvalid(let detail):
            return "Assinatura digital Apple inválida no pacote baixado: \(detail)"
        case .teamIDMismatch(let expected, let actual):
            return "Team ID da assinatura Apple divergente (esperado '\(expected)', encontrado '\(actual)'). Atualização bloqueada por segurança."
        case .bundleIDMismatch(let expected, let actual):
            return "Bundle Identifier divergente (esperado '\(expected)', encontrado '\(actual)')."
        case .copyFailed(let detail):
            return "Falha ao preparar a nova versão do aplicativo: \(detail)"
        case .cancelled:
            return "Atualização cancelada."
        }
    }
}

final class UpdateProgressWindowController: NSObject, NSWindowDelegate {
    let window: NSWindow
    private let titleLabel: NSTextField
    private let detailLabel: NSTextField
    private let progressBar: NSProgressIndicator
    private let cancelButton: NSButton
    var onCancel: (() -> Void)?

    override init() {
        let rect = NSRect(x: 0, y: 0, width: 440, height: 148)
        self.window = NSWindow(
            contentRect: rect,
            styleMask: [.titled, .closable],
            backing: .buffered,
            defer: false
        )
        self.window.title = "Atualizando Open Litchi"
        self.window.isReleasedWhenClosed = false

        self.titleLabel = NSTextField(labelWithString: "Preparando atualização…")
        self.titleLabel.font = NSFont.systemFont(ofSize: 13, weight: .semibold)
        self.titleLabel.frame = NSRect(x: 20, y: 104, width: 400, height: 20)

        self.progressBar = NSProgressIndicator(frame: NSRect(x: 20, y: 74, width: 400, height: 20))
        self.progressBar.style = .bar
        self.progressBar.minValue = 0
        self.progressBar.maxValue = 100
        self.progressBar.isIndeterminate = true

        self.detailLabel = NSTextField(labelWithString: "Conectando ao GitHub Releases…")
        self.detailLabel.font = NSFont.monospacedDigitSystemFont(ofSize: 11, weight: .regular)
        self.detailLabel.textColor = .secondaryLabelColor
        self.detailLabel.lineBreakMode = .byTruncatingMiddle
        self.detailLabel.frame = NSRect(x: 20, y: 48, width: 400, height: 18)

        self.cancelButton = NSButton(title: "Cancelar", target: nil, action: nil)
        self.cancelButton.bezelStyle = .rounded
        self.cancelButton.frame = NSRect(x: 332, y: 12, width: 92, height: 28)

        super.init()

        self.cancelButton.target = self
        self.cancelButton.action = #selector(cancelClicked)
        self.window.delegate = self

        if let content = self.window.contentView {
            content.addSubview(self.titleLabel)
            content.addSubview(self.progressBar)
            content.addSubview(self.detailLabel)
            content.addSubview(self.cancelButton)
        }
        self.window.center()
    }

    func show() {
        progressBar.startAnimation(nil)
        window.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    func close() {
        progressBar.stopAnimation(nil)
        window.orderOut(nil)
    }

    func update(title: String, detail: String, fractionCompleted: Double?, cancellable: Bool) {
        titleLabel.stringValue = title
        detailLabel.stringValue = detail
        cancelButton.isEnabled = cancellable
        if let frac = fractionCompleted {
            if progressBar.isIndeterminate {
                progressBar.stopAnimation(nil)
                progressBar.isIndeterminate = false
            }
            progressBar.doubleValue = max(0, min(100, frac * 100.0))
        } else {
            if !progressBar.isIndeterminate {
                progressBar.isIndeterminate = true
            }
            progressBar.startAnimation(nil)
        }
    }

    @objc private func cancelClicked() {
        onCancel?()
    }

    func windowShouldClose(_ sender: NSWindow) -> Bool {
        if cancelButton.isEnabled {
            onCancel?()
        }
        return false
    }
}

final class AppUpdater: NSObject, URLSessionDownloadDelegate {
    static let defaultLatestReleaseAPI = "https://api.github.com/repos/prometeucorp/open-litchi/releases/latest"
    static let expectedBundleID = "co.prometeu.open-litchi"
    static let pinnedAppleTeamID = "6MQT6A482B"

    private(set) var availableUpdate: ReleaseUpdateCandidate?
    private(set) var isChecking = false
    private(set) var isInstalling = false

    var onUpdateStateChanged: (() -> Void)?
    var currentServerVersionProvider: (() -> String?)?

    private var backgroundTimer: Timer?
    private var activeDownloadTask: URLSessionDownloadTask?
    private var activeDownloadSession: URLSession?
    private var downloadProgressHandler: ((Int64, Int64) -> Void)?
    private var downloadCompletionHandler: ((Result<URL, Error>) -> Void)?
    private var isCancelled = false
    private lazy var progressWindow = UpdateProgressWindowController()

    var currentArch: String {
        #if arch(arm64)
        return "arm64"
        #elseif arch(x86_64)
        return "amd64"
        #else
        return "arm64"
        #endif
    }

    var latestReleaseEndpoint: URL {
        if let override = ProcessInfo.processInfo.environment["LITCHI_UPDATE_API_URL"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           !override.isEmpty,
           let url = URL(string: override) {
            return url
        }
        return URL(string: Self.defaultLatestReleaseAPI)!
    }

    var currentVersion: SemVer {
        if let override = ProcessInfo.processInfo.environment["LITCHI_CURRENT_VERSION_OVERRIDE"]?
            .trimmingCharacters(in: .whitespacesAndNewlines),
           let v = SemVer(parsing: override) {
            return v
        }
        if let srvVer = currentServerVersionProvider?(),
           let v = SemVer(parsing: srvVer) {
            return v
        }
        if let shortVer = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String,
           let v = SemVer(parsing: shortVer) {
            return v
        }
        return SemVer(parsing: "0.0.0")!
    }

    func startAutomaticChecks() {
        backgroundTimer?.invalidate()
        DispatchQueue.main.asyncAfter(deadline: .now() + 6.0) { [weak self] in
            self?.checkForUpdates(userInitiated: false)
        }
        backgroundTimer = Timer.scheduledTimer(withTimeInterval: 4.0 * 3600.0, repeats: true) { [weak self] _ in
            self?.checkForUpdates(userInitiated: false)
        }
    }

    func stopAutomaticChecks() {
        backgroundTimer?.invalidate()
        backgroundTimer = nil
    }

    func showProgressWindowIfInstalling() {
        if isInstalling {
            progressWindow.show()
        }
    }

    func checkForUpdates(userInitiated: Bool) {
        if isInstalling {
            showProgressWindowIfInstalling()
            return
        }
        if isChecking {
            return
        }

        isChecking = true
        onUpdateStateChanged?()

        let localVer = currentVersion
        let endpoint = latestReleaseEndpoint
        let arch = currentArch

        Self.fetchLatestCandidate(from: endpoint, arch: arch) { [weak self] result in
            DispatchQueue.main.async {
                guard let self = self else { return }
                self.isChecking = false

                switch result {
                case .success(let candidate):
                    if candidate.version > localVer {
                        self.availableUpdate = candidate
                        self.onUpdateStateChanged?()
                        if userInitiated {
                            self.presentUpdateAvailableAlert(candidate, currentVersion: localVer)
                        }
                    } else {
                        self.availableUpdate = nil
                        self.onUpdateStateChanged?()
                        if userInitiated {
                            let alert = NSAlert()
                            alert.alertStyle = .informational
                            alert.messageText = "O Open Litchi está atualizado"
                            alert.informativeText = "Você já está usando a versão mais recente (v\(localVer))."
                            alert.addButton(withTitle: "OK")
                            alert.runModal()
                        }
                    }

                case .failure(let err):
                    self.onUpdateStateChanged?()
                    if userInitiated {
                        let alert = NSAlert()
                        alert.alertStyle = .warning
                        alert.messageText = "Não foi possível verificar atualizações"
                        alert.informativeText = err.localizedDescription
                        alert.addButton(withTitle: "OK")
                        alert.runModal()
                    }
                }
            }
        }
    }

    func promptOrCheckForUpdates() {
        if isInstalling {
            showProgressWindowIfInstalling()
            return
        }
        if let candidate = availableUpdate, candidate.version > currentVersion {
            presentUpdateAvailableAlert(candidate, currentVersion: currentVersion)
        } else {
            checkForUpdates(userInitiated: true)
        }
    }

    private func presentUpdateAvailableAlert(_ candidate: ReleaseUpdateCandidate, currentVersion: SemVer) {
        NSApp.activate(ignoringOtherApps: true)
        let alert = NSAlert()
        alert.alertStyle = .informational
        alert.messageText = "Nova versão do Open Litchi disponível (\(candidate.tagName))"

        let trimmedNotes = candidate.releaseNotes
            .trimmingCharacters(in: .whitespacesAndNewlines)
        let summarySnippet: String
        if trimmedNotes.isEmpty {
            summarySnippet = ""
        } else {
            let lines = trimmedNotes
                .components(separatedBy: .newlines)
                .map { $0.trimmingCharacters(in: .whitespaces) }
                .filter { !$0.isEmpty && !$0.hasPrefix("## ") }
                .prefix(6)
                .joined(separator: "\n")
            let capped = lines.count > 420 ? String(lines.prefix(420)) + "…" : lines
            summarySnippet = capped.isEmpty ? "" : "\n\nNovidades:\n\(capped)"
        }

        let sizeMB = candidate.dmgSizeBytes > 0
            ? String(format: " (%.1f MB)", Double(candidate.dmgSizeBytes) / (1024.0 * 1024.0))
            : ""

        alert.informativeText = "Versão instalada: v\(currentVersion)\nNova versão: \(candidate.tagName)\(sizeMB)\n\nO instalador será verificado (SHA-256 + assinatura Apple Developer ID) e o Open Litchi será atualizado e reaberto automaticamente preservando seus dados em ~/.open-litchi.\(summarySnippet)"
        alert.addButton(withTitle: "Atualizar e Reiniciar")
        alert.addButton(withTitle: "Ver Notas no GitHub")
        alert.addButton(withTitle: "Mais Tarde")

        let resp = alert.runModal()
        if resp == .alertFirstButtonReturn {
            beginDownloadAndInstall(candidate: candidate)
        } else if resp == .alertSecondButtonReturn {
            NSWorkspace.shared.open(candidate.htmlURL)
        }
    }

    private func beginDownloadAndInstall(candidate: ReleaseUpdateCandidate) {
        guard !isInstalling else { return }
        isInstalling = true
        isCancelled = false
        onUpdateStateChanged?()

        let workDir = (NSTemporaryDirectory() as NSString)
            .appendingPathComponent("open-litchi-update-\(UUID().uuidString)")
        try? FileManager.default.createDirectory(atPath: workDir, withIntermediateDirectories: true)

        progressWindow.onCancel = { [weak self] in
            self?.cancelActiveDownload(workDir: workDir)
        }
        progressWindow.update(
            title: "Baixando Open Litchi \(candidate.tagName)…",
            detail: "Iniciando download de \(candidate.dmgName)…",
            fractionCompleted: 0.0,
            cancellable: true
        )
        progressWindow.show()

        downloadFileWithProgress(
            from: candidate.dmgURL,
            expectedBytes: candidate.dmgSizeBytes,
            onProgress: { [weak self] written, total in
                guard let self = self, !self.isCancelled else { return }
                let frac: Double? = total > 0 ? Double(written) / Double(total) : nil
                let mbWritten = Double(written) / (1024.0 * 1024.0)
                let detail: String
                if total > 0 {
                    let mbTotal = Double(total) / (1024.0 * 1024.0)
                    let pct = Int((Double(written) / Double(total)) * 100.0)
                    detail = String(format: "%.1f MB de %.1f MB (%d%%)", mbWritten, mbTotal, pct)
                } else {
                    detail = String(format: "%.1f MB baixados…", mbWritten)
                }
                self.progressWindow.update(
                    title: "Baixando Open Litchi \(candidate.tagName)…",
                    detail: detail,
                    fractionCompleted: frac,
                    cancellable: true
                )
                self.onUpdateStateChanged?()
            },
            completion: { [weak self] result in
                guard let self = self else { return }
                switch result {
                case .failure(let err):
                    try? FileManager.default.removeItem(atPath: workDir)
                    DispatchQueue.main.async {
                        self.finishUpdateWithError(err)
                    }
                case .success(let downloadedTempURL):
                    let dmgPath = (workDir as NSString).appendingPathComponent(candidate.dmgName)
                    do {
                        if FileManager.default.fileExists(atPath: dmgPath) {
                            try FileManager.default.removeItem(atPath: dmgPath)
                        }
                        try FileManager.default.moveItem(at: downloadedTempURL, to: URL(fileURLWithPath: dmgPath))
                    } catch {
                        try? FileManager.default.removeItem(atPath: workDir)
                        DispatchQueue.main.async {
                            self.finishUpdateWithError(error)
                        }
                        return
                    }
                    self.verifyAndStageUpdate(candidate: candidate, dmgPath: dmgPath, workDir: workDir)
                }
            }
        )
    }

    private func cancelActiveDownload(workDir: String) {
        isCancelled = true
        activeDownloadTask?.cancel()
        activeDownloadTask = nil
        activeDownloadSession?.invalidateAndCancel()
        activeDownloadSession = nil
        try? FileManager.default.removeItem(atPath: workDir)
        isInstalling = false
        progressWindow.close()
        onUpdateStateChanged?()
    }

    private func finishUpdateWithError(_ error: Error) {
        isInstalling = false
        progressWindow.close()
        onUpdateStateChanged?()

        if let uErr = error as? UpdaterError, case .cancelled = uErr {
            return
        }
        let nsErr = error as NSError
        if nsErr.domain == NSURLErrorDomain && nsErr.code == NSURLErrorCancelled {
            return
        }

        let alert = NSAlert()
        alert.alertStyle = .warning
        alert.messageText = "Falha ao atualizar o Open Litchi"
        alert.informativeText = error.localizedDescription
        alert.addButton(withTitle: "OK")
        alert.runModal()
    }

    private func verifyAndStageUpdate(candidate: ReleaseUpdateCandidate, dmgPath: String, workDir: String) {
        DispatchQueue.main.async {
            self.progressWindow.update(
                title: "Verificando integridade e assinatura Apple…",
                detail: "Validando SHA-256 e certificado Developer ID (\(Self.pinnedAppleTeamID))…",
                fractionCompleted: nil,
                cancellable: false
            )
        }

        DispatchQueue.global(qos: .userInitiated).async { [weak self] in
            guard let self = self else { return }
            do {
                let stagedAppPath = try Self.verifyDMGAndStageApp(
                    candidate: candidate,
                    dmgPath: dmgPath,
                    workDir: workDir,
                    requireTeamID: Self.resolveExpectedTeamID()
                )

                DispatchQueue.main.async {
                    self.progressWindow.update(
                        title: "Instalando Open Litchi \(candidate.tagName)…",
                        detail: "Substituindo aplicativo e reiniciando serviços…",
                        fractionCompleted: nil,
                        cancellable: false
                    )
                    self.launchDetachedSwapAndTerminate(stagedAppPath: stagedAppPath, workDir: workDir)
                }
            } catch {
                try? FileManager.default.removeItem(atPath: workDir)
                DispatchQueue.main.async {
                    self.finishUpdateWithError(error)
                }
            }
        }
    }

    private func launchDetachedSwapAndTerminate(stagedAppPath: String, workDir: String) {
        let fm = FileManager.default
        let currentBundle = Bundle.main.bundlePath
        let destAppPath: String
        if currentBundle.hasSuffix(".app") && !currentBundle.hasPrefix("/Volumes/") {
            destAppPath = currentBundle
        } else if fm.isWritableFile(atPath: "/Applications") {
            destAppPath = "/Applications/Open Litchi.app"
        } else {
            let userApps = (fm.homeDirectoryForCurrentUser.path as NSString).appendingPathComponent("Applications")
            try? fm.createDirectory(atPath: userApps, withIntermediateDirectories: true)
            destAppPath = (userApps as NSString).appendingPathComponent("Open Litchi.app")
        }

        let parentDir = (destAppPath as NSString).deletingLastPathComponent
        let needsAdmin = !fm.isWritableFile(atPath: parentDir) ||
            (fm.fileExists(atPath: destAppPath) && !fm.isWritableFile(atPath: destAppPath))

        let config = LitchiRuntimeConfig.loadOrInitialize()
        let updaterLogPath = (config.dataDir as NSString).appendingPathComponent("updater.log")
        let home = fm.homeDirectoryForCurrentUser.path
        let plistPath = (home as NSString).appendingPathComponent("Library/LaunchAgents/\(ServerController.launchAgentLabel).plist")
        let scriptPath = (workDir as NSString).appendingPathComponent("apply-update.sh")

        let swapScript = """
        #!/bin/sh
        set -eu

        exec >> "$UPDATER_LOG" 2>&1
        echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] Starting Open Litchi update swap (pid=$OLD_PID -> $DEST_APP)"

        i=0
        while kill -0 "$OLD_PID" 2>/dev/null; do
          i=$((i + 1))
          if [ "$i" -ge 75 ]; then
            break
          fi
          sleep 0.2
        done

        BACKUP_APP="${DEST_APP}.backup.$$"
        rm -rf "$BACKUP_APP"

        replace_bundle() {
          if [ -d "$DEST_APP" ]; then
            mv "$DEST_APP" "$BACKUP_APP"
          fi
          if /usr/bin/ditto "$STAGED_APP" "$DEST_APP"; then
            /usr/bin/xattr -cr "$DEST_APP" >/dev/null 2>&1 || true
            rm -rf "$BACKUP_APP"
            return 0
          else
            rm -rf "$DEST_APP" >/dev/null 2>&1 || true
            if [ -d "$BACKUP_APP" ]; then
              mv "$BACKUP_APP" "$DEST_APP" >/dev/null 2>&1 || true
            fi
            return 1
          fi
        }

        if [ "$NEEDS_ADMIN" = "1" ]; then
          /usr/bin/osascript - "$STAGED_APP" "$DEST_APP" <<'APPLESCRIPT'
        on run argv
          set stagedApp to item 1 of argv
          set destApp to item 2 of argv
          set cmd to "/bin/rm -rf " & quoted form of destApp & " && /usr/bin/ditto " & quoted form of stagedApp & " " & quoted form of destApp & " && /usr/bin/xattr -cr " & quoted form of destApp
          do shell script cmd with administrator privileges
        end run
        APPLESCRIPT
        else
          replace_bundle
        fi

        BUNDLED_SERVER="${DEST_APP}/Contents/Resources/bin/litchi-server"
        BUNDLED_CLI="${DEST_APP}/Contents/Resources/bin/litchi"

        for candidate_dir in "${HOME}/.local/bin" "/usr/local/bin"; do
          if [ -d "$candidate_dir" ] && [ -w "$candidate_dir" ]; then
            if [ -e "${candidate_dir}/litchi" ] || [ -L "${candidate_dir}/litchi" ]; then
              ln -sf "$BUNDLED_CLI" "${candidate_dir}/litchi" || true
            fi
            if [ -e "${candidate_dir}/litchi-server" ] || [ -L "${candidate_dir}/litchi-server" ]; then
              ln -sf "$BUNDLED_SERVER" "${candidate_dir}/litchi-server" || true
            fi
          fi
        done

        if [ -f "$PLIST_PATH" ]; then
          UID_NUM="$(id -u)"
          cat > "$PLIST_PATH" <<EOF
        <?xml version="1.0" encoding="UTF-8"?>
        <!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
        <plist version="1.0">
        <dict>
          <key>Label</key>
          <string>io.openlitchi.server</string>
          <key>ProgramArguments</key>
          <array>
            <string>/bin/sh</string>
            <string>-c</string>
            <string>set -a; [ -f "\\$HOME/.open-litchi/server.env" ] &amp;&amp; . "\\$HOME/.open-litchi/server.env"; set +a; exec "${BUNDLED_SERVER}"</string>
          </array>
          <key>EnvironmentVariables</key>
          <dict>
            <key>HOME</key>
            <string>${HOME}</string>
            <key>PATH</key>
            <string>${DEST_APP}/Contents/Resources/bin:${HOME}/.local/bin:${HOME}/.homebrew/bin:${HOME}/homebrew/bin:${HOME}/.bun/bin:${HOME}/.cargo/bin:${HOME}/go/bin:/opt/homebrew/bin:/usr/local/bin:/Applications/Tailscale.app/Contents/MacOS:/usr/bin:/bin:/usr/sbin:/sbin</string>
          </dict>
          <key>WorkingDirectory</key>
          <string>${DATA_DIR}</string>
          <key>RunAtLoad</key>
          <true/>
          <key>KeepAlive</key>
          <true/>
          <key>StandardOutPath</key>
          <string>${LOG_FILE}</string>
          <key>StandardErrorPath</key>
          <string>${LOG_FILE}</string>
        </dict>
        </plist>
        EOF
          /bin/launchctl bootout "gui/${UID_NUM}" "$PLIST_PATH" >/dev/null 2>&1 || /bin/launchctl unload "$PLIST_PATH" >/dev/null 2>&1 || true
          if ! /bin/launchctl bootstrap "gui/${UID_NUM}" "$PLIST_PATH" >/dev/null 2>&1; then
            /bin/launchctl load -w "$PLIST_PATH" >/dev/null 2>&1 || true
          fi
        fi

        rm -rf "$WORK_DIR" >/dev/null 2>&1 || true
        echo "[$(date -u +%Y-%m-%dT%H:%M:%SZ)] Relaunching updated Open Litchi at $DEST_APP"
        /usr/bin/open "$DEST_APP"
        """ + "\n"

        do {
            try swapScript.write(toFile: scriptPath, atomically: true, encoding: .utf8)
            try fm.setAttributes([.posixPermissions: 0o700], ofItemAtPath: scriptPath)

            let proc = Process()
            proc.executableURL = URL(fileURLWithPath: "/usr/bin/nohup")
            proc.arguments = ["/bin/sh", scriptPath]
            var env = ProcessInfo.processInfo.environment
            env["HOME"] = home
            env["OLD_PID"] = String(ProcessInfo.processInfo.processIdentifier)
            env["STAGED_APP"] = stagedAppPath
            env["DEST_APP"] = destAppPath
            env["WORK_DIR"] = workDir
            env["NEEDS_ADMIN"] = needsAdmin ? "1" : "0"
            env["PLIST_PATH"] = plistPath
            env["DATA_DIR"] = config.dataDir
            env["LOG_FILE"] = config.logFilePath
            env["UPDATER_LOG"] = updaterLogPath
            proc.environment = env
            proc.standardOutput = FileHandle.nullDevice
            proc.standardError = FileHandle.nullDevice
            try proc.run()

            NSApp.terminate(nil)
        } catch {
            try? fm.removeItem(atPath: workDir)
            finishUpdateWithError(error)
        }
    }

    // MARK: - URLSessionDownloadDelegate

    private func downloadFileWithProgress(
        from url: URL,
        expectedBytes: Int64,
        onProgress: @escaping (Int64, Int64) -> Void,
        completion: @escaping (Result<URL, Error>) -> Void
    ) {
        downloadProgressHandler = onProgress
        downloadCompletionHandler = completion

        let cfg = URLSessionConfiguration.ephemeral
        cfg.timeoutIntervalForRequest = 60
        cfg.timeoutIntervalForResource = 1800
        let session = URLSession(configuration: cfg, delegate: self, delegateQueue: nil)
        activeDownloadSession = session

        var req = URLRequest(url: url)
        req.setValue("OpenLitchi-macOS-Updater", forHTTPHeaderField: "User-Agent")
        let task = session.downloadTask(with: req)
        task.countOfBytesClientExpectsToReceive = expectedBytes > 0 ? expectedBytes : NSURLSessionTransferSizeUnknown
        activeDownloadTask = task
        task.resume()
    }

    func urlSession(
        _ session: URLSession,
        downloadTask: URLSessionDownloadTask,
        didWriteData bytesWritten: Int64,
        totalBytesWritten: Int64,
        totalBytesExpectedToWrite: Int64
    ) {
        let handler = downloadProgressHandler
        DispatchQueue.main.async {
            handler?(totalBytesWritten, totalBytesExpectedToWrite)
        }
    }

    func urlSession(
        _ session: URLSession,
        downloadTask: URLSessionDownloadTask,
        didFinishDownloadingTo location: URL
    ) {
        let completion = downloadCompletionHandler
        downloadCompletionHandler = nil
        downloadProgressHandler = nil
        activeDownloadTask = nil

        if let http = downloadTask.response as? HTTPURLResponse,
           !(200...299).contains(http.statusCode) {
            session.finishTasksAndInvalidate()
            activeDownloadSession = nil
            completion?(.failure(UpdaterError.invalidResponse("HTTP \(http.statusCode) ao baixar .dmg")))
            return
        }

        let preserved = URL(fileURLWithPath: (NSTemporaryDirectory() as NSString)
            .appendingPathComponent("open-litchi-dl-\(UUID().uuidString).dmg"))
        do {
            try FileManager.default.moveItem(at: location, to: preserved)
            session.finishTasksAndInvalidate()
            activeDownloadSession = nil
            completion?(.success(preserved))
        } catch {
            session.finishTasksAndInvalidate()
            activeDownloadSession = nil
            completion?(.failure(error))
        }
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        guard let error = error else { return }
        let completion = downloadCompletionHandler
        downloadCompletionHandler = nil
        downloadProgressHandler = nil
        activeDownloadTask = nil
        session.finishTasksAndInvalidate()
        activeDownloadSession = nil
        completion?(.failure(error))
    }

    // MARK: - Static Release Discovery & Cryptographic Verification Helpers

    static func resolveExpectedTeamID() -> String? {
        if let override = ProcessInfo.processInfo.environment["LITCHI_EXPECTED_TEAM_ID"] {
            let trimmed = override.trimmingCharacters(in: .whitespacesAndNewlines)
            return trimmed.isEmpty ? nil : trimmed
        }
        let ownInfo = inspectCodesign(atPath: Bundle.main.bundlePath)
        if let ownTeam = ownInfo.teamID, !ownTeam.isEmpty, ownTeam != "not set" {
            return ownTeam
        }
        return pinnedAppleTeamID
    }

    static func fetchLatestCandidate(
        from endpoint: URL,
        arch: String,
        completion: @escaping (Result<ReleaseUpdateCandidate, Error>) -> Void
    ) {
        var req = URLRequest(url: endpoint)
        req.timeoutInterval = 15
        req.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
        req.setValue("application/vnd.github+json", forHTTPHeaderField: "Accept")
        req.setValue("OpenLitchi-macOS-Updater", forHTTPHeaderField: "User-Agent")

        URLSession.shared.dataTask(with: req) { data, response, error in
            if let error = error {
                completion(.failure(error))
                return
            }
            guard let http = response as? HTTPURLResponse else {
                completion(.failure(UpdaterError.invalidResponse("Sem resposta HTTP")))
                return
            }
            guard (200...299).contains(http.statusCode), let data = data else {
                completion(.failure(UpdaterError.invalidResponse("HTTP \(http.statusCode)")))
                return
            }
            do {
                let candidate = try parseReleaseCandidate(from: data, arch: arch)
                completion(.success(candidate))
            } catch {
                completion(.failure(error))
            }
        }.resume()
    }

    static func parseReleaseCandidate(from jsonData: Data, arch: String) throws -> ReleaseUpdateCandidate {
        guard let obj = try JSONSerialization.jsonObject(with: jsonData) as? [String: Any] else {
            throw UpdaterError.invalidResponse("JSON inválido")
        }
        if (obj["draft"] as? Bool) == true {
            throw UpdaterError.invalidResponse("Release marcada como rascunho (draft)")
        }
        guard let tagName = (obj["tag_name"] as? String)?.trimmingCharacters(in: .whitespacesAndNewlines),
              let semVer = SemVer(parsing: tagName) else {
            throw UpdaterError.invalidResponse("Tag SemVer ausente ou inválida")
        }

        let htmlURLStr = (obj["html_url"] as? String) ?? "https://github.com/prometeucorp/open-litchi/releases/tag/\(tagName)"
        let htmlURL = URL(string: htmlURLStr) ?? URL(string: "https://github.com/prometeucorp/open-litchi/releases")!
        let body = (obj["body"] as? String) ?? ""
        let assets = (obj["assets"] as? [[String: Any]]) ?? []

        let archSuffix = "darwin-\(arch).dmg"
        var selectedDMG: (name: String, url: URL, size: Int64)?
        var fallbackDMG: (name: String, url: URL, size: Int64)?
        var checksumsURL: URL?

        for asset in assets {
            guard let name = asset["name"] as? String,
                  let dlStr = asset["browser_download_url"] as? String,
                  let dlURL = URL(string: dlStr) else {
                continue
            }
            let size = (asset["size"] as? NSNumber)?.int64Value ?? 0
            if name == "checksums.txt" {
                checksumsURL = dlURL
            } else if name.lowercased().hasSuffix(archSuffix.lowercased()) {
                selectedDMG = (name, dlURL, size)
            } else if name == "Open-Litchi.dmg" || name.lowercased().hasSuffix("darwin-universal.dmg") {
                fallbackDMG = (name, dlURL, size)
            }
        }

        guard let dmg = selectedDMG ?? fallbackDMG else {
            throw UpdaterError.missingDMGAsset(arch)
        }

        return ReleaseUpdateCandidate(
            tagName: tagName,
            version: semVer,
            htmlURL: htmlURL,
            releaseNotes: body,
            dmgName: dmg.name,
            dmgURL: dmg.url,
            dmgSizeBytes: dmg.size,
            checksumsURL: checksumsURL
        )
    }

    static func verifyDMGAndStageApp(
        candidate: ReleaseUpdateCandidate,
        dmgPath: String,
        workDir: String,
        requireTeamID: String?
    ) throws -> String {
        // 1. Verify SHA-256 against checksums.txt when published in the release
        if let checksumsURL = candidate.checksumsURL {
            var req = URLRequest(url: checksumsURL)
            req.timeoutInterval = 20
            req.cachePolicy = .reloadIgnoringLocalAndRemoteCacheData
            req.setValue("OpenLitchi-macOS-Updater", forHTTPHeaderField: "User-Agent")

            let sem = DispatchSemaphore(value: 0)
            var fetchedText: String?
            var fetchErr: Error?
            let csSession = URLSession(configuration: .ephemeral)
            defer { csSession.finishTasksAndInvalidate() }
            csSession.dataTask(with: req) { data, resp, err in
                defer { sem.signal() }
                if let err = err {
                    fetchErr = err
                    return
                }
                guard let http = resp as? HTTPURLResponse, (200...299).contains(http.statusCode),
                      let data = data,
                      let str = String(data: data, encoding: .utf8) else {
                    fetchErr = UpdaterError.invalidResponse("Falha ao baixar checksums.txt")
                    return
                }
                fetchedText = str
            }.resume()
            sem.wait()

            if let err = fetchErr {
                throw err
            }
            guard let checksumsText = fetchedText,
                  let expectedHash = parseSHA256(forFilename: candidate.dmgName, inChecksums: checksumsText) else {
                throw UpdaterError.checksumEntryMissing(candidate.dmgName)
            }

            let actualHash = try computeFileSHA256(atPath: dmgPath)
            if actualHash.lowercased() != expectedHash.lowercased() {
                throw UpdaterError.checksumMismatch(expected: expectedHash, actual: actualHash)
            }
        }

        // 2. Mount the DMG privately and read-only
        let mountDir = (workDir as NSString).appendingPathComponent("mnt")
        try FileManager.default.createDirectory(atPath: mountDir, withIntermediateDirectories: true)

        let attach = runCaptured(
            "/usr/bin/hdiutil",
            ["attach", "-nobrowse", "-readonly", "-mountpoint", mountDir, dmgPath]
        )
        guard attach.status == 0 else {
            throw UpdaterError.mountFailed(attach.stderr.isEmpty ? attach.stdout : attach.stderr)
        }
        defer {
            _ = runCaptured("/usr/bin/hdiutil", ["detach", mountDir, "-force"])
        }

        let mountedAppPath = (mountDir as NSString).appendingPathComponent("Open Litchi.app")
        guard FileManager.default.fileExists(atPath: mountedAppPath) else {
            throw UpdaterError.appBundleMissingInDMG
        }

        // 3. Verify Apple Code Signature & Team Identifier
        let verifyRes = runCaptured("/usr/bin/codesign", ["--verify", "--deep", "--strict", mountedAppPath])
        guard verifyRes.status == 0 else {
            throw UpdaterError.signatureInvalid(verifyRes.stderr.isEmpty ? verifyRes.stdout : verifyRes.stderr)
        }

        let sigInfo = inspectCodesign(atPath: mountedAppPath)
        if let bundleID = sigInfo.identifier, !bundleID.isEmpty, bundleID != expectedBundleID {
            throw UpdaterError.bundleIDMismatch(expected: expectedBundleID, actual: bundleID)
        }
        if let expectedTeam = requireTeamID, !expectedTeam.isEmpty {
            let actualTeam = sigInfo.teamID ?? "ausente"
            guard actualTeam == expectedTeam else {
                throw UpdaterError.teamIDMismatch(expected: expectedTeam, actual: actualTeam)
            }
        }

        // 4. Copy verified .app into local staging folder before unmounting
        let stagedAppPath = (workDir as NSString).appendingPathComponent("Open Litchi.app")
        let dittoRes = runCaptured("/usr/bin/ditto", [mountedAppPath, stagedAppPath])
        guard dittoRes.status == 0 else {
            throw UpdaterError.copyFailed(dittoRes.stderr)
        }
        _ = runCaptured("/usr/bin/xattr", ["-cr", stagedAppPath])

        let stagedExec = (stagedAppPath as NSString).appendingPathComponent("Contents/MacOS/OpenLitchi")
        guard FileManager.default.isExecutableFile(atPath: stagedExec) else {
            throw UpdaterError.copyFailed("Executável principal ausente no bundle preparado.")
        }

        return stagedAppPath
    }

    static func parseSHA256(forFilename target: String, inChecksums text: String) -> String? {
        for rawLine in text.components(separatedBy: .newlines) {
            let trimmed = rawLine.trimmingCharacters(in: .whitespacesAndNewlines)
            if trimmed.isEmpty || trimmed.hasPrefix("#") { continue }
            let parts = trimmed.split(maxSplits: 1, whereSeparator: { $0 == " " || $0 == "\t" })
            guard parts.count == 2 else { continue }
            let hash = String(parts[0]).trimmingCharacters(in: .whitespaces)
            var file = String(parts[1]).trimmingCharacters(in: .whitespaces)
            if file.hasPrefix("*") {
                file.removeFirst()
            }
            let baseName = (file as NSString).lastPathComponent
            if file == target || baseName == target {
                return hash
            }
        }
        return nil
    }

    static func computeFileSHA256(atPath path: String) throws -> String {
        guard let fh = FileHandle(forReadingAtPath: path) else {
            throw UpdaterError.copyFailed("Não foi possível ler o arquivo \(path) para hash SHA-256.")
        }
        defer { try? fh.close() }

        var hasher = SHA256()
        while autoreleasepool(invoking: {
            let chunk = fh.readData(ofLength: 1024 * 1024)
            if chunk.isEmpty { return false }
            hasher.update(data: chunk)
            return true
        }) {}

        let digest = hasher.finalize()
        return digest.map { String(format: "%02x", $0) }.joined()
    }

    static func inspectCodesign(atPath path: String) -> (identifier: String?, teamID: String?) {
        let res = runCaptured("/usr/bin/codesign", ["-dv", "--verbose=2", path])
        let combined = res.stderr + "\n" + res.stdout
        var identifier: String?
        var teamID: String?
        for line in combined.components(separatedBy: .newlines) {
            if line.hasPrefix("Identifier=") {
                identifier = String(line.dropFirst("Identifier=".count)).trimmingCharacters(in: .whitespaces)
            } else if line.hasPrefix("TeamIdentifier=") {
                teamID = String(line.dropFirst("TeamIdentifier=".count)).trimmingCharacters(in: .whitespaces)
            }
        }
        return (identifier, teamID)
    }

    private static func runCaptured(_ launchPath: String, _ arguments: [String]) -> (status: Int32, stdout: String, stderr: String) {
        let proc = Process()
        proc.executableURL = URL(fileURLWithPath: launchPath)
        proc.arguments = arguments
        let outPipe = Pipe()
        let errPipe = Pipe()
        proc.standardOutput = outPipe
        proc.standardError = errPipe
        do {
            try proc.run()
            let outData = outPipe.fileHandleForReading.readDataToEndOfFile()
            let errData = errPipe.fileHandleForReading.readDataToEndOfFile()
            proc.waitUntilExit()
            return (
                proc.terminationStatus,
                String(data: outData, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? "",
                String(data: errData, encoding: .utf8)?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
            )
        } catch {
            return (-1, "", error.localizedDescription)
        }
    }
}

// MARK: - Secondary Window for Authenticated Previews / Artifacts

final class SecondaryPreviewWindowController: NSObject, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate {
    let window: NSWindow
    let webView: WKWebView
    private var currentURL: URL?
    private var lastProcessTerminationRecovery: Date?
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

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        guard window.isVisible else { return }
        let now = Date()
        if let last = lastProcessTerminationRecovery, now.timeIntervalSince(last) < 5.0 {
            return
        }
        lastProcessTerminationRecovery = now
        if let url = currentURL ?? webView.url {
            webView.load(URLRequest(url: url))
        } else {
            webView.reload()
        }
    }

    func windowWillClose(_ notification: Notification) {
        onClose?(self)
    }
}

// MARK: - Main Application Delegate

final class AppDelegate: NSObject, NSApplicationDelegate, NSWindowDelegate, WKNavigationDelegate, WKUIDelegate, WKDownloadDelegate {
    private let server = ServerController()
    private let updater = AppUpdater()
    private var mainWindow: NSWindow!
    private var webView: WKWebView!
    private var statusItem: NSStatusItem!
    private var statusMenuHeaderItem: NSMenuItem!
    private var statusUpdateMenuItem: NSMenuItem!
    private var appMenuUpdateItem: NSMenuItem!
    private var launchAgentMenuItem: NSMenuItem!
    private var secondaryWindows: [SecondaryPreviewWindowController] = []
    private var downloadDestinations: [ObjectIdentifier: URL] = [:]
    private var hasLoadedControlTower = false
    private var needsWebViewReloadOnShow = false
    private var webContentCrashTimestamps: [Date] = []

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.regular)

        setupMainMenu()
        setupStatusItem()
        setupMainWindow()

        updater.currentServerVersionProvider = { [weak self] in
            if case .running(let ver, _) = self?.server.state {
                return ver
            }
            return nil
        }
        updater.onUpdateStateChanged = { [weak self] in
            self?.refreshUpdateMenuItems()
        }

        server.onStateChange = { [weak self] newState in
            self?.handleServerStateChange(newState)
        }
        server.onServerReady = { [weak self] loginURL in
            self?.loadControlTower(url: loginURL)
        }

        renderLoadingScreen(message: "Iniciando Open Litchi Control Tower…", errorDetail: nil)
        showMainWindow()
        server.start()
        updater.startAutomaticChecks()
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
        updater.stopAutomaticChecks()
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

        statusUpdateMenuItem = NSMenuItem(
            title: "Verificar Atualizações…",
            action: #selector(checkForUpdatesAction),
            keyEquivalent: ""
        )
        statusUpdateMenuItem.target = self
        menu.addItem(statusUpdateMenuItem)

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

    private static func makeStatusBarTemplateIcon(hasUpdateBadge: Bool = false) -> NSImage {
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

            if hasUpdateBadge {
                let badgeCenter = CGPoint(x: 14.3, y: 14.3)
                let clearR: CGFloat = 3.1
                let badgeR: CGFloat = 2.1
                NSGraphicsContext.current?.compositingOperation = .clear
                NSBezierPath(ovalIn: NSRect(
                    x: badgeCenter.x - clearR,
                    y: badgeCenter.y - clearR,
                    width: clearR * 2,
                    height: clearR * 2
                )).fill()
                NSGraphicsContext.current?.compositingOperation = .sourceOver
                NSColor.black.setFill()
                NSBezierPath(ovalIn: NSRect(
                    x: badgeCenter.x - badgeR,
                    y: badgeCenter.y - badgeR,
                    width: badgeR * 2,
                    height: badgeR * 2
                )).fill()
            }
            return true
        }
        img.isTemplate = true
        return img
    }

    private func refreshUpdateMenuItems() {
        let title: String
        let hasBadge: Bool

        if updater.isInstalling {
            let tag = updater.availableUpdate?.tagName ?? "nova versão"
            title = "↻ Atualizando para \(tag)…"
            hasBadge = true
        } else if updater.isChecking {
            title = "Verificando Atualizações…"
            hasBadge = (updater.availableUpdate != nil)
        } else if let candidate = updater.availableUpdate, candidate.version > updater.currentVersion {
            title = "⬆ Atualizar para \(candidate.tagName)…"
            hasBadge = true
        } else {
            title = "Verificar Atualizações…"
            hasBadge = false
        }

        statusUpdateMenuItem?.title = title
        appMenuUpdateItem?.title = title

        if let button = statusItem?.button {
            button.image = Self.makeStatusBarTemplateIcon(hasUpdateBadge: hasBadge)
            button.image?.isTemplate = true
            if hasBadge, let candidate = updater.availableUpdate {
                button.toolTip = "Open Litchi — Atualização \(candidate.tagName) disponível"
            }
        }
    }

    private func handleServerStateChange(_ state: ServerState) {
        launchAgentMenuItem?.state = server.isLaunchAgentInstalled ? .on : .off

        switch state {
        case .starting:
            statusMenuHeaderItem?.title = "● Servidor iniciando (:\(server.config.listenPort))…"
            statusItem.button?.toolTip = "Open Litchi — Iniciando servidor…"
        case .running(let version, let mode):
            statusMenuHeaderItem?.title = "● Online · \(version) (:\(server.config.listenPort) · \(mode.label))"
            if let candidate = updater.availableUpdate, candidate.version > updater.currentVersion {
                statusItem.button?.toolTip = "Open Litchi — Online (\(version)) · Atualização \(candidate.tagName) disponível"
            } else {
                statusItem.button?.toolTip = "Open Litchi — Online (\(version))"
            }
            refreshUpdateMenuItems()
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

        appMenuUpdateItem = NSMenuItem(
            title: "Verificar Atualizações…",
            action: #selector(checkForUpdatesAction),
            keyEquivalent: ""
        )
        appMenuUpdateItem.target = self
        appMenu.addItem(appMenuUpdateItem)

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
        if needsWebViewReloadOnShow {
            needsWebViewReloadOnShow = false
            reloadControlTower()
        }
        mainWindow.makeKeyAndOrderFront(nil)
        NSApp.activate(ignoringOtherApps: true)
    }

    @objc private func reloadControlTower() {
        needsWebViewReloadOnShow = false
        if hasLoadedControlTower {
            if webView.url != nil {
                webView.reload()
            } else {
                loadControlTower(url: server.autoLoginURL)
            }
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

    @objc private func checkForUpdatesAction() {
        updater.promptOrCheckForUpdates()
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

    func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
        // If the window is hidden in the Menu Bar, defer respawning WebContent until reopened.
        guard mainWindow.isVisible else {
            needsWebViewReloadOnShow = true
            return
        }

        let now = Date()
        webContentCrashTimestamps.removeAll { now.timeIntervalSince($0) > 30.0 }
        if webContentCrashTimestamps.count >= 3 {
            hasLoadedControlTower = false
            renderLoadingScreen(
                message: "O processo WebKit foi encerrado repetidamente",
                errorDetail: "Pressione ⌘R para recarregar a interface do Open Litchi."
            )
            return
        }
        webContentCrashTimestamps.append(now)
        reloadControlTower()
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

if CommandLine.arguments.contains("--self-test-updater") {
    let endpointStr = ProcessInfo.processInfo.environment["LITCHI_UPDATE_API_URL"] ?? AppUpdater.defaultLatestReleaseAPI
    guard let endpoint = URL(string: endpointStr) else {
        fputs("Invalid LITCHI_UPDATE_API_URL\n", stderr)
        exit(2)
    }
    let arch: String = {
        #if arch(arm64)
        return "arm64"
        #else
        return "amd64"
        #endif
    }()
    let sem = DispatchSemaphore(value: 0)
    var fetchedResult: Result<ReleaseUpdateCandidate, Error>?
    AppUpdater.fetchLatestCandidate(from: endpoint, arch: arch) { res in
        fetchedResult = res
        sem.signal()
    }
    sem.wait()

    guard let res = fetchedResult else { exit(1) }
    switch res {
    case .failure(let err):
        fputs("fetch failed: \(err.localizedDescription)\n", stderr)
        exit(1)
    case .success(let cand):
        if CommandLine.arguments.contains("--verify-dmg") {
            let work = (NSTemporaryDirectory() as NSString).appendingPathComponent("litchi-upd-test-\(UUID().uuidString)")
            defer { try? FileManager.default.removeItem(atPath: work) }
            do {
                try FileManager.default.createDirectory(atPath: work, withIntermediateDirectories: true)
                let dmgData = try Data(contentsOf: cand.dmgURL)
                let dmgPath = (work as NSString).appendingPathComponent(cand.dmgName)
                try dmgData.write(to: URL(fileURLWithPath: dmgPath))
                let staged = try AppUpdater.verifyDMGAndStageApp(
                    candidate: cand,
                    dmgPath: dmgPath,
                    workDir: work,
                    requireTeamID: AppUpdater.resolveExpectedTeamID()
                )
                print("OK tag=\(cand.tagName) dmg=\(cand.dmgName) staged=\(staged)")
                exit(0)
            } catch {
                fputs("verify failed: \(error.localizedDescription)\n", stderr)
                exit(1)
            }
        } else {
            print("OK tag=\(cand.tagName) version=\(cand.version) dmg=\(cand.dmgName)")
            exit(0)
        }
    }
}

let app = NSApplication.shared
let delegate = AppDelegate()
app.delegate = delegate
app.run()
