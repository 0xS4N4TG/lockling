import SwiftUI

/// The main window. A native split view: on macOS 26 the sidebar floats as
/// Liquid Glass and the toolbar's controls are glass, with no painted
/// backgrounds fighting the system material. Light and dark mode both work.
struct MainWindowView: View {
    @EnvironmentObject var model: AppModel
    var openSearch: () -> Void = {}
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        Group {
            if model.phase == .ready {
                NavigationSplitView {
                    Sidebar()
                        .navigationSplitViewColumnWidth(min: 190, ideal: 210, max: 260)
                } detail: {
                    detail
                        .id(model.tab)
                        .transition(.opacity)
                        .background(Surface.window.ignoresSafeArea())
                        .toolbar { toolbar }
                }
                .animation(reduceMotion ? nil : .easeOut(duration: 0.18), value: model.tab)
            } else {
                OnboardingView()
            }
        }
        .tint(Palette.accent)
        .frame(minWidth: 780, minHeight: 520)
    }

    @ViewBuilder
    private var detail: some View {
        switch model.tab {
        case .drive: DriveTab(openSearch: openSearch)
        case .files: FilesTab()
        case .offline: OfflineTab()
        case .deleted: DeletedTab()
        case .settings: SettingsTab()
        }
    }

    @ToolbarContentBuilder
    private var toolbar: some ToolbarContent {
        ToolbarItemGroup(placement: .primaryAction) {
            Button(action: openSearch) {
                Label("Search", systemImage: "magnifyingglass")
            }
            .help("Search your drive (⌃⌥O)")
            .disabled(!model.status.connected)

            Button {
                pickFilesToUpload(model: model, into: model.tab == .files ? model.browsePath : "")
            } label: {
                Label("Add Files", systemImage: "plus")
            }
            .help("Encrypt files and add them to Lockling")
            .disabled(!model.status.connected)

            if model.status.connected && model.finder.state == .on {
                Button {
                    model.openDrive()
                } label: {
                    Label("Open in Finder", systemImage: "folder")
                }
                .help("Show Lockling in Finder")
            }
        }
    }
}

// MARK: - Sidebar

struct Sidebar: View {
    @EnvironmentObject var model: AppModel
    @State private var hovered: WindowTab?

    private static let order: [WindowTab] = [.drive, .files, .offline, .deleted, .settings]

    private func choose(_ tab: WindowTab) {
        if tab == .files { model.browsePath = "" }
        model.tab = tab
    }

    private func move(_ d: Int) {
        let order = Self.order.filter { model.capabilities.recentlyDeleted || $0 != .deleted }
        guard let i = order.firstIndex(of: model.tab) else { return }
        let j = min(max(0, i + d), order.count - 1)
        if j != i { choose(order[j]) }
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 2) {
                Text("Lockling")
                    .font(.system(size: 11.5, weight: .medium))
                    .foregroundStyle(.secondary)
                    .padding(.horizontal, 10)
                    .padding(.top, 6)
                    .padding(.bottom, 4)
                row(.drive, "Overview", "gauge.with.dots.needle.33percent")
                row(.files, "Files", "externaldrive", badge: model.itemCount)
                row(.offline, "Kept on This Mac", "arrow.down.circle")
                if model.capabilities.recentlyDeleted { row(.deleted, "Recently Deleted", "trash") }
                Spacer().frame(height: 14)
                row(.settings, "Settings", "gearshape")
            }
            .padding(.horizontal, 10)
            .padding(.top, 4)
        }
        .sidebarKeys(up: { move(-1) }, down: { move(1) })
        .safeAreaInset(edge: .bottom) {
            StatusFooter()
                .padding(12)
        }
    }

    private func row(_ tab: WindowTab, _ title: String, _ icon: String, badge: Int? = nil) -> some View {
        let selected = model.tab == tab
        return Button {
            choose(tab)
        } label: {
            HStack(spacing: 10) {
                Image(systemName: icon)
                    .font(.system(size: 15, weight: .regular))
                    .frame(width: 22)
                    .foregroundStyle(selected ? Color.primary : Color.secondary)
                Text(title)
                    .font(.system(size: 13.5, weight: selected ? .medium : .regular))
                Spacer(minLength: 4)
                if let badge, badge > 0 {
                    Text("\(badge)")
                        .font(.system(size: 12))
                        .foregroundStyle(.secondary)
                        .monospacedDigit()
                }
            }
            .padding(.horizontal, 10)
            .padding(.vertical, 7)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(
                RoundedRectangle(cornerRadius: 8, style: .continuous)
                    .fill(selected ? Surface.selection : (hovered == tab ? Surface.hover : Color.clear))
            )
            .contentShape(RoundedRectangle(cornerRadius: 8, style: .continuous))
        }
        .buttonStyle(.plain)
        .onHover { hovered = $0 ? tab : (hovered == tab ? nil : hovered) }
        .accessibilityAddTraits(selected ? .isSelected : [])
    }
}

extension View {
    /// Up and down arrows move through a custom list while it has focus
    /// (macOS 14 and later; Tab reaches it).
    @ViewBuilder
    func sidebarKeys(up: @escaping () -> Void, down: @escaping () -> Void) -> some View {
        if #available(macOS 14.0, *) {
            self.focusable()
                .focusEffectDisabled()
                .onKeyPress(.upArrow) { up(); return .handled }
                .onKeyPress(.downArrow) { down(); return .handled }
        } else {
            self
        }
    }
}

/// The sidebar's bottom line: space on this Mac, and a word about the
/// connection only when something needs saying.
private struct StatusFooter: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            if let problem {
                Text(problem)
                    .font(.callout.weight(.medium))
                    .foregroundStyle(.secondary)
                    .transition(.opacity)
            }
            Text("\(Fmt.bytes(model.finder.onMacBytes)) on this Mac")
                .font(.caption)
                .foregroundStyle(.secondary)
                .monospacedDigit()
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .animation(.easeOut(duration: 0.2), value: problem)
    }

    private var problem: String? {
        let s = model.status
        if !s.connected { return model.working ? "Reconnecting…" : "Offline" }
        if s.paused { return "Uploads paused" }
        return nil
    }
}

// MARK: - Overview

struct DriveTab: View {
    @EnvironmentObject var model: AppModel
    @ObservedObject private var counts = FolderCounts.shared
    var openSearch: () -> Void = {}
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var folders: [FileItem] {
        model.rootItems.filter(\.isDir).sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
    }

    private var recent: [FileItem] {
        model.rootItems
            .filter { !$0.isDir }
            .sorted { ($0.modified ?? .distantPast) > ($1.modified ?? .distantPast) }
            .prefix(5)
            .map { $0 }
    }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 22) {
                if !model.status.connected || model.finder.state != .on {
                    lockedHeader
                }

                if model.integrityAlarm {
                    IntegrityWarning()
                        .padding(18)
                        .liquidGlassSurface(cornerRadius: 22)
                }

                if model.status.connected {
                    CardRow(minItemWidth: 380) {
                        FolderDropCard(wide: true)
                            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                        if model.status.isUploading {
                            UploadCard()
                                .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                                .transition(Motion.slide(.trailing, reduceMotion))
                        }
                    }

                    if !folders.isEmpty { folderGrid }

                    CardRow(minItemWidth: 320) {
                        StorageCard()
                            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                        StatisticsCard()
                            .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                    }

                    if !recent.isEmpty { recentCard }
                }

                privacy

                if let msg = model.messageKind == "tampered" ? nil : (model.message ?? model.status.lastError), !msg.isEmpty {
                    Label(msg, systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(Theme.danger)
                        .padding(.horizontal, 14)
                        .padding(.vertical, 8)
                        .liquidGlassCapsule()
                        .transition(.opacity)
                }
            }
            .padding(22)
            .animation(Motion.spring(reduceMotion), value: model.status.isUploading)
            .animation(Motion.spring(reduceMotion), value: model.status.connected)
        }
        .navigationTitle("Overview")
        .navigationSubtitle(model.status.connected ? model.driveSummary : "")
    }

    private var lockedHeader: some View {
        HStack(spacing: 14) {
            AppLogo(size: 48)
            VStack(alignment: .leading, spacing: 4) {
                Text("Lockling")
                    .font(.title2.weight(.semibold))
                Text(model.status.connected ? "Turn Lockling on in Finder to see your files there."
                                            : "Locked. Unlock to see your files.")
                    .foregroundStyle(.secondary)
            }
            Spacer()
            if !model.status.connected {
                Button("Unlock") { Task { await model.connect() } }
                    .glassButton(prominent: true)
                    .disabled(model.working)
            } else {
                Button("Turn On in Finder") { Task { await model.addToFinder() } }
                    .glassButton(prominent: true)
            }
        }
        .padding(18)
        .liquidGlassSurface(cornerRadius: 22)
    }

    private var folderGrid: some View {
        VStack(alignment: .leading, spacing: 12) {
            HStack(alignment: .firstTextBaseline, spacing: 8) {
                Text("Folders").font(.headline)
                Text(folders.count == 1 ? "1 folder" : "\(folders.count) folders")
                    .foregroundStyle(.secondary)
                Spacer()
                Button("Show All") {
                    model.browsePath = ""
                    model.tab = .files
                }
                .buttonStyle(.plain)
                .foregroundStyle(.secondary)
            }
            LazyVGrid(columns: [GridItem(.adaptive(minimum: 170, maximum: 260), spacing: 14)], spacing: 14) {
                ForEach(folders.prefix(10)) { f in
                    TactileFolderCard(name: f.name,
                                      subtitle: counts.text[f.path] ?? "Folder",
                                      isOffline: f.offline ?? false,
                                      compact: true,
                                      onOpen: { model.navigateToFolder(f.path) })
                        .simultaneousGesture(TapGesture().onEnded { model.navigateToFolder(f.path) })
                        .task { await counts.load(f.path, model: model) }
                        .contextMenu {
                            Button("Open") { model.navigateToFolder(f.path) }
                            Button("Show in Finder") { model.reveal(f.path) }
                        }
                }
            }
        }
    }

    private var recentCard: some View {
        VStack(alignment: .leading, spacing: 0) {
            Text("Recently changed")
                .font(.headline)
                .padding(.horizontal, 16)
                .padding(.top, 16)
                .padding(.bottom, 8)
            ForEach(Array(recent.enumerated()), id: \.element.id) { i, item in
                if i > 0 { Hairline().padding(.leading, 52).padding(.trailing, 16) }
                Button {
                    model.reveal(item.path)
                } label: {
                    CleanRow(icon: fileIcon(item.name, isDir: false), title: item.name, subtitle: nil) {
                        if let m = item.modified {
                            Text(Fmt.relative(m))
                                .font(.system(size: 12.5))
                                .foregroundStyle(.secondary)
                        }
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .help("Show in Finder")
            }
            Spacer().frame(height: 6)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .cleanCard()
    }

    private var privacy: some View {
        VStack(alignment: .leading, spacing: 8) {
            Label("Files and names are encrypted on this Mac before upload.", systemImage: "lock")
            Label("\(model.storageProvider.name) stores your encrypted data.", systemImage: "icloud.slash")
            Label("Your key stays in this Mac's keychain. Nobody else has it.", systemImage: "key")
        }
        .font(.callout)
        .foregroundStyle(.secondary)
        .padding(.horizontal, 4)
    }
}

// MARK: - Integrity warning

/// Shown when files in \(model.storageProvider.name) don't match Sealdrive's signed list:
/// swapped for another file, rolled back to an older version, deleted, or
/// added from outside. Sealdrive refuses to open those files.
struct IntegrityWarning: View {
    @EnvironmentObject var model: AppModel
    @State private var confirming = false

    private var problems: [IntegrityProblem] { model.status.integrity?.problemList ?? [] }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            Label("Some files in \(model.storageProvider.name) were changed outside Lockling",
                  systemImage: "exclamationmark.shield.fill")
                .font(.headline)
                .foregroundStyle(Theme.danger)
            Text(model.messageKind == "tampered"
                 ? "Lockling's signed list of your files was changed or replaced with an older one, so Lockling stays locked. This can mean someone with access to your cloud account tampered with it."
                 : "Lockling won't open these files, because they don't match what this Mac last saved. Someone may have swapped them or put back an older version.")
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            ForEach(problems.prefix(8), id: \.self) { p in
                LabeledContent {
                    Text(label(p.kind)).foregroundStyle(.secondary)
                } label: {
                    Text(p.name).lineLimit(1).truncationMode(.middle)
                }
            }
            if problems.count > 8 {
                Text("and \(problems.count - 8) more").foregroundStyle(.secondary)
            }
            HStack(alignment: .firstTextBaseline) {
                Text("If you changed these yourself, for example by restoring an old version in \(model.storageProvider.name), you can keep them.")
                    .font(.callout)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                Spacer()
                Button("Trust Current Files…") { confirming = true }
                    .disabled(model.working)
            }
        }
        .confirmationDialog("Trust the files in \(model.storageProvider.name) as they are now?", isPresented: $confirming) {
            Button("Trust Current Files", role: .destructive) { Task { await model.trustCurrentFiles() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Lockling will lock, sign a new list from what is in \(model.storageProvider.name) now, and unlock again. Only do this if you know why the files changed.")
        }
    }

    private func label(_ kind: String) -> String {
        switch kind {
        case "changed": return "changed"
        case "missing": return "missing"
        case "unknown": return "added outside Lockling"
        default: return kind
        }
    }
}

// MARK: - Kept on this Mac

/// Only what's kept: a searchable, multi-select list with Stop Keeping,
/// and Add… to choose more. Finder's Keep Downloaded does the same.
struct OfflineTab: View {
    @EnvironmentObject var model: AppModel
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var paths: [String] = []
    @State private var details: [String: FileItem] = [:]
    @State private var selection: Set<String> = []
    @State private var query = ""
    @State private var loading = false
    @State private var progress: String?
    @State private var error: String?
    @State private var adding = false

    private var shown: [String] {
        let q = query.trimmingCharacters(in: .whitespaces)
        let sorted = paths.sorted { $0.localizedStandardCompare($1) == .orderedAscending }
        guard !q.isEmpty else { return sorted }
        return sorted.filter { $0.localizedCaseInsensitiveContains(q) }
    }

    var body: some View {
        Group {
            if !model.status.connected {
                EmptyState(title: "Lockling is locked", systemImage: "lock",
                           text: "Unlock it to choose what stays on this Mac.") {
                    Button("Unlock") { Task { await model.connect() } }
                        .glassButton(prominent: true)
                }
            } else if paths.isEmpty && !loading {
                EmptyState(title: "Nothing kept on this Mac", systemImage: "arrow.down.circle",
                           text: "Kept items stay downloaded, for flights and slow Wi-Fi.") {
                    Button("Add…") { adding = true }
                        .glassButton(prominent: true)
                }
            } else {
                list
            }
        }
        .navigationTitle("Kept on This Mac")
        .navigationSubtitle(paths.isEmpty ? "" : (paths.count == 1 ? "1 item" : "\(paths.count) items"))
        .searchable(text: $query, placement: .toolbar, prompt: "Search kept items")
        .toolbar {
            ToolbarItemGroup {
                Button {
                    stopKeeping(selection)
                } label: {
                    Label("Stop Keeping", systemImage: "minus.circle")
                }
                .help("Stop keeping the selected items on this Mac")
                .disabled(selection.isEmpty || progress != nil)

                Button {
                    adding = true
                } label: {
                    Label("Add…", systemImage: "plus.circle")
                }
                .help("Choose items to keep on this Mac")
                .disabled(!model.status.connected || progress != nil)
            }
        }
        .safeAreaInset(edge: .bottom) { footer }
        .animation(Motion.spring(reduceMotion), value: paths)
        .task(id: model.status.connected) { await load() }
        .sheet(isPresented: $adding) {
            KeepPickerSheet(alreadyKept: Set(paths)) { chosen in
                keep(chosen)
            }
            .environmentObject(model)
        }
    }

    private var list: some View {
        VStack(spacing: 0) {
            SelectAllHeader(total: shown.count, selected: selection.count, loading: loading, leading: 16,
                            onSelectAll: { selection = Set(shown) },
                            onClear: { selection = [] })
            Hairline()
            List(selection: $selection) {
                ForEach(shown, id: \.self) { path in
                    KeptRow(path: path, item: details[path], checked: selection.contains(path)) {
                        if selection.contains(path) { selection.remove(path) } else { selection.insert(path) }
                    }
                    .standardProminence()
                    .tag(path)
                    .listRowSeparator(.hidden)
                    .listRowInsets(EdgeInsets())
                }
            }
            .listStyle(.plain)
            .scrollContentBackground(.hidden)
            .noStripes()
            .background(NeutralTableSelection(token: shown.hashValue, separators: true))
        }
        .clipShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
        .cleanCard()
        .padding(.horizontal, 16)
        .padding(.top, 8)
        .overlay(alignment: .bottom) {
            if !selection.isEmpty {
                FloatingBottomStack(busy: nil, error: nil, onDismissError: {}) {
                    FloatingSelectionBar(count: selection.count, onClear: { selection = [] }) {
                        Button("Stop Keeping") { stopKeeping(selection) }
                            .glassButton()
                            .disabled(progress != nil)
                        Button("Show in Finder") { reveal(selection) }
                            .glassButton()
                    }
                }
            }
        }
        .contextMenu(forSelectionType: String.self) { ids in
            if !ids.isEmpty {
                Button(ids.count == 1 ? "Stop Keeping on This Mac" : "Stop Keeping \(ids.count) Items") { stopKeeping(ids) }
                Button("Show in Finder") { reveal(ids) }
            }
        } primaryAction: { ids in
            reveal(ids)
        }
        .onDeleteCommand { stopKeeping(selection) }
    }

    private var footer: some View {
        VStack(spacing: 6) {
            if let progress {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text(progress).monospacedDigit()
                }
                .transition(.opacity)
            }
            if let error {
                Label(error, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(Theme.danger)
                    .transition(.opacity)
            }
            Text("In Finder, right-click an item and choose Keep Downloaded to do the same.")
                .foregroundStyle(.secondary)
        }
        .font(.callout)
        .frame(maxWidth: .infinity)
        .padding(.horizontal, 16)
        .padding(.vertical, 10)
        .animation(.easeOut(duration: 0.2), value: progress)
    }

    private func load() async {
        guard model.status.connected else { return }
        loading = true
        defer { loading = false }
        do {
            let p = try await model.offline()
            paths = p
            selection.formIntersection(p)
            error = nil
            await loadDetails(p)
        } catch {
            if error is CancellationError { return }
            self.error = (error as? EngineError)?.message ?? error.localizedDescription
        }
    }

    /// Sizes and kinds, by listing each parent folder once (up to 40).
    private func loadDetails(_ p: [String]) async {
        let parents = Array(Set(p.map { ($0 as NSString).deletingLastPathComponent })).prefix(40)
        var found: [String: FileItem] = [:]
        for parent in parents {
            guard let items = try? await model.list(parent) else { continue }
            for item in items where p.contains(item.path) { found[item.path] = item }
        }
        details = found
    }

    private func stopKeeping(_ ids: Set<String>) {
        guard !ids.isEmpty else { return }
        run(Array(ids), keep: false)
    }

    private func keep(_ chosen: [String]) {
        guard !chosen.isEmpty else { return }
        run(chosen, keep: true)
    }

    /// Four at a time; keeping downloads each item now, which can take a while.
    private func run(_ targets: [String], keep: Bool) {
        Task {
            var done = 0
            var failed = 0
            var lastError: Error?
            let verb = keep ? "Keeping" : "Stopping"
            progress = "\(verb) 0 of \(targets.count)…"
            var queue = targets[...]
            await withTaskGroup(of: Error?.self) { group in
                func next() -> Bool {
                    guard let path = queue.popFirst() else { return false }
                    group.addTask { @MainActor in
                        do { try await model.setOffline(path, keep: keep); return nil } catch { return error }
                    }
                    return true
                }
                for _ in 0..<4 { _ = next() }
                for await e in group {
                    done += 1
                    if let e { failed += 1; lastError = e }
                    progress = "\(verb) \(done) of \(targets.count)…"
                    _ = next()
                }
            }
            progress = nil
            if let lastError {
                let why = (lastError as? EngineError)?.message ?? lastError.localizedDescription
                error = failed == 1 ? why : "\(failed) items didn't change. \(why)"
            } else {
                error = nil
            }
            if !keep { selection.subtract(targets) }
            await load()
        }
    }

    private func reveal(_ ids: Set<String>) {
        let list = Array(ids)
        if list.count == 1 { model.reveal(list[0]); return }
        Task {
            var urls: [URL] = []
            for p in list { if let u = await model.url(for: p) { urls.append(u) } }
            if !urls.isEmpty { NSWorkspace.shared.activateFileViewerSelecting(urls) }
        }
    }
}

private struct KeptRow: View {
    var path: String
    var item: FileItem?
    var checked = false
    var onToggle: () -> Void = {}

    var body: some View {
        let name = (path as NSString).lastPathComponent
        let dir = (path as NSString).deletingLastPathComponent
        HStack(spacing: 0) {
            CheckBox(checked: checked, action: onToggle)
                .padding(.leading, 16)
            CleanRow(icon: fileIcon(name, isDir: item?.isDir ?? (name as NSString).pathExtension.isEmpty),
                     title: name,
                     subtitle: dir.isEmpty ? "Lockling" : "Lockling › " + dir.replacingOccurrences(of: "/", with: " › ")) {
                HStack(spacing: 10) {
                    if let item, !item.isDir {
                        Text(Fmt.bytes(item.size))
                            .font(.system(size: 12.5))
                            .foregroundStyle(.secondary)
                            .monospacedDigit()
                    }
                    Image(systemName: "checkmark.circle")
                        .foregroundStyle(.secondary)
                        .help("Kept on this Mac")
                }
            }
        }
    }
}

/// Add… for Kept on This Mac: search the whole drive or browse folders,
/// tick items, then keep them all.
struct KeepPickerSheet: View {
    @EnvironmentObject var model: AppModel
    @Environment(\.dismiss) private var dismiss
    var alreadyKept: Set<String>
    var onKeep: ([String]) -> Void

    @State private var folder = ""
    @State private var query = ""
    @State private var items: [FileItem] = []
    @State private var chosen: Set<String> = []
    @State private var loading = false
    @State private var error: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            VStack(alignment: .leading, spacing: 12) {
                VStack(alignment: .leading, spacing: 3) {
                    Text("Keep on This Mac").font(.title3.weight(.semibold))
                    Text("Choose files or folders to keep downloaded.")
                        .foregroundStyle(.secondary)
                }
                HStack(spacing: 8) {
                    Image(systemName: "magnifyingglass").foregroundStyle(.secondary)
                    TextField("Search Lockling", text: $query)
                        .textFieldStyle(.plain)
                        .noFocusRing()
                    if !query.isEmpty {
                        Button { query = "" } label: {
                            Image(systemName: "xmark.circle.fill").foregroundStyle(.secondary)
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel("Clear search")
                    }
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 9)
                .background(RoundedRectangle(cornerRadius: 10, style: .continuous).fill(Surface.wash))
                .overlay(RoundedRectangle(cornerRadius: 10, style: .continuous).strokeBorder(Surface.line, lineWidth: 1))
                if query.isEmpty {
                    HStack(spacing: 6) {
                        Button {
                            folder = (folder as NSString).deletingLastPathComponent
                        } label: {
                            Image(systemName: "chevron.left")
                        }
                        .buttonStyle(.plain)
                        .disabled(folder.isEmpty)
                        .help("Enclosing folder")
                        Text(folder.isEmpty ? "Lockling" : "Lockling › " + folder.replacingOccurrences(of: "/", with: " › "))
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                            .truncationMode(.head)
                    }
                    .font(.callout)
                }
            }
            .padding(20)

            Hairline()

            ZStack {
                ScrollView {
                    LazyVStack(spacing: 0) {
                        ForEach(items) { item in
                            row(item)
                            Hairline().padding(.leading, 56)
                        }
                    }
                    .padding(.horizontal, 8)
                }
                if items.isEmpty && !loading {
                    Text(query.isEmpty ? "This folder is empty." : "Nothing matches “\(query)”.")
                        .foregroundStyle(.secondary)
                }
            }
            .frame(maxHeight: .infinity)

            Hairline()

            HStack {
                if let error {
                    Label(error, systemImage: "exclamationmark.triangle.fill")
                        .foregroundStyle(Theme.danger)
                        .lineLimit(1)
                } else {
                    Text(chosen.isEmpty ? "Nothing chosen" : (chosen.count == 1 ? "1 chosen" : "\(chosen.count) chosen"))
                        .foregroundStyle(.secondary)
                        .monospacedDigit()
                }
                Spacer()
                Button("Cancel") { dismiss() }
                    .keyboardShortcut(.cancelAction)
                    .glassButton()
                Button("Keep") {
                    onKeep(Array(chosen))
                    dismiss()
                }
                .keyboardShortcut(.defaultAction)
                .glassButton(prominent: true)
                .disabled(chosen.isEmpty)
            }
            .padding(16)
        }
        .frame(width: 520, height: 500)
        .background(Surface.card)
        .tint(Palette.accent)
        .task(id: "\(folder)|\(query)") {
            if !query.isEmpty { try? await Task.sleep(nanoseconds: 200_000_000) }
            guard !Task.isCancelled else { return }
            await load()
        }
    }

    private func row(_ item: FileItem) -> some View {
        let kept = alreadyKept.contains(item.path)
        let on = kept || chosen.contains(item.path)
        return HStack(spacing: 10) {
            CheckBox(checked: on) { toggle(item) }
                .disabled(kept)
                .opacity(kept ? 0.5 : 1)
            Image(systemName: fileIcon(item.name, isDir: item.isDir))
                .foregroundStyle(.secondary)
                .frame(width: 18)
            VStack(alignment: .leading, spacing: 1) {
                Text(item.name)
                    .lineLimit(1)
                    .truncationMode(.middle)
                if kept {
                    Text("Already kept").font(.caption).foregroundStyle(.secondary)
                } else if !query.isEmpty {
                    let dir = (item.path as NSString).deletingLastPathComponent
                    Text(dir.isEmpty ? "Lockling" : dir)
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
            Spacer()
            if !item.isDir {
                Text(Fmt.bytes(item.size))
                    .foregroundStyle(.secondary)
                    .monospacedDigit()
            } else if query.isEmpty {
                Button {
                    folder = item.path
                } label: {
                    Image(systemName: "chevron.right")
                        .foregroundStyle(.secondary)
                        .frame(width: 22, height: 22)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .help("Open folder")
                .accessibilityLabel("Open \(item.name)")
            }
        }
        .padding(.vertical, 8)
        .padding(.horizontal, 8)
        .contentShape(Rectangle())
        .onTapGesture(count: 2) { if item.isDir && query.isEmpty { folder = item.path } }
        .simultaneousGesture(TapGesture().onEnded { if !kept { toggle(item) } })
    }

    private func toggle(_ item: FileItem) {
        if chosen.contains(item.path) { chosen.remove(item.path) } else { chosen.insert(item.path) }
    }

    private func load() async {
        loading = true
        defer { loading = false }
        do {
            let q = query.trimmingCharacters(in: .whitespaces)
            let list = q.isEmpty ? try await model.list(folder) : try await model.search(q, limit: 200)
            guard !Task.isCancelled else { return }
            items = list.sorted { a, b in
                a.isDir != b.isDir ? a.isDir : a.name.localizedStandardCompare(b.name) == .orderedAscending
            }
            error = nil
        } catch {
            if Task.isCancelled || error is CancellationError || (error as? URLError)?.code == .cancelled { return }
            self.error = (error as? EngineError)?.message ?? error.localizedDescription
        }
    }
}

// MARK: - Recently Deleted

struct DeletedTab: View {
    @EnvironmentObject var model: AppModel
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var items: [DeletedItem] = []
    @State private var selection: Set<String> = []
    @State private var error: String?
    @State private var busy: String?
    @State private var loading = false
    @State private var confirmForever: [DeletedItem] = []

    private var selectedItems: [DeletedItem] { items.filter { selection.contains($0.id) } }

    var body: some View {
        Group {
            if !model.status.connected {
                EmptyState(title: "Lockling is locked", systemImage: "lock", text: "Unlock it to see deleted files.")
            } else if items.isEmpty && !loading {
                EmptyState(title: "Nothing deleted", systemImage: "trash", text: "Deleted files stay here for 30 days, or 7 if they hadn't uploaded.")
            } else {
                ScrollView {
                    VStack(alignment: .leading, spacing: 12) {
                        VStack(spacing: 0) {
                            SelectAllHeader(total: items.count, selected: selection.count, loading: loading,
                                            leading: 16,
                                            onSelectAll: { selection = Set(items.map(\.id)) },
                                            onClear: { selection = [] })
                            Hairline()
                            ForEach(Array(items.enumerated()), id: \.element.id) { i, item in
                                if i > 0 { Hairline().padding(.leading, 84).padding(.trailing, 16) }
                                row(item)
                            }
                        }
                        .cleanCard()
                        Text(model.storageProvider == .google
                             ? "Items are removed for good 30 days after you delete them, or 7 days if they hadn't uploaded. Right-click an item to delete it now."
                             : "Items are removed for good 30 days after you delete them, or 7 days if they hadn't uploaded. Right-click an item to delete it now. They are kept in your own \(model.storageProvider.name) and count toward its storage until then.")
                            .font(.callout)
                            .foregroundStyle(.secondary)
                            .padding(.horizontal, 4)
                    }
                    .padding(22)
                    .padding(.bottom, selection.isEmpty ? 0 : 60) // room for the selection bar
                }
            }
        }
        .navigationTitle("Recently Deleted")
        .toolbar {
            ToolbarItem {
                Button {
                    Task { await load() }
                } label: {
                    Label("Refresh", systemImage: "arrow.clockwise")
                }
                .disabled(loading || !model.status.connected)
            }
        }
        .overlay(alignment: .bottom) {
            FloatingBottomStack(busy: busy, error: error, onDismissError: { error = nil }) {
                if !selection.isEmpty {
                    FloatingSelectionBar(count: selection.count, onClear: { selection = [] }) {
                        Button("Restore") { Task { await restore(selectedItems) } }
                            .glassButton()
                            .disabled(busy != nil)
                        Button("Delete Now…", role: .destructive) { confirmForever = selectedItems }
                            .glassButton()
                            .disabled(busy != nil)
                    }
                }
            }
        }
        .task(id: model.status.connected) { await load() }
        .alert(confirmTitle, isPresented: Binding(
            get: { !confirmForever.isEmpty }, set: { if !$0 { confirmForever = [] } })) {
            Button("Cancel", role: .cancel) {}
            Button("Delete Now", role: .destructive) {
                let targets = confirmForever
                Task { await forever(targets) }
            }
        } message: {
            Text("This can't be undone.")
        }
    }

    private var confirmTitle: String {
        confirmForever.count == 1 ? "Delete “\(confirmForever[0].name)” now?" : "Permanently delete \(confirmForever.count) items?"
    }

    private func row(_ item: DeletedItem) -> some View {
        let selected = selection.contains(item.id)
        return HStack(spacing: 0) {
            CheckBox(checked: selected) { toggle(item.id) }
                .padding(.leading, 16)
            CleanRow(icon: fileIcon(item.name, isDir: item.isDir),
                     title: item.name,
                     subtitle: "Deleted \(Fmt.relative(item.deletedAt))") {
                Button { Task { await restore([item]) } } label: {
                    Label("Restore", systemImage: "arrow.uturn.backward")
                }
                .glassButton()
                .disabled(busy != nil)
            }
        }
        .padding(.vertical, 4)
        .background(
            RoundedRectangle(cornerRadius: 8, style: .continuous)
                .fill(selected ? Surface.selection : Color.clear)
                .padding(.horizontal, 6)
        )
        .contentShape(Rectangle())
        .onTapGesture { toggle(item.id) }
        .help("Removed for good \(Fmt.relative(item.expiresAt))")
        .contextMenu {
            Button("Restore") { Task { await restore(selected ? selectedItems : [item]) } }
            Divider()
            Button("Delete Now…", role: .destructive) { confirmForever = selected ? selectedItems : [item] }
        }
    }

    private func toggle(_ id: String) {
        if selection.contains(id) { selection.remove(id) } else { selection.insert(id) }
    }

    private func load() async {
        guard model.status.connected else { items = []; selection = []; return }
        loading = true
        defer { loading = false }
        do {
            items = try await model.trash()
            selection.formIntersection(Set(items.map(\.id)))
            error = nil
        } catch {
            self.error = (error as? EngineError)?.message ?? error.localizedDescription
        }
    }

    /// Four at a time, with a count; what failed comes back with the reason.
    private func restore(_ targets: [DeletedItem]) async {
        guard !targets.isEmpty, busy == nil else { return }
        error = nil
        var done = 0
        var failed = 0
        var lastError: Error?
        busy = targets.count == 1 ? "Restoring “\(targets[0].name)”…" : "Restoring 0 of \(targets.count)…"
        var queue = targets[...]
        await withTaskGroup(of: (String, Error?).self) { group in
            func next() {
                guard let item = queue.popFirst() else { return }
                group.addTask { @MainActor in
                    do { try await model.restoreDeleted(item.id); return (item.id, nil) } catch { return (item.id, error) }
                }
            }
            for _ in 0..<4 { next() }
            for await (id, e) in group {
                done += 1
                if let e { failed += 1; lastError = e } else {
                    withAnimation(reduceMotion ? nil : .easeOut(duration: 0.2)) {
                        items.removeAll { $0.id == id }
                        selection.remove(id)
                    }
                }
                if targets.count > 1 { busy = "Restoring \(done) of \(targets.count)…" }
                next()
            }
        }
        busy = nil
        if let lastError {
            let why = (lastError as? EngineError)?.message ?? lastError.localizedDescription
            error = failed == 1 ? why : "\(failed) items couldn't be restored. \(why)"
        }
    }

    /// One request for all of them.
    private func forever(_ targets: [DeletedItem]) async {
        guard !targets.isEmpty, busy == nil else { return }
        error = nil
        busy = targets.count == 1 ? "Deleting “\(targets[0].name)”…" : "Deleting \(targets.count) items…"
        let failed = await model.deleteForever(targets.map(\.id))
        busy = nil
        let failedIDs = Set(failed.map(\.id))
        withAnimation(reduceMotion ? nil : .easeOut(duration: 0.2)) {
            items.removeAll { t in targets.contains(where: { $0.id == t.id }) && !failedIDs.contains(t.id) }
            selection.subtract(targets.map(\.id).filter { !failedIDs.contains($0) })
        }
        if let first = failed.first {
            let why = (first.error as? EngineError)?.message ?? first.error.localizedDescription
            error = failed.count == 1 ? why : "\(failed.count) of \(targets.count) items couldn't be deleted. \(why)"
            await load()
        }
    }
}

// MARK: - Empty state

/// The system empty state on macOS 14+, and the same layout on macOS 13.
struct EmptyState<Actions: View>: View {
    var title: String
    var systemImage: String
    var text: String
    @ViewBuilder var actions: () -> Actions

    var body: some View {
        if #available(macOS 14.0, *) {
            ContentUnavailableView {
                Label(title, systemImage: systemImage)
            } description: {
                Text(text)
            } actions: {
                actions()
            }
        } else {
            VStack(spacing: 10) {
                Image(systemName: systemImage)
                    .font(.system(size: 34, weight: .light))
                    .foregroundStyle(.secondary)
                Text(title).font(.title3.weight(.semibold))
                Text(text).foregroundStyle(.secondary).multilineTextAlignment(.center)
                actions()
            }
            .padding(30)
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }
}

extension EmptyState where Actions == EmptyView {
    init(title: String, systemImage: String, text: String) {
        self.init(title: title, systemImage: systemImage, text: text) { EmptyView() }
    }
}
