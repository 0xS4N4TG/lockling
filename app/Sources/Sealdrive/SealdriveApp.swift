import AppKit
import Carbon
import SwiftUI

@main
enum SealdriveMain {
    @MainActor
    static func main() {
        let app = NSApplication.shared
        let delegate = AppDelegate()
        app.delegate = delegate
        app.setActivationPolicy(.accessory) // menu bar app, no Dock icon
        withExtendedLifetime(delegate) { app.run() }
    }
}

@MainActor
final class AppDelegate: NSObject, NSApplicationDelegate {
    let model = AppModel.shared
    private var statusItem: NSStatusItem!
    private let popover = NSPopover()
    private var window: NSWindow?
    private var searchPanel: QuickSearchPanel?
    private var hotKey: HotKey?
    private let dropTarget = StatusDropTarget()
    private var iconObserver: Task<Void, Never>?
    private let shareHUD = ShareHUDPanel()

    func applicationDidFinishLaunching(_ notification: Notification) {
        // Only one Sealdrive may run. Two copies start two engines that
        // fight over the item store, and Finder talks to whichever wrote
        // fp-endpoint.json last (often the one that couldn't open it).
        let me = NSRunningApplication.current
        if let other = NSRunningApplication.runningApplications(withBundleIdentifier: Bundle.main.bundleIdentifier ?? "")
            .first(where: { $0.processIdentifier != me.processIdentifier && !$0.isTerminated }) {
            // Quit quietly. Never activate the running copy: a second launch
            // from a build, a test or a script must not take focus.
            NSApp.terminate(nil)
            return
        }
        NeutralTextSelection.install()
        _ = Updates.shared // starts the daily update check
        ShareLinks.shared.startObserving(model: model)
        ShareLinks.shared.onEvent = { [weak self] kind in self?.showShareHUD(kind) }
        shareHUD.onClick = { [weak self] in
            self?.shareHUD.dismiss()
            self?.showPopover()
        }
        setUpMenuBar()
        setUpMainMenu()
        hotKey = HotKey(keyCode: UInt32(kVK_ANSI_O), modifiers: UInt32(controlKey | optionKey)) { [weak self] in
            self?.toggleSearch()
        }
        Task {
            await model.start()
            if model.phase != .ready { showWindow(tab: nil) }
        }
        iconObserver = Task { [weak self] in
            while !Task.isCancelled {
                self?.updateIcon()
                try? await Task.sleep(nanoseconds: 1_000_000_000)
            }
        }
    }

    func applicationShouldTerminate(_ sender: NSApplication) -> NSApplication.TerminateReply {
        let pending = max(model.status.pendingUploads, model.status.uploadList.count)
        if pending > 0 {
            let alert = NSAlert()
            alert.messageText = pending == 1 ? "1 file hasn\u{2019}t uploaded yet" : "\(pending) files haven\u{2019}t uploaded yet"
            alert.informativeText = (model.status.connected && !model.status.paused
                ? "Lockling keeps uploading for up to 2 minutes before it quits. " : "")
                + "Files that don\u{2019}t finish aren\u{2019}t deleted: they stay on this Mac and upload the next time you open and unlock Lockling."
            alert.addButton(withTitle: "Quit")
            alert.addButton(withTitle: "Cancel")
            NSApp.activate(ignoringOtherApps: true)
            if alert.runModal() != .alertFirstButtonReturn { return .terminateCancel }
        }
        Task {
            await model.engine.shutdown(timeout: 15 * 60)
            sender.reply(toApplicationShouldTerminate: true)
        }
        return .terminateLater
    }

    func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool) -> Bool {
        showWindow(tab: nil)
        return true
    }

    // MARK: Menu bar

    private func setUpMenuBar() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        if let button = statusItem.button {
            button.image = MenuIcon.image(.normal)
            button.action = #selector(togglePopover(_:))
            button.target = self
            button.toolTip = "Lockling"
            // Dropping files on the icon copies them into the drive.
            button.window?.registerForDraggedTypes([.fileURL])
            button.window?.delegate = dropTarget
        }
        dropTarget.onEnter = { [weak self] in self?.showPopover() }
        dropTarget.onDrop = { [weak self] urls in
            self?.showPopover()
            self?.model.handleDrop(urls)
        }

        let root = MenuBarView(
            openWindow: { [weak self] tab in self?.popover.performClose(nil); self?.showWindow(tab: tab) },
            openSearch: { [weak self] in self?.popover.performClose(nil); self?.toggleSearch() },
            quit: { NSApp.terminate(nil) }
        ).environmentObject(model)
        let host = NSHostingController(rootView: root)
        // Let the popover follow the SwiftUI content's size. Without this
        // the popover opens at a fixed 320x320, is placed with that height
        // under the icon, then shrinks to the real height from the top,
        // leaving a big gap under the menu bar.
        host.sizingOptions = [.preferredContentSize]
        popover.contentViewController = host
        popover.behavior = .transient
        popover.animates = true
    }

    private var iconState: MenuIcon.State?

    private func updateIcon() {
        let s = model.status
        let state: MenuIcon.State
        if model.phase != .ready || !s.connected {
            state = .offline
        } else if s.paused && s.isUploading {
            state = .paused
        } else if s.isUploading {
            state = .uploading
        } else {
            state = .normal
        }
        if iconState != state {
            iconState = state
            statusItem.button?.image = MenuIcon.image(state)
        }
    }

    /// The small card under the menu bar icon after Copy Lockling Link.
    private func showShareHUD(_ kind: ShareHUD.Kind) {
        guard let button = statusItem.button, let w = button.window else { return }
        let frame = w.convertToScreen(button.convert(button.bounds, to: nil))
        shareHUD.present(kind, under: frame)
    }

    @objc private func togglePopover(_ sender: Any?) {
        if popover.isShown { popover.performClose(sender) } else { showPopover() }
    }

    private func showPopover() {
        guard let button = statusItem.button, !popover.isShown else { return }
        if let v = popover.contentViewController?.view {
            v.layoutSubtreeIfNeeded()
            let fit = v.fittingSize
            if fit.width > 0, fit.height > 0 { popover.contentSize = fit }
        }
        if let anchor = menuBarAnchor(for: button) {
            popover.show(relativeTo: anchor.contentView!.bounds, of: anchor.contentView!, preferredEdge: .minY)
        } else {
            popover.show(relativeTo: button.bounds, of: button, preferredEdge: .minY)
        }
        popover.contentViewController?.view.window?.makeKey()
    }

    /// Menu bar managers such as Thaw, Ice and Bartender can show the icon
    /// in a second bar below the menu bar; anchored there, the popover
    /// opens far down the screen. When the button isn't in the real menu
    /// bar, hang the popover from the top of the screen under the icon,
    /// using a tiny invisible window as the anchor.
    private var anchorWindow: NSWindow?
    private func menuBarAnchor(for button: NSStatusBarButton) -> NSWindow? {
        guard let bw = button.window, let screen = bw.screen ?? NSScreen.main else { return nil }
        let r = bw.convertToScreen(button.convert(button.bounds, to: nil))
        let barBottom = screen.visibleFrame.maxY
        if r.minY >= barBottom - 2 { return nil } // already in the menu bar
        let w = anchorWindow ?? {
            let w = NSWindow(contentRect: .zero, styleMask: .borderless, backing: .buffered, defer: true)
            w.isOpaque = false
            w.backgroundColor = .clear
            w.ignoresMouseEvents = true
            w.level = .statusBar
            w.collectionBehavior = [.canJoinAllSpaces, .transient, .ignoresCycle]
            anchorWindow = w
            return w
        }()
        w.setFrame(NSRect(x: r.midX - 1, y: barBottom - 1, width: 2, height: 1), display: false)
        w.orderFront(nil)
        return w
    }

    // MARK: Main window

    func showWindow(tab: WindowTab?) {
        if let tab { model.tab = tab }
        if window == nil {
            let root = MainWindowView(openSearch: { [weak self] in self?.toggleSearch() })
                .environmentObject(model)
            let host = NSHostingController(rootView: root)
            // Let SwiftUI's .toolbar and navigation titles drive the window's
            // own toolbar, so on macOS 26 it is the native Liquid Glass bar
            // (grouped glass controls, floating inset sidebar), not a
            // painted strip.
            if #available(macOS 14.0, *) {
                host.sceneBridgingOptions = [.toolbars, .title]
            }
            let w = NSWindow(contentViewController: host)
            w.title = "Lockling"
            w.setContentSize(NSSize(width: 960, height: 640))
            w.minSize = NSSize(width: 780, height: 520)
            w.styleMask = [.titled, .closable, .miniaturizable, .resizable, .fullSizeContentView]
            w.toolbarStyle = .unified
            w.backgroundColor = Surface.nsWindow
            w.isReleasedWhenClosed = false
            w.setFrameAutosaveName("SealdriveMain")
            w.center()
            w.delegate = self
            window = w
        }
        // While the window is open Lockling is a normal app: in the Dock and
        // in ⌘Tab. It goes back to menu bar only when the window closes.
        if NSApp.activationPolicy() != .regular {
            NSApp.setActivationPolicy(.regular)
        }
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)
    }

    // MARK: Quick search (⌃⌥O)

    func toggleSearch() {
        if searchPanel == nil {
            searchPanel = QuickSearchPanel(model: model)
        }
        searchPanel?.toggle()
    }

    // MARK: Menu (for ⌘Q, ⌘W, copy/paste in text fields)

    private func setUpMainMenu() {
        let main = NSMenu()
        let appItem = NSMenuItem()
        main.addItem(appItem)
        let appMenu = NSMenu()
        appMenu.addItem(withTitle: "About Lockling", action: #selector(NSApplication.orderFrontStandardAboutPanel(_:)), keyEquivalent: "")
        let updates = appMenu.addItem(withTitle: "Check for Updates…", action: #selector(Updates.checkForUpdates(_:)), keyEquivalent: "")
        updates.target = Updates.shared
        appMenu.addItem(.separator())
        appMenu.addItem(withTitle: "Quit Lockling", action: #selector(NSApplication.terminate(_:)), keyEquivalent: "q")
        appItem.submenu = appMenu

        let editItem = NSMenuItem()
        main.addItem(editItem)
        let edit = NSMenu(title: "Edit")
        edit.addItem(withTitle: "Cut", action: #selector(NSText.cut(_:)), keyEquivalent: "x")
        edit.addItem(withTitle: "Copy", action: #selector(NSText.copy(_:)), keyEquivalent: "c")
        edit.addItem(withTitle: "Paste", action: #selector(NSText.paste(_:)), keyEquivalent: "v")
        edit.addItem(withTitle: "Select All", action: #selector(NSText.selectAll(_:)), keyEquivalent: "a")
        editItem.submenu = edit

        let windowItem = NSMenuItem()
        main.addItem(windowItem)
        let win = NSMenu(title: "Window")
        win.addItem(withTitle: "Close", action: #selector(NSWindow.performClose(_:)), keyEquivalent: "w")
        windowItem.submenu = win
        NSApp.mainMenu = main
    }
}

/// Receives files dragged onto the menu bar icon. NSWindow passes dragging
/// calls to its delegate when no view in it takes them.
final class StatusDropTarget: NSObject, NSWindowDelegate, NSDraggingDestination {
    var onEnter: () -> Void = {}
    var onDrop: ([URL]) -> Void = { _ in }

    func draggingEntered(_ sender: NSDraggingInfo) -> NSDragOperation {
        onEnter()
        return .copy
    }

    func draggingUpdated(_ sender: NSDraggingInfo) -> NSDragOperation { .copy }

    func performDragOperation(_ sender: NSDraggingInfo) -> Bool {
        let urls = sender.draggingPasteboard.readObjects(forClasses: [NSURL.self],
                                                         options: [.urlReadingFileURLsOnly: true]) as? [URL] ?? []
        guard !urls.isEmpty else { return false }
        onDrop(urls)
        return true
    }
}

/// System-wide shortcut through Carbon's RegisterEventHotKey. It needs no
/// Accessibility permission.
final class HotKey {
    private var ref: EventHotKeyRef?
    private var handler: EventHandlerRef?
    private let action: () -> Void

    init(keyCode: UInt32, modifiers: UInt32, action: @escaping () -> Void) {
        self.action = action
        var spec = EventTypeSpec(eventClass: OSType(kEventClassKeyboard), eventKind: UInt32(kEventHotKeyPressed))
        let me = Unmanaged.passUnretained(self).toOpaque()
        InstallEventHandler(GetApplicationEventTarget(), { _, _, userData in
            guard let userData else { return noErr }
            let hk = Unmanaged<HotKey>.fromOpaque(userData).takeUnretainedValue()
            DispatchQueue.main.async { hk.action() }
            return noErr
        }, 1, &spec, me, &handler)
        let id = EventHotKeyID(signature: OSType(0x5344_5256), id: 1) // "SDRV"
        RegisterEventHotKey(keyCode, modifiers, id, GetApplicationEventTarget(), 0, &ref)
    }

    deinit {
        if let ref { UnregisterEventHotKey(ref) }
        if let handler { RemoveEventHandler(handler) }
    }
}

extension AppDelegate: NSWindowDelegate {
    /// The main window closed: back to a menu bar app with no Dock icon.
    func windowWillClose(_ notification: Notification) {
        guard (notification.object as? NSWindow) === window else { return }
        NSApp.setActivationPolicy(.accessory)
    }
}
