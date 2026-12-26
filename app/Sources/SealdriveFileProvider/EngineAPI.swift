import FileProvider
import Foundation
import os

/// One file or folder as the engine's /fp API sends it.
struct FPItemData: Decodable {
    var id: String
    var parent: String
    var name: String
    var dir: Bool
    var size: Int64
    var modTime: Date
    var contentVersion: String
    var metadataVersion: String
    var pinned: Bool
    var trashed: Date?
    var noTrash: Bool?
    /// Not in the cloud yet.
    var waiting: Bool?
    /// It can't be renamed, moved or deleted.
    var fixed: Bool?
    /// It can be read and deleted, but not changed.
    var readOnly: Bool?
}

struct FPPage: Decodable {
    var items: [FPItemData]
    var next: String?
}

struct FPChanges: Decodable {
    var updated: [FPItemData]
    var deleted: [String]
    var anchor: String
    var moreComing: Bool
}

struct FPWrite: Decodable {
    var item: FPItemData
    /// Set when the file changed in the drive since this Mac's copy: the
    /// upload was saved next to it as a conflicted copy.
    var conflict: FPItemData?
}

private struct FPAnchor: Decodable {
    var anchor: String
}

/// Errors only the extension sees; `finderError` turns them into what
/// Finder expects.
enum EngineAPIError: Error {
    case versionChanged
}

let fpLog = Logger(subsystem: "io.github.0xs4n4tg.sealdrive.fileprovider", category: "engine")

/// Talks to sealdrive-engine's /fp API on 127.0.0.1 (PRD 5.2). The engine
/// writes its port and per-launch token to
/// ~/Library/Application Support/Sealdrive/fp-endpoint.json, which this
/// sandboxed extension may read through a read-only exception. When a
/// request can't connect or the token is refused, the file is read again
/// and the request tried once more, so an engine restart is invisible.
final class EngineAPI: @unchecked Sendable {
    struct Endpoint: Decodable {
        var port: Int
        var token: String
        var engineGen: String?
    }

    private let domain: NSFileProviderDomain
    private let lock = NSLock()
    private var cached: Endpoint?
    private let session: URLSession

    init(domain: NSFileProviderDomain) {
        self.domain = domain
        let cfg = URLSessionConfiguration.ephemeral
        cfg.connectionProxyDictionary = [:] // local calls never go through a proxy
        cfg.timeoutIntervalForRequest = 10 * 60
        cfg.timeoutIntervalForResource = 24 * 60 * 60
        cfg.httpMaximumConnectionsPerHost = 8
        session = URLSession(configuration: cfg)
    }

    func invalidate() {
        session.invalidateAndCancel()
    }

    // MARK: Endpoint

    /// The real home folder. Inside the sandbox NSHomeDirectory() is the
    /// container, so ask the user database instead.
    private static var realHome: String {
        if let pw = getpwuid(getuid()), let dir = pw.pointee.pw_dir { return String(cString: dir) }
        return NSHomeDirectory()
    }

    static var endpointPath: String {
        realHome + "/Library/Application Support/Sealdrive/fp-endpoint.json"
    }

    private func endpoint(reload: Bool) throws -> Endpoint {
        lock.lock()
        defer { lock.unlock() }
        if !reload, let cached { return cached }
        if let data = try? Data(contentsOf: URL(fileURLWithPath: Self.endpointPath)),
           let ep = try? JSONDecoder().decode(Endpoint.self, from: data) {
            cached = ep
            return ep
        }
        // Fallback (macOS 15+): the app also stores the endpoint in the
        // domain's userInfo when it adds the domain.
        if #available(macOS 15.0, *) {
            let info: [AnyHashable: Any]? = domain.userInfo
            if let port = info?["port"] as? Int, let token = info?["token"] as? String {
                let ep = Endpoint(port: port, token: token, engineGen: nil)
                cached = ep
                return ep
            }
        }
        fpLog.error("can't read the engine endpoint")
        throw NSFileProviderError(.serverUnreachable)
    }

    // MARK: Requests

    private func request(_ ep: Endpoint, _ method: String, _ path: String, _ query: [String: String]) throws -> URLRequest {
        guard var comps = URLComponents(string: "http://127.0.0.1:\(ep.port)\(path)") else {
            throw NSFileProviderError(.serverUnreachable)
        }
        if !query.isEmpty {
            comps.queryItems = query.sorted { $0.key < $1.key }.map { URLQueryItem(name: $0.key, value: $0.value) }
            // URLComponents leaves "+" alone, but Go reads it as a space.
            comps.percentEncodedQuery = comps.percentEncodedQuery?.replacingOccurrences(of: "+", with: "%2B")
        }
        guard let url = comps.url else { throw NSFileProviderError(.serverUnreachable) }
        var r = URLRequest(url: url)
        r.httpMethod = method
        r.setValue("Bearer \(ep.token)", forHTTPHeaderField: "Authorization")
        return r
    }

    private static func isConnectionError(_ e: URLError) -> Bool {
        switch e.code {
        case .cannotConnectToHost, .networkConnectionLost, .notConnectedToInternet, .timedOut, .cannotFindHost:
            return true
        default:
            return false
        }
    }

    /// Runs a request, reading the endpoint again and retrying once when
    /// the engine can't be reached or refuses the token.
    private func send<T>(_ method: String, _ path: String, _ query: [String: String],
                         prepare: (inout URLRequest) -> Void = { _ in },
                         run: (URLRequest) async throws -> (T, HTTPURLResponse)) async throws -> (T, HTTPURLResponse) {
        for attempt in 0..<2 {
            let ep = try endpoint(reload: attempt > 0)
            var req = try request(ep, method, path, query)
            prepare(&req)
            do {
                let (value, http) = try await run(req)
                if http.statusCode == 401 && attempt == 0 { continue }
                return (value, http)
            } catch let e as URLError {
                if e.code == .cancelled { throw CocoaError(.userCancelled) }
                if attempt == 0 && Self.isConnectionError(e) { continue }
                throw NSFileProviderError(.serverUnreachable)
            }
        }
        throw NSFileProviderError(.serverUnreachable)
    }

    private func dataTask(_ req: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let (data, resp) = try await session.data(for: req)
        guard let http = resp as? HTTPURLResponse else { throw URLError(.badServerResponse) }
        return (data, http)
    }

    static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        d.dateDecodingStrategy = .custom { dec in
            let s = try dec.singleValueContainer().decode(String.self)
            if let date = parseDate(s) { return date }
            throw DecodingError.dataCorrupted(.init(codingPath: dec.codingPath, debugDescription: "bad date \(s)"))
        }
        return d
    }()

    /// Go writes RFC 3339 times with up to nine fraction digits; drop them.
    static func parseDate(_ s: String) -> Date? {
        let trimmed = s.replacingOccurrences(of: #"\.\d+"#, with: "", options: .regularExpression)
        return ISO8601DateFormatter().date(from: trimmed)
    }

    static func formatDate(_ d: Date) -> String {
        ISO8601DateFormatter().string(from: d)
    }

    /// Turns an engine error reply into the error Finder expects (PRD 6.9).
    static func error(status: Int, body: Data) -> Error {
        let obj = (try? JSONSerialization.jsonObject(with: body)) as? [String: Any]
        let kind = obj?["kind"] as? String ?? ""
        fpLog.error("engine error \(status, privacy: .public) \(kind, privacy: .public)")
        switch (status, kind) {
        case (_, "versionChanged"):
            return EngineAPIError.versionChanged
        case (_, "noSuchItem"), (404, _):
            return NSFileProviderError(.noSuchItem)
        case (_, "anchorExpired"), (410, _):
            return NSFileProviderError(.syncAnchorExpired)
        case (_, "exists"):
            return NSFileProviderError(.filenameCollision)
        case (_, "nameTooLong"):
            return NSError(domain: NSCocoaErrorDomain, code: NSFileWriteInvalidFileNameError, userInfo: [
                NSLocalizedDescriptionKey: "The name is too long for your cloud storage once Lockling encrypts it. Use a shorter one.",
            ])
        case (_, "diskFull"):
            return CocoaError(.fileWriteOutOfSpace)
        case (_, "noRoom"), (507, _):
            return NSFileProviderError(.insufficientQuota)
        case (_, "linkService"):
            // Copy Lockling Link with the link service unreachable: no link
            // was made. Finder shows this text; choosing the action again
            // is the retry.
            return NSError(domain: NSCocoaErrorDomain, code: NSUserCancelledError + 1_000_000, userInfo: [
                NSLocalizedDescriptionKey: "No link was copied",
                NSLocalizedRecoverySuggestionErrorKey: "Lockling couldn't reach its link service, so it didn't make a link. Your file is fine. Check your connection, then choose Copy Lockling Link again.",
                NSLocalizedFailureReasonErrorKey: "Lockling couldn't reach its link service.",
            ])
        case (_, "notAuthenticated"), (_, "notConnected"), (401, _), (503, _):
            return NSFileProviderError(.notAuthenticated)
        case (_, "integrity"), (422, _):
            return NSError(domain: NSCocoaErrorDomain, code: NSFileReadCorruptFileError, userInfo: [
                NSLocalizedDescriptionKey: "Lockling won't open this file because it doesn't match what was last saved. Open Lockling for details.",
            ])
        case (500..., _):
            // Most of these are the network. cannotSynchronize would tell
            // macOS the item is broken for good, and it would not try again.
            return NSFileProviderError(.serverUnreachable)
        default:
            return NSFileProviderError(.cannotSynchronize)
        }
    }

    /// The error to hand to the system for anything a call threw.
    func finderError(_ error: Error) -> Error {
        if error is EngineAPIError { return NSFileProviderError(.cannotSynchronize) }
        if let e = error as? URLError {
            return e.code == .cancelled ? CocoaError(.userCancelled) : NSFileProviderError(.serverUnreachable)
        }
        let ns = error as NSError
        if ns.domain == NSFileProviderErrorDomain || ns.domain == NSCocoaErrorDomain { return error }
        fpLog.error("unexpected error \(ns.domain, privacy: .public) \(ns.code, privacy: .public)")
        return NSFileProviderError(.cannotSynchronize)
    }

    private func json<T: Decodable>(_ method: String, _ path: String, _ query: [String: String] = [:], body: Data? = nil) async throws -> T {
        let (data, http) = try await send(method, path, query, prepare: { req in
            if let body {
                req.httpBody = body
                req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            }
        }, run: dataTask)
        guard http.statusCode == 200 else { throw Self.error(status: http.statusCode, body: data) }
        return try Self.decoder.decode(T.self, from: data)
    }

    // MARK: Sharing

    /// "preparing" while the engine encrypts and uploads the copy behind
    /// the link, then "ready", or "failed" (see engine/internal/engine/share.go).
    struct Share: Decodable { var url: String; var expires: Date; var state: String? }

    /// Makes an expiring share link for a file or folder (Finder's Copy
    /// Sealdrive Link). The engine answers at once with the link and
    /// finishes the copy in the background, so the link may not open for a
    /// moment (or for a while, for a big file or folder).
    func share(id: String, hours: Double = 7 * 24) async throws -> Share {
        let body = try JSONSerialization.data(withJSONObject: ["id": id, "hours": hours])
        return try await json("POST", "/share", [:], body: body)
    }

    // MARK: Reading

    func item(_ id: String) async throws -> FPItemData {
        try await json("GET", "/fp/item", ["id": id])
    }

    func children(of id: String, page: String) async throws -> FPPage {
        var q = ["id": id]
        if !page.isEmpty { q["page"] = page }
        return try await json("GET", "/fp/children", q)
    }

    func workingSet(page: String) async throws -> FPPage {
        try await json("GET", "/fp/workingset", page.isEmpty ? [:] : ["page": page])
    }

    func changes(since anchor: String) async throws -> FPChanges {
        try await json("GET", "/fp/changes", ["anchor": anchor])
    }

    func anchor() async throws -> String {
        let a: FPAnchor = try await json("GET", "/fp/anchor")
        return a.anchor
    }

    /// Downloads a file's bytes (all of them, or `range`) at `version` into
    /// a new file in `dir` and returns it. Throws versionChanged when the
    /// file changed since `version`.
    func download(id: String, version: String, range: Range<Int64>?, into dir: URL, progress: Progress) async throws -> URL {
        var q = ["id": id]
        if !version.isEmpty { q["version"] = version }
        let (url, http) = try await send("GET", "/fp/content", q, prepare: { req in
            if let range { req.setValue("bytes=\(range.lowerBound)-\(range.upperBound - 1)", forHTTPHeaderField: "Range") }
        }, run: { req in try await self.downloadTask(req, into: dir, progress: progress) })
        guard http.statusCode == 200 || http.statusCode == 206 else {
            let body = (try? Data(contentsOf: url)) ?? Data()
            try? FileManager.default.removeItem(at: url)
            throw Self.error(status: http.statusCode, body: body)
        }
        return url
    }

    private func downloadTask(_ req: URLRequest, into dir: URL, progress: Progress) async throws -> (URL, HTTPURLResponse) {
        try await withCheckedThrowingContinuation { cont in
            let task = session.downloadTask(with: req) { tmp, resp, err in
                if let err { cont.resume(throwing: err); return }
                guard let tmp, let http = resp as? HTTPURLResponse else {
                    cont.resume(throwing: URLError(.badServerResponse))
                    return
                }
                // The system deletes tmp when this handler returns.
                let dest = dir.appendingPathComponent(UUID().uuidString)
                do {
                    try FileManager.default.moveItem(at: tmp, to: dest)
                    cont.resume(returning: (dest, http))
                } catch {
                    cont.resume(throwing: error)
                }
            }
            progress.addChild(task.progress, withPendingUnitCount: max(1, progress.totalUnitCount - progress.completedUnitCount))
            task.resume()
        }
    }

    // MARK: Writing

    private func uploadTask(_ req: URLRequest, file: URL?, progress: Progress) async throws -> (Data, HTTPURLResponse) {
        try await withCheckedThrowingContinuation { cont in
            let done: @Sendable (Data?, URLResponse?, Error?) -> Void = { data, resp, err in
                if let err { cont.resume(throwing: err); return }
                guard let http = resp as? HTTPURLResponse else {
                    cont.resume(throwing: URLError(.badServerResponse))
                    return
                }
                cont.resume(returning: (data ?? Data(), http))
            }
            let task: URLSessionUploadTask
            if let file {
                task = session.uploadTask(with: req, fromFile: file, completionHandler: done)
            } else {
                task = session.uploadTask(with: req, from: Data(), completionHandler: done)
            }
            progress.addChild(task.progress, withPendingUnitCount: max(1, progress.totalUnitCount - progress.completedUnitCount))
            task.resume()
        }
    }

    private static var handoffDir: URL {
        URL(fileURLWithPath: realHome + "/Library/Application Support/Sealdrive Handoff", isDirectory: true)
    }

    /// Leaves a clone of the file for the engine, which moves it into its
    /// queue. On one disk that is instant and takes no space. Nil when the
    /// file can't be cloned; its bytes are then sent instead.
    private func handOver(_ file: URL) -> URL? {
        let to = Self.handoffDir.appendingPathComponent(UUID().uuidString)
        guard clonefile(file.path, to.path, UInt32(CLONE_NOFOLLOW)) == 0 else { return nil }
        chflags(to.path, 0) // a locked file's clone is locked too
        return to
    }

    private func put(_ query: [String: String], file: URL?, progress: Progress) async throws -> FPWrite {
        if let file, let clone = handOver(file) {
            defer { try? FileManager.default.removeItem(at: clone) } // already moved, unless it failed
            var q = query
            q["handoff"] = clone.lastPathComponent
            let (data, http) = try await send("PUT", "/fp/content", q, run: { req in
                try await self.uploadTask(req, file: nil, progress: progress)
            })
            if http.statusCode == 200 { return try Self.decoder.decode(FPWrite.self, from: data) }
            // A refusal of the handoff itself; every other error is final.
            guard http.statusCode == 400 || http.statusCode == 500 else { throw Self.error(status: http.statusCode, body: data) }
        }
        let (data, http) = try await send("PUT", "/fp/content", query, prepare: { req in
            req.setValue("application/octet-stream", forHTTPHeaderField: "Content-Type")
        }, run: { req in try await self.uploadTask(req, file: file, progress: progress) })
        guard http.statusCode == 200 else { throw Self.error(status: http.statusCode, body: data) }
        return try Self.decoder.decode(FPWrite.self, from: data)
    }

    /// Creates a file. A name already taken in the folder makes the
    /// engine keep both, under a conflicted-copy name.
    func create(parent: String, name: String, contents: URL?, modTime: Date?, progress: Progress) async throws -> FPWrite {
        var q = ["parent": parent, "name": name]
        if let modTime { q["modTime"] = Self.formatDate(modTime) }
        return try await put(q, file: contents, progress: progress)
    }

    /// Replaces a file's content. When `base` is no longer the drive's
    /// version, the engine saves the upload as a conflicted copy instead.
    func write(id: String, base: String, contents: URL?, modTime: Date?, progress: Progress) async throws -> FPWrite {
        var q = ["id": id, "base": base]
        if let modTime { q["modTime"] = Self.formatDate(modTime) }
        return try await put(q, file: contents, progress: progress)
    }

    func makeFolder(parent: String, name: String) async throws -> FPItemData {
        let body = try JSONSerialization.data(withJSONObject: ["parent": parent, "name": name, "dir": true])
        return try await json("POST", "/fp/item", body: body)
    }

    /// Renames, moves (into or out of the bin too) or changes the date.
    func update(id: String, name: String?, parent: String?, modTime: Date?) async throws -> FPItemData {
        var obj: [String: Any] = ["id": id]
        if let name { obj["name"] = name }
        if let parent { obj["parent"] = parent }
        if let modTime { obj["modTime"] = Self.formatDate(modTime) }
        let body = try JSONSerialization.data(withJSONObject: obj)
        return try await json("POST", "/fp/item", body: body)
    }

    /// Moves an item to Recently Deleted, or deletes it for good when it is
    /// already there.
    func delete(id: String, base: String) async throws {
        struct Nothing: Decodable {}
        let _: Nothing = try await json("POST", "/fp/delete", ["id": id, "base": base])
    }

    func pin(id: String, keep: Bool) async throws -> FPItemData {
        try await json("POST", "/fp/pin", ["id": id, "keep": keep ? "true" : "false"])
    }
}
