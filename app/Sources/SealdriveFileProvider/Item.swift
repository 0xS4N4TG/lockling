import FileProvider
import UniformTypeIdentifiers

/// A file or folder as Finder sees it (PRD 6.1). The engine's "root" and
/// "trash" are the system's root and Trash containers; every other item
/// keeps the engine's random ID for life, through renames and moves.
final class FPItem: NSObject, NSFileProviderItem {
    let data: FPItemData

    init(_ data: FPItemData) {
        self.data = data
    }

    static func identifier(_ engineID: String) -> NSFileProviderItemIdentifier {
        switch engineID {
        case "root": return .rootContainer
        case "trash": return .trashContainer
        default: return NSFileProviderItemIdentifier(engineID)
        }
    }

    static func engineID(_ id: NSFileProviderItemIdentifier) -> String {
        if id == .rootContainer { return "root" }
        if id == .trashContainer { return "trash" }
        return id.rawValue
    }

    private var isRoot: Bool { data.id == "root" }
    private var isTrash: Bool { data.id == "trash" }
    private var inTrash: Bool { data.parent == "trash" && !isTrash }

    var itemIdentifier: NSFileProviderItemIdentifier { Self.identifier(data.id) }

    var parentItemIdentifier: NSFileProviderItemIdentifier {
        if isRoot || isTrash { return .rootContainer }
        return Self.identifier(data.parent)
    }

    var filename: String {
        if isRoot { return "Lockling" }
        if isTrash { return "Trash" }
        return data.name
    }

    var contentType: UTType {
        let ext = (data.name as NSString).pathExtension
        if data.dir {
            // Bundles such as .pages or .app show as single documents.
            if !ext.isEmpty, let t = UTType(filenameExtension: ext), t.conforms(to: .package) { return t }
            return .folder
        }
        return ext.isEmpty ? .data : (UTType(filenameExtension: ext) ?? .data)
    }

    var capabilities: NSFileProviderItemCapabilities {
        if isRoot || isTrash {
            return [.allowsReading, .allowsContentEnumerating, .allowsAddingSubItems]
        }
        if inTrash {
            // Put Back (move out), delete for good, and read: Quick Look
            // and opening a file from Finder's Trash (the engine reads bin
            // items by Drive ID).
            return data.dir ? [.allowsReparenting, .allowsDeleting, .allowsContentEnumerating]
                            : [.allowsReading, .allowsReparenting, .allowsDeleting]
        }
        var capabilities: NSFileProviderItemCapabilities = [.allowsReading, .allowsRenaming,
            .allowsReparenting, .allowsDeleting]
        // Until the cloud has it and the rest of its folder, macOS must not
        // remove its copy.
        if data.waiting != true { capabilities.insert(.allowsEvicting) }
        if data.dir {
            capabilities.formUnion([.allowsContentEnumerating, .allowsAddingSubItems])
        } else {
            capabilities.insert(.allowsWriting)
        }
        if data.noTrash != true {
            capabilities.insert(.allowsTrashing)
        }
        if data.readOnly == true {
            // A backup of a folder of this Mac: the next round would undo
            // a change.
            capabilities.subtract([.allowsWriting, .allowsAddingSubItems, .allowsRenaming, .allowsReparenting])
        }
        if data.fixed == true {
            capabilities.subtract([.allowsRenaming, .allowsReparenting, .allowsDeleting, .allowsTrashing])
        }
        return capabilities
    }

    /// False until the cloud has the file and the rest of its folder.
    /// Finder shows it as waiting, and macOS keeps its own copy meanwhile.
    var isUploaded: Bool { data.waiting != true }

    var documentSize: NSNumber? { data.dir ? nil : NSNumber(value: data.size) }

    var contentModificationDate: Date? {
        data.modTime.timeIntervalSince1970 > 0 ? data.modTime : nil
    }

    var itemVersion: NSFileProviderItemVersion {
        NSFileProviderItemVersion(contentVersion: Data(data.contentVersion.utf8),
                                  metadataVersion: Data(data.metadataVersion.utf8))
    }

    /// Keep Downloaded (PRD 6.6): pinned items download at once and stay.
    var contentPolicy: NSFileProviderContentPolicy {
        data.pinned ? .downloadEagerlyAndKeepDownloaded : .inherited
    }
}
