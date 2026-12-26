import IOKit.ps
import AppKit
import Combine
import ServiceManagement
import SwiftUI

enum WindowTab: String, CaseIterable, Identifiable {
    case drive, files, offline, deleted, settings
    var id: String { rawValue }
    var title: String {
        switch self {
        case .drive: return "Drive"
        case .files: return "Files"
        case .offline: return "Offline"
        case .deleted: return "Recently Deleted"
        case .settings: return "Settings"
        }
    }
}

/// A file dropped on the menu bar icon or the drop area.
struct DropFile: Identifiable, Equatable {
    let id = UUID()
    var name: String
    var saved = false
    var failed: String?
}

enum Prefs {
    /// Set once Finder has been opened at the drive after it was turned on.
    static let openedFinder = "openedFinder"
}

enum AppConfig {
    /// Filled in by scripts/build-app.sh from your Google OAuth "Desktop app" client.
    static var clientID: String { Bundle.main.object(forInfoDictionaryKey: "SealdriveGoogleClientID") as? String ?? "" }
    static var clientSecret: String { Bundle.main.object(forInfoDictionaryKey: "SealdriveGoogleClientSecret") as? String ?? "" }
    static var isConfigured: Bool {
        !clientID.isEmpty && !clientID.contains("REPLACE") && clientID.hasSuffix(".apps.googleusercontent.com")
    }
    static var cloudflareClientID: String { Bundle.main.object(forInfoDictionaryKey: "SealdriveCloudflareClientID") as? String ?? "" }
    static var cloudflareScopes: String { Bundle.main.object(forInfoDictionaryKey: "SealdriveCloudflareScopes") as? String ?? "" }
    /// The public Dropbox app key from config/dropbox.env. Empty hides Connect Dropbox.
    static var dropboxAppKey: String { Bundle.main.object(forInfoDictionaryKey: "SealdriveDropboxAppKey") as? String ?? "" }
    static var version: String { Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev" }
}

@MainActor
final class AppModel: ObservableObject {
    enum Phase: Equatable {
        case starting
        case failed(String)
        case signedOut
        case signingIn
        case pickCloudflareBucket([CloudflareAccount])
        /// Backblaze B2 has no sign-in page: the person pastes an application key.
        case connectBackblaze
        case checking
        case createPassword
        case showRecoveryKey(String)
        case unlock
        case recover
        /// Onboarding step 4: the person turns Sealdrive on in System
        /// Settings (PRD 4, first run).
        case turnOnFinder
        case ready
    }

    /// Features a provider has beyond plain storage. Keep this table in step
    /// with Provider.Capabilities in engine/internal/storage/provider.go.
    struct ProviderCapabilities: Equatable {
        /// Deleted items wait in a bin for 30 days and can be restored. Google Drive has its own bin;
        /// the other providers keep one inside the person's own bucket or folder.
        var recentlyDeleted: Bool
        /// Earlier versions of a file can be listed and restored.
        var versions: Bool
        /// Expiring share links.
        var shareLinks: Bool

        static let all = ProviderCapabilities(recentlyDeleted: true, versions: true, shareLinks: true)
        /// Recently Deleted only (R2, B2 and Dropbox).
        static let binOnly = ProviderCapabilities(recentlyDeleted: true, versions: false, shareLinks: false)
    }

    enum StorageProvider: String, CaseIterable {
        case google, cloudflare, backblaze, dropbox

        var name: String {
            switch self {
            case .google: return "Google Drive"
            case .cloudflare: return "Cloudflare R2"
            case .backblaze: return "Backblaze B2"
            case .dropbox: return "Dropbox"
            }
        }

        var keychainItem: String {
            switch self {
            case .google: return Keychain.googleToken
            case .cloudflare: return Keychain.cloudflareToken
            case .backblaze: return Keychain.backblazeToken
            case .dropbox: return Keychain.dropboxToken
            }
        }

        /// Versions and share links use Google Drive features. Recently Deleted works everywhere.
        var capabilities: ProviderCapabilities { self == .google ? .all : .binOnly }
    }

    static let shared = AppModel()

    @Published private(set) var storageProvider: StorageProvider = .google
    var capabilities: ProviderCapabilities { storageProvider.capabilities }

    @Published var phase: Phase = .starting
    @Published var status = EngineStatus.empty
    @Published var itemCount: Int?
    @Published var uploadRate: Double = 0
    @Published var uploadHistory = UploadHistory()
    /// The recovery key being made, shown until it is in use.
    @Published var newKey: NewRecoveryKey?
    @Published var working = false
    @Published var message: String?
    /// The engine's error kind for `message`, such as "tampered".
    @Published var messageKind: String?
    @Published var dropFiles: [DropFile] = []
    @Published var tab: WindowTab = .drive
    @Published var rootItems: [FileItem] = []
    @Published var browsePath: String = ""

    let engine = EngineClient()
    let finder = FinderDomain()
    private var finderSink: AnyCancellable?
    private var lastTokenGen = -1
    private var pollTask: Task<Void, Never>?
    private var lastSample: (time: Date, done: Int64)?
    private var lastItemsRefresh = Date.distantPast
    private var signInTask: Task<Void, Never>?
    private var signInCancellation: Task<Void, Never>?

    var account: Account? { status.account }

    init() {
        // Views watch the model; pass the Finder location's changes on.
        finderSink = finder.objectWillChange.sink { [weak self] _ in
            DispatchQueue.main.async { self?.finderChanged() }
        }
    }

    /// The Finder location's root, when Sealdrive is on in System Settings.
    var finderURL: URL? { finder.state == .on ? finder.rootURL : nil }

    // MARK: Start-up

    func start() async {
        phase = .starting
        EngineClient.removeOldLogFile()
        message = nil
        engine.onExit = { [weak self] _ in
            guard let self else { return }
            Task { @MainActor in
                if self.phase != .starting {
                    self.phase = .failed("Lockling's background engine stopped. Quit Lockling and open it again.")
                }
            }
        }
        if !engine.isRunning {
            LegacyMount.cleanUp()
            let fm = FileManager.default
            let support = fm.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0].appendingPathComponent("Sealdrive")
            // Not in Caches, which macOS and cleaner apps may empty: a file
            // that hasn't uploaded may exist only here. Not inside `support`
            // either, which the Finder extension may read.
            let staging = fm.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0].appendingPathComponent("Sealdrive Staging")
            // Files that wait to upload. Backups include it: they can exist
            // nowhere else.
            let queueDir = Self.uploadQueue
            // The Finder extension's clones on their way there. What a crash
            // left behind was never answered, so macOS sends it again.
            let handoff = queueDir.deletingLastPathComponent().appendingPathComponent("Sealdrive Handoff")
            try? fm.removeItem(at: handoff)
            try? fm.createDirectory(at: handoff, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            // Where versions up to 0.1.7 kept it; the engine moves what is there.
            let oldStaging = fm.urls(for: .cachesDirectory, in: .userDomainMask)[0].appendingPathComponent("Sealdrive")
            try? fm.createDirectory(at: support, withIntermediateDirectories: true)
            try? fm.createDirectory(at: staging, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            // Files are staged here decrypted while they move. Keep them out of backups.
            var cacheURL = staging
            var rv = URLResourceValues()
            rv.isExcludedFromBackup = true
            try? cacheURL.setResourceValues(rv)
            let cfg = EngineConfig(clientId: AppConfig.clientID, clientSecret: AppConfig.clientSecret,
                                   cloudflareClientId: AppConfig.cloudflareClientID, cloudflareScopes: AppConfig.cloudflareScopes,
                                   dropboxAppKey: AppConfig.dropboxAppKey,
                                   supportDir: support.path, cacheDir: staging.path, oldCacheDir: oldStaging.path,
                                   queueDir: queueDir.path, handoffDir: handoff.path,
                                   apiToken: engine.apiToken, topFolder: "Sealdrive")
            do {
                try await engine.start(config: cfg)
            } catch {
                // One quiet retry: a first start on a new Mac can fail while
                // macOS is still checking the app, and the second one works.
                do {
                    try await Task.sleep(nanoseconds: 2_000_000_000)
                    try await engine.start(config: cfg)
                } catch {
                    phase = .failed((error as? EngineError)?.message ?? error.localizedDescription)
                    return
                }
            }
        }
        startPolling()
        await resume()
    }

    /// Picks up where this Mac left off: saved cloud sign-in, then key, then connect.
    func resume() async {
        if !engine.isRunning { await start(); return }
        // Each provider keeps its own item. Use the first one that has a sign-in.
        guard let saved = StorageProvider.allCases.reversed().first(where: { Keychain.get($0.keychainItem) != nil }),
              let token = Keychain.get(saved.keychainItem) else { phase = .signedOut; return }
        storageProvider = saved
        phase = .checking
        do {
            let result: [String: Account?] = try await engine.post("/session",
                ["token": token, "provider": storageProvider.rawValue])
            status.account = result["account"] ?? nil
        } catch let e as EngineError where e.kind == "notSignedIn" || e.kind == "badRequest" {
            // The saved sign-in no longer works (Backblaze key deleted, Dropbox access removed).
            Keychain.delete(storageProvider.keychainItem)
            if e.kind == "badRequest" { message = e.message }
            phase = .signedOut
            return
        } catch {
            phase = .failed("Couldn't reach \(storageProvider.name). \(error.localizedDescription)")
            return
        }
        await afterSignIn()
    }

    private func afterSignIn() async {
        phase = .checking
        do {
            let v: VaultInfo = try await engine.get("/vault")
            guard v.exists, let id = v.vaultId else { phase = .createPassword; return }
            if let mk = Keychain.get(Keychain.masterKey(id)) {
                do {
                    let _: Empty = try await engine.post("/vault/check", ["masterKey": mk])
                    await connect(masterKey: mk)
                    return
                } catch let e as EngineError where e.kind == "badKey" {
                    // The key on this Mac doesn't match the key file in Drive.
                    // It may still be the only thing that opens the files, so
                    // never delete it: move it aside under a new name and warn.
                    if let kept = Keychain.setAside(Keychain.masterKey(id)) {
                        phase = .unlock
                        message = "The key saved on this Mac doesn't match the Lockling key in \(storageProvider.name). "
                            + "Lockling kept the old key in your login keychain as \"\(kept)\". Don't delete it until your files open."
                        return
                    }
                }
            }
            phase = .unlock
        } catch {
            phase = .failed("Couldn't read your Lockling key from \(storageProvider.name). \(error.localizedDescription)")
        }
    }

    // MARK: Sign in

    func signIn(_ provider: StorageProvider = .google) {
        if provider == .google && !AppConfig.isConfigured {
            message = "This build has no Google OAuth client. See docs/google-setup.md."
            return
        }
        if provider == .dropbox && AppConfig.dropboxAppKey.isEmpty {
            message = "This build has no Dropbox app key. See docs/dropbox-setup.md."
            return
        }
        message = nil
        storageProvider = provider
        phase = .signingIn
        signInTask = Task {
            await signInCancellation?.value
            guard !Task.isCancelled else { return }
            do {
                let route: String
                switch provider {
                case .cloudflare: route = "/auth/cloudflare/start"
                case .dropbox: route = "/auth/dropbox/start"
                default: route = "/auth/start"
                }
                let start: [String: String] = try await engine.post(route)
                try Task.checkCancellation()
                guard let s = start["url"], let url = URL(string: s), NSWorkspace.shared.open(url) else {
                    message = "Lockling couldn't open the sign-in page."
                    cancelSignIn()
                    return
                }
                if provider == .cloudflare {
                    let accounts: [CloudflareAccount] = try await engine.post("/auth/cloudflare/accounts")
                    try Task.checkCancellation()
                    if accounts.isEmpty {
                        message = "Cloudflare returned no accounts. Authorize an account with R2 access and try again."
                        cancelSignIn()
                    } else {
                        phase = .pickCloudflareBucket(accounts)
                    }
                } else {
                    let result: SignInResult = try await engine.post(provider == .dropbox ? "/auth/dropbox/wait" : "/auth/wait")
                    try Task.checkCancellation()
                    await finishSignIn(result)
                }
            } catch {
                if !Task.isCancelled && phase == .signingIn {
                    message = (error as? EngineError)?.message ?? error.localizedDescription
                    cancelSignIn()
                }
            }
        }
    }

    // MARK: Backblaze B2

    /// Opens the Backblaze form. There is no browser step.
    func startBackblaze() {
        message = nil
        storageProvider = .backblaze
        phase = .connectBackblaze
    }

    func cancelBackblaze() {
        message = nil
        phase = .signedOut
    }

    /// Asks the engine whether the key works and which buckets it reaches.
    /// The key goes to the engine and Backblaze only. It is not stored until
    /// the person connects.
    func checkBackblazeKey(keyID: String, key: String) async -> BackblazeCheck? {
        guard !working else { return nil }
        working = true
        message = nil
        defer { working = false }
        do {
            return try await engine.post("/auth/backblaze/check", ["keyId": keyID, "applicationKey": key])
        } catch {
            message = (error as? EngineError)?.message ?? error.localizedDescription
            return nil
        }
    }

    func connectBackblaze(keyID: String, key: String, bucket: String) async {
        guard !working else { return }
        working = true
        message = nil
        defer { working = false }
        do {
            let result: SignInResult = try await engine.post("/auth/backblaze/connect",
                ["keyId": keyID, "applicationKey": key, "bucket": bucket])
            await finishSignIn(result)
        } catch {
            message = (error as? EngineError)?.message ?? error.localizedDescription
        }
    }

    func cloudflareBuckets(_ account: CloudflareAccount) async throws -> [String] {
        try await engine.post("/auth/cloudflare/buckets", ["account": account.id])
    }

    func connectCloudflare(_ account: CloudflareAccount, bucket: String) async {
        guard !working else { return }
        working = true
        message = nil
        defer { working = false }
        do {
            let result: SignInResult = try await engine.post("/auth/cloudflare/select",
                ["account": ["id": account.id, "name": account.name], "bucket": bucket])
            await finishSignIn(result)
        } catch {
            message = (error as? EngineError)?.message ?? error.localizedDescription
        }
    }

    private func finishSignIn(_ result: SignInResult) async {
        Keychain.set(result.token, for: storageProvider.keychainItem)
        status.account = result.account
        await afterSignIn()
    }

    func cancelSignIn() {
        signInTask?.cancel()
        signInCancellation = Task { _ = try? await engine.post("/auth/cancel") as Empty }
        phase = .signedOut
    }

    static var uploadQueue: URL {
        FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
            .appendingPathComponent("Sealdrive Upload Queue")
    }

    func showUploadQueue() {
        try? FileManager.default.createDirectory(at: Self.uploadQueue, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        NSWorkspace.shared.activateFileViewerSelecting([Self.uploadQueue])
    }

    func signOut() async {
        // Files still uploading only exist in the local cache, which sign-out
        // deletes. Wait for them first.
        if status.pendingUploads > 0 || status.isUploading {
            message = "Some files are still uploading. Wait for them to finish, then sign out."
            return
        }
        do {
            let _: Empty = try await engine.post("/signout")
        } catch let e as EngineError where e.kind == "uploadsPending" {
            message = e.message
            return
        } catch {
            // Going on would remove the Finder location without knowing
            // whether every file in it has uploaded.
            message = "Lockling couldn't sign out, so nothing was changed. \((error as? EngineError)?.message ?? error.localizedDescription)"
            return
        }
        Keychain.delete(storageProvider.keychainItem)
        if let id = status.vaultId { Keychain.delete(Keychain.masterKey(id)) }
        // The Finder location goes too; its downloaded copies are removed
        // with it (PRD 6.10).
        await finder.remove()
        UserDefaults.standard.removeObject(forKey: Prefs.openedFinder)
        itemCount = nil
        rootItems = []
        browsePath = ""
        status = .empty
        tab = .drive
        phase = .signedOut
    }

    // MARK: Key setup

    func createVault(password: String) async {
        await run {
            let keys: Keys = try await self.engine.post("/vault/create", ["password": password])
            Keychain.set(keys.masterKey, for: Keychain.masterKey(keys.vaultId))
            self.phase = .showRecoveryKey(keys.recoveryKey ?? "")
        }
    }

    func finishRecoveryKey() async {
        var id = status.vaultId
        if id == nil { id = try? await vaultID() }
        guard let id, let mk = Keychain.get(Keychain.masterKey(id)) else {
            phase = .unlock
            return
        }
        await connect(masterKey: mk)
    }

    private func vaultID() async throws -> String? {
        let v: VaultInfo = try await engine.get("/vault")
        return v.vaultId
    }

    func unlock(password: String) async {
        await run {
            let keys: Keys = try await self.engine.post("/vault/unlock", ["password": password])
            Keychain.set(keys.masterKey, for: Keychain.masterKey(keys.vaultId))
            await self.connect(masterKey: keys.masterKey)
        }
    }

    func recover(recoveryKey: String, newPassword: String) async {
        await run {
            let keys: Keys = try await self.engine.post("/vault/recover", ["recoveryKey": recoveryKey, "newPassword": newPassword])
            Keychain.set(keys.masterKey, for: Keychain.masterKey(keys.vaultId))
            await self.connect(masterKey: keys.masterKey)
        }
    }

    private func currentMasterKey() throws -> String {
        guard let id = status.vaultId, let mk = Keychain.get(Keychain.masterKey(id)) else {
            throw EngineError(message: "This Mac doesn't hold the key right now. Unlock Lockling first.", kind: "badKey", status: 0)
        }
        return mk
    }

    func changePassword(_ newPassword: String) async throws {
        let mk = try currentMasterKey()
        let _: Empty = try await engine.post("/vault/password", ["masterKey": mk, "newPassword": newPassword])
    }

    /// Shows a new recovery key. Nothing changes until useNewRecoveryKey.
    func startNewRecoveryKey() async {
        newKey = NewRecoveryKey()
        do {
            let r: [String: String] = try await engine.post("/vault/recovery-key/new")
            guard let key = r["recoveryKey"], !key.isEmpty else { throw EngineError(message: "Lockling couldn't make a new key. Your old one still works.", kind: "error", status: 0) }
            newKey?.key = key
        } catch {
            newKey?.error = (error as? EngineError)?.message ?? error.localizedDescription
        }
    }

    /// Makes the key on screen the one that works. The window stays open
    /// meanwhile: reading the keychain can bring up macOS's password prompt.
    func useNewRecoveryKey() async {
        guard let key = newKey?.key, newKey?.busy != true, let id = status.vaultId else { return }
        newKey?.busy = true
        newKey?.error = nil
        defer { newKey?.busy = false }
        // Not on the main thread: the prompt would freeze the app.
        let mk = await Task.detached { Keychain.get(Keychain.masterKey(id)) }.value
        guard let mk else {
            newKey?.error = "macOS didn't let Lockling read its key, so nothing changed and your old recovery key still works. Press Use This Key to try again."
            return
        }
        do {
            let r: [String: String] = try await engine.post("/vault/recovery-key", ["masterKey": mk, "recoveryKey": key])
            if let w = r["warning"], !w.isEmpty { newKey?.warning = w }
            newKey?.inUse = true
        } catch {
            let why = (error as? EngineError)?.message ?? error.localizedDescription
            newKey?.error = "The new key isn't in use yet. Keep your old one and try again. (\(why))"
        }
    }

    // MARK: Drive

    func connect(masterKey: String? = nil) async {
        let key: String
        if let masterKey { key = masterKey } else {
            guard let k = try? currentMasterKey() else { phase = .unlock; return }
            key = k
        }
        await run {
            // The engine cache only stages files on their way to and from
            // Finder now (PRD 6.7), so it stays small.
            let s: EngineStatus = try await self.engine.post("/drive/connect", [
                "masterKey": key,
                "cacheMaxSize": "2G",
            ])
            self.status = s
            await self.setUpFinder()
            // Show the drive now; the item list fills in behind it.
            Task { await self.refreshItems(force: true) }
        }
        if phase != .ready && phase != .unlock && phase != .turnOnFinder {
            phase = .ready // signed in and unlocked; the Drive tab shows the error and a Connect button
        }
    }

    /// Adds the Finder location for this vault and, until the person has
    /// turned it on in System Settings, shows that step.
    func setUpFinder() async {
        guard let id = status.vaultId else { return }
        await finder.ensure(vaultID: id, port: engine.port, token: engine.apiToken)
        phase = finder.state == .on ? .ready : .turnOnFinder
        finderChanged()
    }

    /// Settings / Drive tab: adds the Finder location again after it was
    /// removed or failed.
    func addToFinder() async {
        working = true
        defer { working = false }
        await setUpFinder()
        if case .failed(let m) = finder.state { message = m }
    }

    /// Takes Sealdrive out of Finder (Settings). Connect or Add to Finder
    /// brings it back.
    func removeFromFinder() async {
        await finder.remove()
        UserDefaults.standard.removeObject(forKey: Prefs.openedFinder)
    }

    private func finderChanged() {
        objectWillChange.send()
        guard finder.state == .on else { return }
        if phase == .turnOnFinder { phase = .ready }
        // First time on: open Finder at the drive (PRD 4, first run step 5).
        if phase == .ready, let url = finder.rootURL, !UserDefaults.standard.bool(forKey: Prefs.openedFinder) {
            UserDefaults.standard.set(true, forKey: Prefs.openedFinder)
            NSWorkspace.shared.open(url)
        }
    }

    func eject() async {
        await run {
            let s: EngineStatus = try await self.engine.post("/drive/eject")
            self.status = s
            self.itemCount = nil
            self.rootItems = []
            // Finder shows the drive as unavailable until it connects again.
            self.finder.signal()
        }
    }

    /// Shows or hides the folder for files that aren't encrypted. Returns
    /// what went wrong.
    func setUnencrypted(_ on: Bool) async -> String? {
        do {
            status = try await engine.post("/unencrypted", ["on": on])
            return nil
        } catch {
            return (error as? EngineError)?.message ?? error.localizedDescription
        }
    }

    func togglePause() {
        Task {
            let path = status.paused ? "/uploads/resume" : "/uploads/pause"
            if let s = try? await engine.post(path) as EngineStatus { status = s }
        }
    }

    /// Settings "Free up space now" (PRD 6.7): removes the downloaded copy
    /// of every opened file that isn't kept on this Mac. They stay in
    /// Finder and download again when opened.
    func freeUpSpace() async {
        working = true
        message = nil
        defer { working = false }
        let left = await finder.freeUpSpace()
        if left > 0 {
            message = left == 1 ? "1 file is open or still uploading, so its copy stayed on this Mac."
                : "\(left) files are open or still uploading, so their copies stayed on this Mac."
        }
    }

    /// True when Drive holds files that don't match Sealdrive's signed list,
    /// or the list itself was changed outside Sealdrive.
    var integrityAlarm: Bool {
        messageKind == "tampered" || !(status.integrity?.problemList.isEmpty ?? true)
    }

    /// After the person chose to keep what is in Drive now: disconnect, start a
    /// new signed list from the current files, and connect again.
    func trustCurrentFiles() async {
        if status.isUploading {
            message = "Some files are still uploading. Wait for them to finish first."
            return
        }
        guard let mk = try? currentMasterKey() else { phase = .unlock; return }
        if status.connected { await eject() }
        if message != nil && messageKind != "tampered" { return }
        await run {
            let _: Empty = try await self.engine.post("/integrity/trust", ["masterKey": mk])
        }
        if message != nil { return }
        await connect(masterKey: mk)
    }

    func reconnect() async {
        if status.connected { await eject() }
        await connect()
    }

    // MARK: Files

    func list(_ path: String) async throws -> [FileItem] {
        try await engine.list("/files", query: ["path": path])
    }

    func search(_ q: String, limit: Int = 30) async throws -> [FileItem] {
        try await engine.list("/search", query: ["q": q, "limit": String(limit)])
    }

    func delete(_ path: String) async throws {
        let _: Empty = try await engine.post("/files/delete", ["path": path])
        await refreshItems(force: true)
    }

    /// Deletes several items in one request: the engine takes them all
    /// out of the list at once and runs the Drive calls side by side.
    /// Returns the paths that failed with their error.
    func delete(_ paths: [String]) async -> [(path: String, error: Error)] {
        var failed: [(path: String, error: Error)] = []
        do {
            let r: BatchResult = try await engine.post("/files/delete", ["paths": paths])
            failed = (r.failed ?? []).map { ($0.path, EngineError(message: $0.error, kind: "error", status: 0)) }
        } catch {
            failed = paths.map { ($0, error) }
        }
        await refreshItems(force: true)
        return failed
    }

    func trash() async throws -> [DeletedItem] { try await engine.list("/trash") }

    func restoreDeleted(_ id: String) async throws {
        let _: Empty = try await engine.post("/trash/restore", ["id": id])
        await refreshItems(force: true)
    }

    func deleteForever(_ id: String) async throws {
        let _: Empty = try await engine.post("/trash/delete", ["id": id])
    }

    /// Deletes several items from Recently Deleted for good, in one
    /// request. Returns the IDs that failed with their error.
    func deleteForever(_ ids: [String]) async -> [(id: String, error: Error)] {
        do {
            let r: BatchResult = try await engine.post("/trash/delete", ["ids": ids])
            return (r.failed ?? []).map { ($0.path, EngineError(message: $0.error, kind: "error", status: 0)) }
        } catch {
            return ids.map { ($0, error) }
        }
    }

    func versions(_ path: String) async throws -> [FileVersion] {
        try await engine.list("/versions", query: ["path": path])
    }

    func restoreVersion(_ path: String, id: String, asCopy: Bool) async throws -> String {
        let r: [String: String] = try await engine.post("/versions/restore", ["path": path, "revisionId": id, "asCopy": asCopy])
        return r["path"] ?? path
    }

    func offline() async throws -> [String] { try await engine.list("/offline") }

    /// "Keep on This Mac" (PRD 6.6): the same state as Finder's Keep
    /// Downloaded. The engine marks the item pinned, Finder is told, and a
    /// kept item is downloaded now.
    func setOffline(_ path: String, keep: Bool) async throws {
        if let f = await setOffline([path], keep: keep).first { throw f.error }
    }

    /// Keep or stop keeping many items: one request, one signal to Finder,
    /// then the downloads start in the background, four at a time.
    func setOffline(_ paths: [String], keep: Bool) async -> [(path: String, error: Error)] {
        guard !paths.isEmpty else { return [] }
        let r: BatchResult
        do {
            r = try await engine.post("/offline", ["paths": paths, "keep": keep])
        } catch {
            return paths.map { ($0, error) }
        }
        finder.signal()
        if keep, let items = r.items, !items.isEmpty {
            let finder = self.finder
            Task {
                var queue = items[...]
                await withTaskGroup(of: Void.self) { group in
                    func next() {
                        guard let item = queue.popFirst() else { return }
                        group.addTask { await finder.download(itemID: item.id) }
                    }
                    for _ in 0..<4 { next() }
                    for await _ in group { next() }
                }
            }
        }
        return (r.failed ?? []).map { ($0.path, EngineError(message: $0.error, kind: "error", status: 0)) }
    }

    /// Where Finder shows a file or folder of the drive.
    func url(for path: String) async -> URL? {
        if path.isEmpty { return finderURL }
        guard finder.state == .on,
              let item = try? await engine.get("/fp/lookup", query: ["path": path]) as FinderItem else { return nil }
        return await finder.url(forItemID: item.id)
    }

    func open(_ path: String) {
        Task {
            guard let u = await url(for: path) else { finderMissing(); return }
            NSWorkspace.shared.open(u)
        }
    }

    func reveal(_ path: String) {
        Task {
            guard let u = await url(for: path) else { finderMissing(); return }
            if path.isEmpty { NSWorkspace.shared.open(u) } else { NSWorkspace.shared.activateFileViewerSelecting([u]) }
        }
    }

    func openDrive() {
        if let u = finderURL { NSWorkspace.shared.open(u) } else { finderMissing() }
    }

    private func finderMissing() {
        if finder.state == .on {
            message = "Finder hasn't shown that item yet. Try again in a moment."
        } else {
            tab = .settings
            message = "Turn Lockling on in Finder first (Settings, Finder)."
        }
    }

    // MARK: Drops

    /// Files dropped on the menu bar icon or the drop area are copied into
    /// the Finder location, which uploads them like any other new file.
    /// `folder` is a path inside the drive ("" is the top).
    func handleDrop(_ urls: [URL], into folder: String = "") {
        guard let root = finderURL else {
            message = "Turn Lockling on in Finder first, then drop your files again."
            return
        }
        let base = folder.isEmpty ? root : root.appendingPathComponent(folder, isDirectory: true)
        for src in urls where src.isFileURL {
            let item = DropFile(name: src.lastPathComponent)
            dropFiles.append(item)
            let dest = Self.freeName(for: src.lastPathComponent, in: base)
            Task.detached(priority: .userInitiated) {
                var failure: String?
                do { try FileManager.default.copyItem(at: src, to: dest) } catch { failure = error.localizedDescription }
                let result = failure
                await MainActor.run {
                    if let i = self.dropFiles.firstIndex(where: { $0.id == item.id }) {
                        self.dropFiles[i].saved = result == nil
                        self.dropFiles[i].failed = result
                    }
                    self.clearDropsLater()
                }
            }
        }
    }

    func handleDrop(providers: [NSItemProvider], into folder: String = "") {
        for p in providers {
            _ = p.loadObject(ofClass: URL.self) { url, _ in
                guard let url else { return }
                Task { @MainActor in self.handleDrop([url], into: folder) }
            }
        }
    }

    /// The local copy of a drive item in the Finder location. Opening it
    /// downloads it on demand.
    func localURL(for path: String) -> URL? {
        guard let root = finderURL else { return nil }
        return path.isEmpty ? root : root.appendingPathComponent(path)
    }

    private func clearDropsLater() {
        guard dropFiles.allSatisfy({ $0.saved || $0.failed != nil }) else { return }
        Task {
            try? await Task.sleep(nanoseconds: 6_000_000_000)
            if dropFiles.allSatisfy({ $0.saved || $0.failed != nil }) { dropFiles.removeAll() }
        }
    }

    nonisolated static func freeName(for name: String, in dir: URL) -> URL {
        let fm = FileManager.default
        var candidate = dir.appendingPathComponent(name)
        let ext = (name as NSString).pathExtension
        let stem = (name as NSString).deletingPathExtension
        var n = 2
        while fm.fileExists(atPath: candidate.path) {
            candidate = dir.appendingPathComponent(ext.isEmpty ? "\(stem) \(n)" : "\(stem) \(n).\(ext)")
            n += 1
        }
        return candidate
    }

    // MARK: Status polling

    private func startPolling() {
        pollTask?.cancel()
        pollTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                await self.poll()
                let busy = self.status.isUploading
                try? await Task.sleep(nanoseconds: busy ? 1_000_000_000 : 3_000_000_000)
            }
        }
    }

    private func poll() async {
        guard engine.isRunning, let s = try? await engine.get("/status") as EngineStatus else { return }
        // Keep refreshed cloud credentials in the Keychain.
        if s.signedIn && s.tokenGen != lastTokenGen {
            if let r = try? await engine.get("/session/token") as [String: AnyCodable],
               let tok = r["token"]?.string, !tok.isEmpty,
               r["provider"]?.string == storageProvider.rawValue,
               phase != .signedOut {
                Keychain.set(tok, for: storageProvider.keychainItem)
                lastTokenGen = s.tokenGen
            }
        }
        updateRate(s)
        updateHistory(s)
        if let n = s.exposed, let name = s.exposedName, n > (status.exposed ?? 0) {
            message = "“\(name)” moved to “Not Encrypted”, so it is now stored without encryption. A copy of what was there before stays in Recently Deleted."
        }
        status = s
        stayAwake(s.isUploading && !s.paused && s.connected)
        finder.engineConnected(s.connected)
        finder.engineAnchor(s.fpAnchor)
        await refreshItems(force: false)
        await finder.measure()
        if s.connected { finder.retryFailed() }
        await resendLostFiles()
        await finder.repairRefusedReads { ids in
            let _: Empty = try await self.engine.post("/fp/renew", ["ids": ids])
        }
    }

    /// Files that never reached the cloud and that the upload queue lost (its
    /// folder was emptied, say): Finder still has them, so they are sent
    /// again from there.
    private func resendLostFiles() async {
        struct Lost: Decodable { var id: String; var size: Int64; var contentVersion: String }
        struct Page: Decodable { var items: [Lost]? }
        guard status.connected, finder.state == .on, Date().timeIntervalSince(lastLostCheck) > 60 else { return }
        lastLostCheck = Date()
        guard let page: Page = try? await engine.get("/fp/unsent") else { return }
        for lost in page.items ?? [] {
            guard let url = await finder.url(forItemID: lost.id),
                  let v = try? url.resourceValues(forKeys: [.fileSizeKey, .totalFileAllocatedSizeKey]),
                  Int64(v.fileSize ?? -1) == lost.size, lost.size == 0 || (v.totalFileAllocatedSize ?? 0) > 0 else { continue }
            try? await engine.upload(url, itemID: lost.id, base: lost.contentVersion)
        }
    }
    private var lastLostCheck = Date.distantPast

    /// Keeps a plugged-in Mac from falling asleep by itself while files
    /// upload. Closing the lid still sleeps; the uploads go on afterwards.
    private func stayAwake(_ uploading: Bool) {
        let want = uploading && IOPSCopyExternalPowerAdapterDetails() != nil
        if want, awake == nil {
            awake = ProcessInfo.processInfo.beginActivity(options: .idleSystemSleepDisabled, reason: "Uploading files")
        } else if !want, let a = awake {
            ProcessInfo.processInfo.endActivity(a)
            awake = nil
        }
    }
    private var awake: NSObjectProtocol?

    /// Adds what happened since the last look to the upload graph.
    private func updateHistory(_ s: EngineStatus) {
        let was = status
        guard was.connected, s.connected else { return }
        var bytes: Int64 = 0
        if s.pendingUploads == 0, was.pendingUploads > 0 {
            bytes = (was.waitingBytes ?? 0) - (was.uploadSent ?? 0) // the rest of it
        } else if s.pendingUploads > 0, was.pendingUploads > 0 {
            bytes = s.uploadDone + (s.uploadSent ?? 0) - was.uploadDone - (was.uploadSent ?? 0)
        }
        // Files added meanwhile hide some that finished; never the reverse.
        uploadHistory.add(bytes: bytes, files: was.pendingUploads - s.pendingUploads, at: Date())
    }

    private func updateRate(_ s: EngineStatus) {
        let now = Date()
        defer { lastSample = (now, s.uploadDone + (s.uploadSent ?? 0)) }
        guard s.isUploading, !s.paused, let last = lastSample else {
            if !s.isUploading { uploadRate = 0 }
            return
        }
        let dt = now.timeIntervalSince(last.time)
        let db = Double(s.uploadDone + (s.uploadSent ?? 0) - last.done)
        guard dt > 0.2, db >= 0 else { return }
        let r = db / dt
        uploadRate = uploadRate == 0 ? r : uploadRate * 0.7 + r * 0.3
    }

    func refreshItems(force: Bool) async {
        guard status.connected else { itemCount = nil; rootItems = []; return }
        guard force || Date().timeIntervalSince(lastItemsRefresh) > 10 else { return }
        lastItemsRefresh = Date()
        if let items = try? await list("") {
            itemCount = items.count
            rootItems = items
        }
    }

    func navigateToFolder(_ path: String) {
        browsePath = path
        tab = .files
    }

    var driveSummary: String {
        let items = itemCount.map(Fmt.items) ?? "—"
        return "\(items) · \(Fmt.bytes(finder.onMacBytes)) on this Mac"
    }

    var uploadHeadline: String {
        let n = max(status.uploadList.count, status.pendingUploads)
        let files = n == 1 ? "1 file" : "\(n) files"
        if status.paused { return "Paused · \(files) waiting" }
        let left = status.uploadBytes - status.uploadDone - (status.uploadSent ?? 0)
        if uploadRate > 1, left > 0 {
            return "Uploading \(files) · \(Fmt.duration(Double(left) / uploadRate)) left"
        }
        return "Uploading \(files)"
    }

    // MARK: Helpers

    /// Runs an action, keeping `working` and `message` up to date.
    func run(_ action: @MainActor @escaping () async throws -> Void) async {
        working = true
        message = nil
        messageKind = nil
        defer { working = false }
        do { try await action() } catch {
            message = (error as? EngineError)?.message ?? error.localizedDescription
            messageKind = (error as? EngineError)?.kind
        }
    }

    // MARK: Open at login

    var opensAtLogin: Bool { SMAppService.mainApp.status == .enabled }

    func setOpensAtLogin(_ on: Bool) {
        do {
            if on { try SMAppService.mainApp.register() } else { try SMAppService.mainApp.unregister() }
        } catch {
            message = "Couldn't change Open at login: \(error.localizedDescription)"
        }
        objectWillChange.send()
    }
}

/// Minimal "any JSON value" for small replies with mixed types.
struct AnyCodable: Decodable {
    let value: Any?
    var string: String? { value as? String }
    init(from decoder: Decoder) throws {
        let c = try decoder.singleValueContainer()
        if c.decodeNil() { value = nil }
        else if let b = try? c.decode(Bool.self) { value = b }
        else if let i = try? c.decode(Int.self) { value = i }
        else if let d = try? c.decode(Double.self) { value = d }
        else if let s = try? c.decode(String.self) { value = s }
        else { value = nil }
    }
}
