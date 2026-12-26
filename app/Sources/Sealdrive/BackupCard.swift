import AppKit
import SwiftUI

/// A folder of this Mac that is copied into Lockling again and again.
struct BackupInfo: Codable, Identifiable, Equatable {
    var id: String
    var source: String
    var folder: String
    var done: Date?
    /// The last round that ended but had to leave something out.
    var tried: Date?
    var state: String
    var error: String?
    var files: Int
    var bytes: Int64
    var copied: Int
    var copiedBytes: Int64
    var cloudOnly: Int
    var skipped: Int
    var otherDisk: Int?
    var failed: Int
    var problems: [String]?

    var name: String { (source as NSString).lastPathComponent }

    /// What it is doing, in a line.
    func line(provider: String) -> String {
        switch state {
        case "looking": return "Looking for changes… \(files) files so far"
        case "copying": return "Copying changed files… \(copied) so far"
        case "uploading": return copied > 0 ? "Uploading \(copied) changed files to \(provider)…" : "Checking that \(provider) has everything…"
        case "paused": return "Waiting. Uploads are paused."
        case "partial": return "Not complete." + lastTime(prefix: " Last complete backup ")
        case "missing": return (error ?? "The folder isn't there now.") + lastTime(prefix: " Last complete backup ")
        case "error": return (error ?? "Something went wrong.") + lastTime(prefix: " Last complete backup ")
        default:
            guard done != nil else { return "Waiting for its first backup" }
            return lastTime(prefix: "Last backed up ") + " \(files) files, \(Fmt.bytes(bytes))."
        }
    }

    private func lastTime(prefix: String) -> String {
        guard let done else { return "" }
        let f = DateFormatter()
        f.dateStyle = .medium
        f.timeStyle = .short
        f.doesRelativeDateFormatting = true
        return prefix + f.string(from: done) + "."
    }

    /// What wasn't copied. A backup that left something out must say so.
    var leftOut: String? {
        var parts: [String] = []
        if failed > 0 { parts.append(failed == 1 ? "1 item couldn't be copied" : "\(failed) items couldn't be copied") }
        if cloudOnly > 0 { parts.append(cloudOnly == 1 ? "1 file is only in another cloud service, not on this Mac" : "\(cloudOnly) files are only in another cloud service, not on this Mac") }
        if skipped > 0 { parts.append(skipped == 1 ? "1 link or system file" : "\(skipped) links and system files") }
        if let n = otherDisk, n > 0 { parts.append(n == 1 ? "1 folder on another disk" : "\(n) folders on another disk") }
        return parts.isEmpty ? nil : "Not in the backup: " + parts.joined(separator: "; ") + "."
    }
}

struct BackupCard: View {
    @EnvironmentObject var model: AppModel
    @State private var list: [BackupInfo] = []
    @State private var loaded = false
    @State private var error: String?
    @State private var removing: BackupInfo?
    @State private var problems: BackupInfo?

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            if !model.status.connected {
                Text("Unlock Lockling to back up folders.").font(.system(size: 12)).foregroundStyle(.secondary)
            } else if loaded && list.isEmpty {
                Text("No folders yet. Choose one, and Lockling keeps an encrypted copy of it in \(model.storageProvider.name).")
                    .font(.system(size: 12)).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if model.status.connected {
                ForEach(list) { b in
                    row(b)
                    Hairline()
                }
            }
            HStack {
                if let error {
                    Text(error).font(.system(size: 11)).foregroundStyle(Theme.danger)
                        .fixedSize(horizontal: false, vertical: true)
                }
                Spacer()
                if !list.isEmpty {
                    GlassPillButton(title: "Back Up Now", icon: "arrow.clockwise") {
                        Task { await run { let _: Empty = try await model.engine.post("/backups/run") } }
                    }
                }
                GlassPillButton(title: "Add Folder…", icon: "plus", prominent: list.isEmpty) { choose() }
            }
            .disabled(!model.status.connected)
        }
        .task(id: model.status.connected) {
            while !Task.isCancelled {
                if model.status.connected, let l: [BackupInfo] = try? await model.engine.get("/backups") {
                    if l != list { list = l }
                    loaded = true
                }
                try? await Task.sleep(nanoseconds: 1_500_000_000)
            }
        }
        .alert("Stop backing up “\(removing?.name ?? "")”?", isPresented: Binding(get: { removing != nil }, set: { if !$0 { removing = nil } })) {
            Button("Stop Backing Up", role: .destructive) {
                guard let id = removing?.id else { return }
                Task { await run { list = try await model.engine.post("/backups/remove", ["id": id]) } }
            }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("The folder on this Mac and the copies in Lockling both stay. New changes are no longer copied.")
        }
        .alert("Not copied from “\(problems?.name ?? "")”", isPresented: Binding(get: { problems != nil }, set: { if !$0 { problems = nil } })) {
            Button("OK", role: .cancel) {}
        } message: {
            Text((problems?.problems ?? []).prefix(12).joined(separator: "\n")
                 + "\n\nIf it says the operation isn't permitted, allow Lockling under System Settings > Privacy & Security > Full Disk Access.")
        }
    }

    private func row(_ b: BackupInfo) -> some View {
        HStack(alignment: .top) {
            VStack(alignment: .leading, spacing: 2) {
                Text(b.name).font(.system(size: 13, weight: .medium)).foregroundStyle(.primary)
                    .help(b.source)
                Text(b.line(provider: model.storageProvider.name))
                    .font(.system(size: 11)).foregroundStyle(["error", "missing", "partial"].contains(b.state) ? Theme.danger : .secondary)
                    .fixedSize(horizontal: false, vertical: true)
                if let left = b.leftOut {
                    Text(left).font(.system(size: 11)).foregroundStyle(b.failed > 0 ? Theme.danger : .secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
            Spacer()
            if b.failed > 0 {
                GlassPillButton(title: "Show") { problems = b }
            }
            GlassPillButton(title: "Stop…") { removing = b }
        }
    }

    private func choose() {
        NSApp.activate(ignoringOtherApps: true)
        let panel = NSOpenPanel()
        panel.canChooseFiles = false
        panel.canChooseDirectories = true
        panel.allowsMultipleSelection = true
        panel.prompt = "Back Up"
        panel.message = "Choose folders to copy into Lockling. The originals stay where they are."
        guard panel.runModal() == .OK else { return }
        let paths = panel.urls.map(\.path)
        Task {
            await run {
                for p in paths { list = try await model.engine.post("/backups/add", ["path": p]) }
            }
        }
    }

    private func run(_ work: () async throws -> Void) async {
        do {
            try await work()
            error = nil
        } catch {
            self.error = (error as? EngineError)?.message ?? error.localizedDescription
        }
    }
}
