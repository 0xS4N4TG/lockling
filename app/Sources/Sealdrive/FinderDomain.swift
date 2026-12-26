import AppKit
import FileProvider

/// The Sealdrive location in Finder: the File Provider domain the app adds,
/// whether the person has turned it on in System Settings, and the calls
/// that act on it (PRD 4, 6.6 to 6.10).
@MainActor
final class FinderDomain: ObservableObject {
    enum State: Equatable {
        case none       // no domain added yet
        case off        // added, waiting for the person to turn it on
        case on
        case failed(String)
    }

    @Published private(set) var state: State = .none
    @Published private(set) var rootURL: URL?
    /// Bytes of opened files kept on this Mac in the Finder location.
    @Published private(set) var onMacBytes: Int64 = 0

    private var domain: NSFileProviderDomain?
    private var observer: NSObjectProtocol?
    private var lastAnchor: String?
    private var watchTask: Task<Void, Never>?
    private var sizeTask: Task<Void, Never>?
    private var lastSize = Date.distantPast

    /// The name Finder's sidebar and System Settings show for the location.
    /// The domain identifier ("vault-<id>") is separate and never changes.
    static let displayName = "Lockling"

    static let settingsURL = URL(string: "x-apple.systempreferences:com.apple.LoginItems-Settings.extension")!

    init() {
        // NSFileProviderDomainDidChange is iOS-only, so on the Mac look
        // again whenever Sealdrive comes to the front (the user may have
        // turned the switch off in System Settings). While the switch is
        // off, watchWhileOff also checks every 2 seconds.
        observer = NotificationCenter.default.addObserver(forName: NSApplication.didBecomeActiveNotification, object: nil, queue: .main) { [weak self] _ in
            Task { @MainActor in await self?.refresh() }
        }
    }

    /// The engine calls the drive's top folder "root" and the bin "trash";
    /// Finder has its own names for both.
    static func itemIdentifier(_ engineID: String) -> NSFileProviderItemIdentifier {
        switch engineID {
        case "root": return .rootContainer
        case "trash": return .trashContainer
        default: return NSFileProviderItemIdentifier(engineID)
        }
    }

    static func identifier(vaultID: String) -> NSFileProviderDomainIdentifier {
        NSFileProviderDomainIdentifier("vault-" + vaultID)
    }

    private var manager: NSFileProviderManager? {
        domain.flatMap { NSFileProviderManager(for: $0) }
    }

    // MARK: Adding and removing

    /// Adds the domain for this vault if it isn't there, removing any left
    /// from another vault, then reads its state.
    func ensure(vaultID: String, port: Int, token: String) async {
        let id = Self.identifier(vaultID: vaultID)
        do {
            let existing = try await NSFileProviderManager.domains()
            for d in existing where d.identifier != id {
                await Self.removeKeepingUnsaved(d)
            }
            // Always build the domain from the current display name rather
            // than reusing the registered object. NSFileProviderDomain's
            // displayName is read-only, and FileProvider documents that
            // add() on an identifier that already exists "will update the
            // display name and hidden state of the domain and succeed". So
            // an install that still shows the old name ("Sealdrive") is
            // renamed in place by this same call: no remove, so the
            // domain's local state (downloaded copies, Keep Downloaded
            // pins) is untouched, and the identifier never changes.
            let d = NSFileProviderDomain(identifier: id, displayName: Self.displayName)
            // Finder's Trash shows Recently Deleted (PRD 6.5): the Drive bin, or the
            // trash folder in the person's own R2, B2 or Dropbox storage.
            d.supportsSyncingTrash = true
            if #available(macOS 15.0, *) {
                // Fallback for the extension if it can't read
                // fp-endpoint.json (PRD 5.2, method A).
                d.userInfo = ["port": port, "token": token]
            }
            // Adding again updates userInfo; it is harmless when unchanged.
            try await NSFileProviderManager.add(d)
            domain = d
            await renameIfStale(d, id: id, port: port, token: token)
            await refresh()
        } catch {
            state = .failed("Couldn't add Lockling to Finder: \(error.localizedDescription)")
        }
    }

    /// Safety net for the rename: if add() left the registered display name
    /// as it was (it should not), remove the domain keeping its downloaded
    /// data and add it again under the same identifier. Tried once per Mac
    /// (remembered in UserDefaults), so a system that keeps reporting an
    /// old name can never make this loop on every launch.
    private func renameIfStale(_ wanted: NSFileProviderDomain, id: NSFileProviderDomainIdentifier, port: Int, token: String) async {
        let key = "finderDomainRenameFallbackTried"
        guard !UserDefaults.standard.bool(forKey: key),
              let now = try? await NSFileProviderManager.domains(),
              let registered = now.first(where: { $0.identifier == id }),
              registered.displayName != Self.displayName else { return }
        UserDefaults.standard.set(true, forKey: key)
        do {
            _ = try await NSFileProviderManager.remove(registered, mode: .preserveDownloadedUserData)
            try await NSFileProviderManager.add(wanted)
        } catch {
            // Leave the old name rather than fail the whole launch.
        }
    }

    /// Removes a location but not files macOS hasn't handed to the engine
    /// yet: a plain remove deletes those, and nothing else has them. macOS
    /// moves them to a folder, which is shown so they aren't overlooked.
    private static func removeKeepingUnsaved(_ d: NSFileProviderDomain) async {
        guard let kept = try? await NSFileProviderManager.remove(d, mode: .preserveDirtyUserData) else { return }
        let inside = (try? FileManager.default.contentsOfDirectory(atPath: kept.path)) ?? []
        if !inside.isEmpty { NSWorkspace.shared.activateFileViewerSelecting([kept]) }
    }

    /// Removes the Lockling location from Finder. Files still waiting to
    /// upload stay with the engine, which has its own copies.
    func remove() async {
        watchTask?.cancel()
        let domains = (try? await NSFileProviderManager.domains()) ?? []
        for d in domains {
            await Self.removeKeepingUnsaved(d)
        }
        domain = nil
        rootURL = nil
        lastAnchor = nil
        onMacBytes = 0
        state = .none
    }

    // MARK: State

    /// Reads userEnabled and, when on, where Finder shows the drive.
    func refresh() async {
        guard let current = domain else { state = .none; return }
        do {
            let all = try await NSFileProviderManager.domains()
            guard let d = all.first(where: { $0.identifier == current.identifier }) else {
                state = .none
                return
            }
            domain = d
            if !d.userEnabled {
                state = .off
                rootURL = nil
                watchWhileOff()
                return
            }
            if let m = NSFileProviderManager(for: d) {
                rootURL = try? await m.getUserVisibleURL(for: .rootContainer)
            }
            state = .on
        } catch {
            state = .failed(error.localizedDescription)
        }
    }

    /// While the onboarding screen waits for the switch in System Settings,
    /// look again every 2 seconds in case the notification doesn't come.
    private func watchWhileOff() {
        guard watchTask == nil else { return }
        watchTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(nanoseconds: 2_000_000_000)
                guard let self else { return }
                if self.state != .off { break }
                await self.refresh()
            }
            self?.watchTask = nil
        }
    }

    func openSystemSettings() {
        NSWorkspace.shared.open(Self.settingsURL)
    }

    // MARK: Changes

    /// Called with every engine status. When the engine's change anchor
    /// moves, Finder is told to ask for the changes (PRD 6.2).
    func engineAnchor(_ anchor: String?) {
        guard state == .on, let anchor, anchor != lastAnchor else { return }
        lastAnchor = anchor
        signal()
    }

    /// macOS puts off items that failed because the server couldn't be
    /// reached or was full. Tell it now and then that it may try again.
    func retryFailed() {
        guard state == .on, let m = manager, Date().timeIntervalSince(lastRetry) > 120 else { return }
        lastRetry = Date()
        for code in [NSFileProviderError.serverUnreachable, .insufficientQuota, .notAuthenticated] {
            m.signalErrorResolved(NSFileProviderError(code)) { _ in }
        }
    }
    private var lastRetry = Date.distantPast

    /// While the drive is locked the extension answers notAuthenticated,
    /// and macOS then stops asking it about those items. Disconnect the
    /// domain while locked (Finder shows the reason) and reconnect on unlock,
    /// which makes the system try again.
    private var lastConnected: Bool?
    func engineConnected(_ connected: Bool) {
        guard state == .on, let m = manager, connected != lastConnected else { return }
        lastConnected = connected
        if connected {
            m.reconnect { _ in }
            m.signalEnumerator(for: .workingSet) { _ in }
        } else {
            m.disconnect(reason: "Lockling is locked. Open Lockling to unlock it.", options: .temporary) { _ in }
        }
    }

    func signal() {
        guard let m = manager else { return }
        m.signalEnumerator(for: .workingSet) { _ in }
    }

    // MARK: Finder locations

    /// The Finder URL of an item, by its engine ID ("root" for the top).
    func url(forItemID id: String) async -> URL? {
        guard state == .on, let m = manager else { return nil }
        return try? await m.getUserVisibleURL(for: Self.itemIdentifier(id))
    }

    // MARK: Space (PRD 6.6, 6.7)

    /// Asks the system to download an item now (used with Keep on This Mac).
    func download(itemID id: String) async {
        guard let m = manager else { return }
        try? await m.requestDownloadForItem(withIdentifier: Self.itemIdentifier(id), requestedRange: nil)
    }

    /// Removes the downloaded copy of every opened file that isn't kept on
    /// this Mac. Returns how many could not be removed (open or pinned).
    func freeUpSpace() async -> Int {
        guard let m = manager else { return 0 }
        let items = await MaterializedItems.list(m)
        var failed = 0
        for item in items {
            let policy: NSFileProviderContentPolicy? = item.contentPolicy
            if policy == .downloadEagerlyAndKeepDownloaded { continue }
            if item.isUploaded == false { continue } // not in the cloud yet
            if item.itemIdentifier == .rootContainer || item.itemIdentifier == .trashContainer { continue }
            do {
                try await m.evictItem(identifier: item.itemIdentifier)
            } catch {
                failed += 1
            }
        }
        await measure(force: true)
        return failed
    }

    /// Before 0.1.7 the extension answered streaming reads with a file macOS
    /// refuses. macOS keeps that refused answer for as long as the file's
    /// content version stays the same, so a file someone tried to open then
    /// would never open again. The engine gives such files a new version,
    /// once per drive (`renew`). Which ones were tried can't be told, so it
    /// covers every file with no copy on this Mac: they hold no local data
    /// or edits, and files that do are left alone.
    func repairRefusedReads(renew: ([String]) async throws -> Void) async {
        guard state == .on, lastConnected == true, let d = domain, let root = rootURL, !repairing else { return }
        let key = "refusedReadsRepaired-" + d.identifier.rawValue
        guard !UserDefaults.standard.bool(forKey: key) else { return }
        repairing = true
        defer { repairing = false }
        let urls = await Task.detached(priority: .utility) { () -> [URL]? in
            let keys: Set<URLResourceKey> = [.totalFileAllocatedSizeKey, .fileSizeKey, .isRegularFileKey]
            var complete = true
            guard let e = FileManager.default.enumerator(at: root, includingPropertiesForKeys: Array(keys), options: [],
                                                         errorHandler: { _, _ in complete = false; return true }) else { return nil }
            var found: [URL] = []
            for case let u as URL in e {
                guard let v = try? u.resourceValues(forKeys: keys), v.isRegularFile == true else { continue }
                if (v.fileSize ?? 0) > 0, v.totalFileAllocatedSize == 0 { found.append(u) }
            }
            return complete ? found : nil // a folder couldn't be listed: try again later
        }.value
        guard let urls else { return }
        var ids: [String] = []
        for u in urls {
            if let (id, _) = try? await NSFileProviderManager.identifierForUserVisibleFile(at: u) { ids.append(id.rawValue) }
        }
        do {
            for i in stride(from: 0, to: ids.count, by: 1000) {
                try await renew(Array(ids[i..<min(i + 1000, ids.count)]))
            }
            UserDefaults.standard.set(true, forKey: key)
            if !ids.isEmpty { signal() }
        } catch {
            // The engine went away; the next status tries again.
        }
    }
    private var repairing = false

    /// Adds up the space opened files take in the Finder location. It walks
    /// the folder, so it runs at most every 30 seconds.
    func measure(force: Bool = false) async {
        guard let root = rootURL, sizeTask == nil else { return }
        guard force || Date().timeIntervalSince(lastSize) > 30 else { return }
        lastSize = Date()
        let task = Task.detached(priority: .utility) { () -> Int64 in
            var total: Int64 = 0
            let keys: [URLResourceKey] = [.totalFileAllocatedSizeKey, .isRegularFileKey]
            guard let e = FileManager.default.enumerator(at: root, includingPropertiesForKeys: keys, options: [], errorHandler: { _, _ in true }) else { return 0 }
            for case let u as URL in e {
                if let v = try? u.resourceValues(forKeys: Set(keys)), v.isRegularFile == true {
                    total += Int64(v.totalFileAllocatedSize ?? 0)
                }
            }
            return total
        }
        sizeTask = Task { _ = await task.value }
        onMacBytes = await task.value
        sizeTask = nil
    }
}

/// Collects the items the system has downloaded, through the manager's
/// enumerator for materialized items.
private final class MaterializedItems: NSObject, NSFileProviderEnumerationObserver {
    private var items: [NSFileProviderItem] = []
    private var cont: CheckedContinuation<[NSFileProviderItem], Never>?
    private let enumerator: NSFileProviderEnumerator

    private init(_ e: NSFileProviderEnumerator) {
        enumerator = e
    }

    static func list(_ m: NSFileProviderManager) async -> [NSFileProviderItem] {
        let c = MaterializedItems(m.enumeratorForMaterializedItems())
        return await withCheckedContinuation { cont in
            c.cont = cont
            c.enumerator.enumerateItems(for: c, startingAt: NSFileProviderPage.initialPageSortedByName as NSFileProviderPage)
        }
    }

    func didEnumerate(_ updatedItems: [NSFileProviderItem]) {
        items.append(contentsOf: updatedItems)
    }

    func finishEnumerating(upTo nextPage: NSFileProviderPage?) {
        if let nextPage {
            enumerator.enumerateItems(for: self, startingAt: nextPage)
            return
        }
        done()
    }

    func finishEnumeratingWithError(_ error: Error) {
        done()
    }

    private func done() {
        enumerator.invalidate()
        cont?.resume(returning: items)
        cont = nil
    }
}
