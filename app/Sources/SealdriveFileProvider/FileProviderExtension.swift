import AppKit
import FileProvider
import Foundation
import UniformTypeIdentifiers

/// Sealdrive's Finder extension. It holds no keys and does no crypto: it
/// turns File Provider calls into requests to sealdrive-engine's /fp API,
/// which decrypts and encrypts (PRD 5.1).
final class FileProviderExtension: NSObject, NSFileProviderReplicatedExtension, NSFileProviderPartialContentFetching, NSFileProviderCustomAction {
    let domain: NSFileProviderDomain
    let api: EngineAPI

    /// Smallest range fetched for streaming, so a player reading ahead
    /// doesn't make tiny requests.
    static let minChunk: Int64 = 4 << 20

    required init(domain: NSFileProviderDomain) {
        self.domain = domain
        api = EngineAPI(domain: domain)
        super.init()
    }

    func invalidate() {
        api.invalidate()
    }

    /// Where downloads are written before the system takes them: the
    /// domain's own temporary folder, on the same volume as the files.
    private func tempDir() throws -> URL {
        if let m = NSFileProviderManager(for: domain) {
            return try m.temporaryDirectoryURL()
        }
        return FileManager.default.temporaryDirectory
    }

    // MARK: Reading

    func item(for identifier: NSFileProviderItemIdentifier, request: NSFileProviderRequest,
              completionHandler: @escaping (NSFileProviderItem?, Error?) -> Void) -> Progress {
        let progress = Progress(totalUnitCount: 1)
        Task {
            do {
                let d = try await api.item(FPItem.engineID(identifier))
                progress.completedUnitCount = 1
                completionHandler(FPItem(d), nil)
            } catch {
                completionHandler(nil, api.finderError(error))
            }
        }
        return progress
    }

    func fetchContents(for itemIdentifier: NSFileProviderItemIdentifier, version requestedVersion: NSFileProviderItemVersion?,
                       request: NSFileProviderRequest,
                       completionHandler: @escaping (URL?, NSFileProviderItem?, Error?) -> Void) -> Progress {
        let progress = Progress(totalUnitCount: 100)
        let id = FPItem.engineID(itemIdentifier)
        Task {
            do {
                let dir = try tempDir()
                // Fetch the newest version. If it changes while downloading,
                // start once more from the new one.
                var attempt = 0
                while true {
                    let item = try await api.item(id)
                    do {
                        let url = try await api.download(id: id, version: item.contentVersion, range: nil, into: dir, progress: progress)
                        progress.completedUnitCount = progress.totalUnitCount
                        completionHandler(url, FPItem(item), nil)
                        return
                    } catch EngineAPIError.versionChanged where attempt == 0 {
                        attempt += 1
                    }
                }
            } catch {
                completionHandler(nil, nil, api.finderError(error))
            }
        }
        return progress
    }

    /// Streaming (PRD 6.3): only the bytes asked for, rounded out to the
    /// alignment and to at least 4 MiB, written at their offset in a
    /// sparse file that ends where they end.
    func fetchPartialContents(for itemIdentifier: NSFileProviderItemIdentifier, version requestedVersion: NSFileProviderItemVersion,
                              request: NSFileProviderRequest, minimalRange requestedRange: NSRange, aligningTo alignment: Int,
                              options: NSFileProviderFetchContentsOptions = [],
                              completionHandler: @escaping (URL?, NSFileProviderItem?, NSRange, NSFileProviderMaterializationFlags, Error?) -> Void) -> Progress {
        let progress = Progress(totalUnitCount: 100)
        let id = FPItem.engineID(itemIdentifier)
        let version = String(decoding: requestedVersion.contentVersion, as: UTF8.self)
        Task {
            do {
                let dir = try tempDir()
                let item = try await api.item(id)
                guard item.contentVersion == version else { throw EngineAPIError.versionChanged }
                let size = item.size
                let out = dir.appendingPathComponent(UUID().uuidString)
                guard FileManager.default.createFile(atPath: out.path, contents: nil) else {
                    throw CocoaError(.fileWriteUnknown)
                }
                if size == 0 {
                    completionHandler(out, FPItem(item), NSRange(location: 0, length: 0), [], nil)
                    return
                }
                let a = Int64(max(alignment, 1))
                let start = Int64(requestedRange.location) / a * a
                var end = Int64(requestedRange.location) + Int64(requestedRange.length)
                end = max(end, start + Self.minChunk)
                end = (end + a - 1) / a * a
                end = min(end, size)
                guard start < end else { throw NSFileProviderError(.cannotSynchronize) }

                let part = try await api.download(id: id, version: version, range: start..<end, into: dir, progress: progress)
                defer { try? FileManager.default.removeItem(at: part) }
                let w = try FileHandle(forWritingTo: out)
                defer { try? w.close() }
                try w.seek(toOffset: UInt64(start))
                let r = try FileHandle(forReadingFrom: part)
                defer { try? r.close() }
                var written: Int64 = 0
                while let chunk = try r.read(upToCount: 1 << 20), !chunk.isEmpty {
                    try w.write(contentsOf: chunk)
                    written += Int64(chunk.count)
                }
                guard written == end - start else { throw NSFileProviderError(.serverUnreachable) }
                progress.completedUnitCount = progress.totalUnitCount
                // The file must end exactly where the fetched range ends.
                // The header says anything past it is ignored, but macOS
                // refuses a longer file ("extent length is not as
                // expected", cannotMaterialize), keeps the refused reply
                // and fails every later read of the file with it. Writing
                // nothing past `end` gives the right length.
                let fetched = NSRange(location: Int(start), length: Int(end - start))
                completionHandler(out, FPItem(item), fetched, [], nil)
            } catch {
                completionHandler(nil, nil, NSRange(location: 0, length: 0), [], api.finderError(error))
            }
        }
        return progress
    }

    func enumerator(for containerItemIdentifier: NSFileProviderItemIdentifier, request: NSFileProviderRequest) throws -> NSFileProviderEnumerator {
        FPEnumerator(container: containerItemIdentifier, api: api)
    }

    // MARK: Writing (phase 3)

    // MARK: Writing (PRD 6.4, 6.5)

    /// Tells Finder to ask for changes now, so a conflicted copy or a
    /// rename the engine chose shows up without waiting.
    private func signalChanges() {
        NSFileProviderManager(for: domain)?.signalEnumerator(for: .workingSet) { _ in }
    }

    private static func version(_ d: Data) -> String { String(decoding: d, as: UTF8.self) }

    private static func unsupported(_ what: String) -> Error {
        NSError(domain: NSCocoaErrorDomain, code: NSFeatureUnsupportedError,
                userInfo: [NSLocalizedDescriptionKey: "Lockling can't store \(what)."])
    }

    /// The template's modification date, when Finder sent one.
    private static func modTime(_ item: NSFileProviderItem, _ fields: NSFileProviderItemFields) -> Date? {
        guard fields.contains(.contentModificationDate) else { return nil }
        let d: Date? = item.contentModificationDate ?? nil
        return d
    }

    /// Whether macOS handed over the content it says the item has. After a
    /// broken connection it can repeat a request without it. Saving that
    /// would make an empty file, and macOS would take the real one for
    /// uploaded and may remove it from this Mac.
    private static func hasContent(_ url: URL?, of item: NSFileProviderItem) -> Bool {
        let told: NSNumber? = item.documentSize ?? nil
        guard let url else { return told?.int64Value == 0 }
        var st = stat()
        guard stat(url.path, &st) == 0 else { return false }
        return st.st_size > 0 || (told?.int64Value ?? 0) == 0
    }

    /// The file an earlier try of this request already saved, if it did:
    /// the same name, size and date (the engine keeps whole seconds).
    private func alreadySaved(_ item: NSFileProviderItem, in parent: String) async throws -> FPItemData? {
        guard let size: NSNumber = item.documentSize ?? nil,
              let date: Date = item.contentModificationDate ?? nil,
              let hit = try await existing(named: item.filename, in: parent), !hit.dir,
              hit.size == size.int64Value,
              abs(hit.modTime.timeIntervalSince(date)) < 1.001 else { return nil }
        return hit
    }

    /// Finds an item by name in a folder; used when the system re-imports
    /// items that may already be in the drive.
    private func existing(named name: String, in parent: String) async throws -> FPItemData? {
        var page = ""
        repeat {
            let p = try await api.children(of: parent, page: page)
            if let hit = p.items.first(where: { $0.name == name }) { return hit }
            page = p.next ?? ""
        } while !page.isEmpty
        return nil
    }

    func createItem(basedOn itemTemplate: NSFileProviderItem, fields: NSFileProviderItemFields, contents url: URL?,
                    options: NSFileProviderCreateItemOptions = [], request: NSFileProviderRequest,
                    completionHandler: @escaping (NSFileProviderItem?, NSFileProviderItemFields, Bool, Error?) -> Void) -> Progress {
        let progress = Progress(totalUnitCount: 100)
        let parent = FPItem.engineID(itemTemplate.parentItemIdentifier)
        let name = itemTemplate.filename
        let type: UTType? = itemTemplate.contentType ?? nil
        Task {
            do {
                if parent == FPItem.engineID(.trashContainer) {
                    throw Self.unsupported("new items in the bin")
                }
                // macOS litter (Finder view settings, AppleDouble metadata):
                // keep it on this Mac only, never encrypt and upload it.
                if name == ".DS_Store" || name.hasPrefix("._") {
                    throw NSFileProviderError(.excludedFromSync)
                }
                if let type, type.conforms(to: .symbolicLink) || type.conforms(to: .aliasFile) {
                    throw Self.unsupported("links or aliases")
                }
                let made: FPItemData
                if type?.conforms(to: .folder) == true && type?.conforms(to: .package) != true {
                    do {
                        made = try await api.makeFolder(parent: parent, name: name)
                    } catch let e as NSError where e.domain == NSFileProviderErrorDomain
                        && e.code == NSFileProviderError.filenameCollision.rawValue
                        && options.contains(.mayAlreadyExist) {
                        // Re-import: the folder is already in the drive.
                        guard let hit = try await existing(named: name, in: parent), hit.dir else { throw e }
                        made = hit
                    }
                } else {
                    if options.contains(.mayAlreadyExist), url == nil {
                        // A re-import of a file that has no content on this
                        // Mac: it can only be the drive's. Never make an
                        // empty one in its place.
                        guard let hit = try await existing(named: name, in: parent), !hit.dir else {
                            throw NSFileProviderError(.noSuchItem)
                        }
                        made = hit
                    } else if !Self.hasContent(url, of: itemTemplate) {
                        guard let hit = try await alreadySaved(itemTemplate, in: parent) else {
                            fpLog.error("macOS sent a new file without its content; asking again")
                            throw NSFileProviderError(.serverUnreachable) // macOS tries again
                        }
                        made = hit
                    } else {
                        // With content, the engine compares it: the same
                        // name and size don't make it the same file.
                        let w = try await api.create(parent: parent, name: name, contents: url,
                                                     modTime: Self.modTime(itemTemplate, fields), progress: progress)
                        made = w.item
                        if made.name != name { signalChanges() }
                    }
                }
                progress.completedUnitCount = progress.totalUnitCount
                completionHandler(FPItem(made), [], false, nil)
            } catch {
                completionHandler(nil, [], false, api.finderError(error))
            }
        }
        return progress
    }

    func modifyItem(_ item: NSFileProviderItem, baseVersion version: NSFileProviderItemVersion, changedFields: NSFileProviderItemFields,
                    contents newContents: URL?, options: NSFileProviderModifyItemOptions = [], request: NSFileProviderRequest,
                    completionHandler: @escaping (NSFileProviderItem?, NSFileProviderItemFields, Bool, Error?) -> Void) -> Progress {
        let progress = Progress(totalUnitCount: 100)
        let id = FPItem.engineID(item.itemIdentifier)
        let base = Self.version(version.contentVersion)
        let policy: NSFileProviderContentPolicy? = item.contentPolicy
        Task {
            do {
                var current = try await api.item(id)
                var fetchAgain = false

                // New content. If the drive's copy changed since this Mac's,
                // the engine keeps both: this upload becomes a conflicted
                // copy and Finder fetches the drive's version.
                if changedFields.contains(.contents), !current.dir {
                    // Without its content a file would be saved empty.
                    guard Self.hasContent(newContents, of: item) else {
                        fpLog.error("macOS sent an edit without its content; asking again")
                        throw NSFileProviderError(.serverUnreachable) // macOS tries again
                    }
                    let w = try await api.write(id: id, base: base, contents: newContents,
                                                modTime: Self.modTime(item, changedFields), progress: progress)
                    current = w.item
                    if w.conflict != nil {
                        fetchAgain = true
                        signalChanges()
                    }
                }

                // Rename, move (into or out of the bin), or a new date.
                var name: String?
                var parent: String?
                if changedFields.contains(.filename), item.filename != current.name { name = item.filename }
                if changedFields.contains(.parentItemIdentifier) {
                    let p = FPItem.engineID(item.parentItemIdentifier)
                    if p != current.parent { parent = p }
                }
                let date = changedFields.contains(.contents) ? nil : Self.modTime(item, changedFields)
                if name != nil || parent != nil || date != nil {
                    current = try await api.update(id: id, name: name, parent: parent, modTime: date)
                    if let name, current.name != name { signalChanges() }
                }

                // Keep Downloaded in Finder: the item's content policy says
                // whether to keep it; the engine remembers it as pinned.
                // Only read on a change that carries nothing else, so a
                // rename never drops a pin (how macOS sends this is checked
                // on the Mac, PRD phase 0 check 3).
                let other: NSFileProviderItemFields = [.contents, .filename, .parentItemIdentifier, .contentModificationDate]
                if changedFields.intersection(other).isEmpty, let policy, policy != .inherited || current.pinned {
                    let keep = policy == .downloadEagerlyAndKeepDownloaded
                    if keep != current.pinned { current = try await api.pin(id: id, keep: keep) }
                }

                progress.completedUnitCount = progress.totalUnitCount
                completionHandler(FPItem(current), [], fetchAgain, nil)
            } catch {
                completionHandler(nil, [], false, api.finderError(error))
            }
        }
        return progress
    }

    func deleteItem(identifier: NSFileProviderItemIdentifier, baseVersion version: NSFileProviderItemVersion,
                    options: NSFileProviderDeleteItemOptions = [], request: NSFileProviderRequest,
                    completionHandler: @escaping (Error?) -> Void) -> Progress {
        let progress = Progress(totalUnitCount: 1)
        let id = FPItem.engineID(identifier)
        let base = Self.version(version.contentVersion)
        Task {
            do {
                if !options.contains(.recursive) {
                    let cur = try await api.item(id)
                    if cur.dir {
                        let first = try await api.children(of: id, page: "")
                        if !first.items.isEmpty { throw NSFileProviderError(.directoryNotEmpty) }
                    }
                }
                try await api.delete(id: id, base: base)
                progress.completedUnitCount = 1
                completionHandler(nil)
            } catch EngineAPIError.versionChanged {
                // Changed in the drive since: keep it, and Finder brings it back.
                completionHandler(NSFileProviderError(.deletionRejected))
            } catch let e as NSError where e.domain == NSFileProviderErrorDomain && e.code == NSFileProviderError.noSuchItem.rawValue {
                completionHandler(nil) // already gone
            } catch {
                completionHandler(api.finderError(error))
            }
        }
        return progress
    }

    // MARK: Finder actions

    static let shareAction = NSFileProviderExtensionActionIdentifier("io.github.0xs4n4tg.sealdrive.share")

    /// A Darwin notification: no data, any process may listen. The app
    /// watches for these (see ShareSignal in the app).
    static func postDarwin(_ name: String) {
        CFNotificationCenterPostNotification(CFNotificationCenterGetDarwinNotifyCenter(),
                                             CFNotificationName(name as CFString), nil, nil, true)
    }

    /// Copy Sealdrive Link: an expiring link that opens one encrypted copy
    /// of a file, or of a folder as a zip (see engine/internal/share). The
    /// engine returns the link at once and makes the copy in the
    /// background, so the link goes on the clipboard right away.
    func performAction(identifier actionIdentifier: NSFileProviderExtensionActionIdentifier,
                       onItemsWithIdentifiers itemIdentifiers: [NSFileProviderItemIdentifier],
                       completionHandler: @escaping (Error?) -> Void) -> Progress {
        let progress = Progress(totalUnitCount: 1)
        guard actionIdentifier == Self.shareAction, let first = itemIdentifiers.first else {
            completionHandler(NSError(domain: NSCocoaErrorDomain, code: NSFeatureUnsupportedError))
            return progress
        }
        let id = FPItem.engineID(first)
        Task {
            do {
                let s = try await api.share(id: id)
                await MainActor.run {
                    let pb = NSPasteboard.general
                    pb.clearContents()
                    pb.setString(s.url, forType: .string)
                }
                // Tell the app, which shows "Link copied" under its menu
                // bar icon (and puts the URL on the clipboard again, in
                // case this sandboxed process's write didn't stick).
                Self.postDarwin("io.github.0xs4n4tg.sealdrive.share.made")
                progress.completedUnitCount = 1
                completionHandler(nil)
            } catch {
                let ns = error as NSError
                let linkService = ns.domain == NSCocoaErrorDomain && ns.code == NSUserCancelledError + 1_000_000
                Self.postDarwin(linkService ? "io.github.0xs4n4tg.sealdrive.share.failed.linkService"
                                            : "io.github.0xs4n4tg.sealdrive.share.failed")
                completionHandler(api.finderError(error))
            }
        }
        return progress
    }
}
