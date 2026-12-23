import AppKit
import SwiftUI

// MARK: - macOS Liquid Glass Primitives

/// Wraps sibling glass controls in a native `GlassEffectContainer` on macOS 26+
/// so adjacent pills/buttons refract and morph together seamlessly.
struct GlassGroup<Content: View>: View {
    var spacing: CGFloat = 8
    @ViewBuilder var content: () -> Content

    var body: some View {
        if #available(macOS 26.0, *) {
            GlassEffectContainer(spacing: spacing) {
                content()
            }
        } else {
            content()
        }
    }
}

extension View {
    /// Content surfaces are the clean white card (see `cleanCard`), not
    /// glass. Liquid Glass stays with the system's own chrome: the
    /// toolbar, the sidebar and the popover. `tint` and `interactive` are
    /// kept for call sites and ignored.
    func liquidGlassSurface(
        cornerRadius: CGFloat = 14,
        tint: Color? = nil,
        interactive: Bool = false
    ) -> some View {
        cleanCard(radius: min(cornerRadius, 14))
    }

    /// A floating pill (progress chips, errors, the selection bar): a
    /// white (or #2C2C2E) capsule with a hairline edge and a soft shadow.
    func liquidGlassCapsule(
        tint: Color? = nil,
        interactive: Bool = false
    ) -> some View {
        self
            .background(Capsule().fill(Surface.raised))
            .overlay(Capsule().strokeBorder(Surface.line, lineWidth: 1))
            .shadow(color: .black.opacity(0.10), radius: 12, y: 4)
    }

    /// A grouped-settings card.
    func darkBentoCard(cornerRadius: CGFloat = 14) -> some View {
        cleanCard(radius: cornerRadius)
    }
}

// MARK: - Pill buttons

struct GlassPillButton: View {
    var title: String
    var icon: String? = nil
    var prominent: Bool = false
    var lightSurface: Bool = false
    var action: () -> Void

    var body: some View {
        Button(action: action) {
            HStack(spacing: 6) {
                if let icon {
                    Image(systemName: icon)
                        .font(.system(size: 11.5, weight: .medium))
                }
                Text(title)
            }
        }
        .modifier(PillStyleModifier(prominent: prominent))
    }
}

private struct PillStyleModifier: ViewModifier {
    var prominent: Bool
    func body(content: Content) -> some View {
        if prominent {
            content.buttonStyle(InkButtonStyle())
        } else {
            content.buttonStyle(OutlinePillStyle())
        }
    }
}

// MARK: - Folder card

/// A folder in the grid: a clean card with a plain grey folder, the name
/// and a grey count line ("14 files · 2 folders").
struct TactileFolderCard: View {
    var name: String
    var subtitle: String
    var isOffline: Bool = false
    var isSelected: Bool = false
    var compact: Bool = false
    var onOpen: () -> Void = {}

    @State private var hovering = false
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack(alignment: .top) {
                Image(systemName: "folder.fill")
                    .font(.system(size: compact ? 30 : 36, weight: .regular))
                    .foregroundStyle(Surface.folder)
                Spacer(minLength: 4)
                if isOffline {
                    Image(systemName: "arrow.down.circle")
                        .font(.system(size: 13))
                        .foregroundStyle(.secondary)
                        .help("Kept on this Mac")
                }
            }
            Spacer(minLength: 10)
            VStack(alignment: .leading, spacing: 2) {
                Text(name)
                    .font(.system(size: 14, weight: .medium))
                    .lineLimit(1)
                    .truncationMode(.middle)
                Text(subtitle)
                    .font(.system(size: 12.5))
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .minimumScaleFactor(0.8)
            }
        }
        .padding(14)
        .frame(maxWidth: .infinity, minHeight: compact ? 104 : 116, alignment: .topLeading)
        .softCard(selected: isSelected, hovering: hovering)
        .animation(Motion.hover(reduceMotion), value: hovering)
        .animation(.easeOut(duration: 0.15), value: isSelected)
        .contentShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
        .onHover { hovering = $0 }
        .onTapGesture(count: 2) { onOpen() }
        .accessibilityElement(children: .combine)
        .accessibilityLabel("\(name), folder, \(subtitle)")
    }
}

extension View {
    /// The clean card behind folder and file cards. Selection is a grey
    /// wash and a darker hairline, never an accent colour.
    func softCard(selected: Bool, hovering: Bool, cornerRadius: CGFloat = 14) -> some View {
        let shape = RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
        return self
            .background(shape.fill(Surface.card))
            .overlay(shape.fill(selected ? Surface.selection : (hovering ? Surface.hover : Color.clear)).allowsHitTesting(false))
            .overlay(shape.strokeBorder(selected ? Color.primary.opacity(0.35) : Surface.line, lineWidth: 1))
            .shadow(color: .black.opacity(hovering ? 0.09 : 0.05), radius: hovering ? 14 : 10, y: hovering ? 6 : 4)
    }
}

// MARK: - File card

/// A file as a clean card matching the folder cards: a plain icon, the
/// name, and a grey type and size line.
struct FileBentoCard: View {
    var item: FileItem
    var isSelected: Bool
    var onOpen: () -> Void

    @State private var hovering = false
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var extLabel: String {
        let ext = (item.name as NSString).pathExtension.uppercased()
        return ext.isEmpty ? "File" : ext
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            HStack(alignment: .top) {
                Image(systemName: fileIcon(item.name, isDir: false))
                    .font(.system(size: 26, weight: .light))
                    .foregroundStyle(.secondary)
                Spacer(minLength: 4)
                if item.offline ?? false {
                    Image(systemName: "arrow.down.circle")
                        .font(.system(size: 13))
                        .foregroundStyle(.secondary)
                        .help("Kept on this Mac")
                }
            }
            Spacer(minLength: 10)
            VStack(alignment: .leading, spacing: 2) {
                Text(item.name)
                    .font(.system(size: 14, weight: .medium))
                    .lineLimit(1)
                    .truncationMode(.middle)
                Text("\(extLabel) · \(Fmt.bytes(item.size))")
                    .font(.system(size: 12.5))
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
            }
        }
        .padding(14)
        .frame(maxWidth: .infinity, minHeight: 104, alignment: .topLeading)
        .softCard(selected: isSelected, hovering: hovering)
        .animation(Motion.hover(reduceMotion), value: hovering)
        .animation(.easeOut(duration: 0.15), value: isSelected)
        .contentShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
        .onHover { hovering = $0 }
        .onTapGesture(count: 2) { onOpen() }
        .help(item.modified.map { "Modified \(Fmt.relative($0))" } ?? item.name)
    }
}

// MARK: - Multi-select pieces (Files, Recently Deleted, Kept on This Mac)

/// The "N selected" line with a select-all checkbox that tops a list.
struct SelectAllHeader: View {
    var total: Int
    var selected: Int
    var loading = false
    var leading: CGFloat = 13
    var onSelectAll: () -> Void
    var onClear: () -> Void

    var body: some View {
        let all = total > 0 && selected == total
        let some = selected > 0 && !all
        HStack(spacing: 10) {
            CheckBox(checked: all, mixed: some) {
                if all || some { onClear() } else { onSelectAll() }
            }
            .help(all || some ? "Deselect all" : "Select all")
            Text(selected == 0 ? Fmt.items(total) : "\(selected) selected")
                .font(.callout)
                .foregroundStyle(.secondary)
                .monospacedDigit()
            Spacer()
            if loading {
                ProgressView().controlSize(.small)
            }
        }
        .padding(.leading, leading)
        .padding(.trailing, 16)
        .padding(.vertical, 7)
        // A fixed height and no animation: the header is always there and
        // only its words change, so the list under it never shifts.
        .frame(height: 32)
        .transaction { $0.animation = nil }
    }
}

/// The floating pill with "N selected", the actions that fit the screen,
/// and a clear button.
struct FloatingSelectionBar<Actions: View>: View {
    var count: Int
    var onClear: () -> Void
    @ViewBuilder var actions: () -> Actions

    var body: some View {
        GlassGroup(spacing: 6) {
            HStack(spacing: 6) {
                Text("\(count) selected")
                    .font(.callout.weight(.semibold))
                    .monospacedDigit()
                    .padding(.horizontal, 10)
                actions()
                Button(action: onClear) {
                    Image(systemName: "xmark")
                        .frame(width: 14, height: 14)
                }
                .glassButton(circle: true)
                .help("Clear selection (Esc)")
                .accessibilityLabel("Clear selection")
            }
            .padding(6)
            .liquidGlassCapsule()
        }
        .transaction { $0.animation = nil } // the count changes in place, no morphing
    }
}

/// What floats at the bottom of a list: a "Deleting 3 items…" capsule with
/// a spinner, an error capsule (click to dismiss), and the selection bar.
struct FloatingBottomStack<Bar: View>: View {
    var busy: String?
    var error: String?
    var onDismissError: () -> Void
    @ViewBuilder var bar: () -> Bar
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    var body: some View {
        VStack(spacing: 8) {
            if let busy {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text(busy).lineLimit(1).truncationMode(.middle)
                }
                .padding(.horizontal, 14)
                .padding(.vertical, 8)
                .liquidGlassCapsule()
                .transition(.opacity)
            }
            if let error {
                Label(error, systemImage: "exclamationmark.triangle.fill")
                    .foregroundStyle(Theme.danger)
                    .padding(.horizontal, 14)
                    .padding(.vertical, 8)
                    .liquidGlassCapsule()
                    .transition(.opacity)
                    .onTapGesture(perform: onDismissError)
                    .help("Click to dismiss")
            }
            bar()
                .transition(.opacity)
        }
        .padding(14)
        .animation(reduceMotion ? nil : .easeOut(duration: 0.18), value: busy)
        .animation(reduceMotion ? nil : .easeOut(duration: 0.18), value: error)
    }
}

// MARK: - File Picker Helper

@MainActor
func pickFilesToUpload(model: AppModel, into folder: String = "") {
    NSApp.activate(ignoringOtherApps: true)
    let panel = NSOpenPanel()
    panel.allowsMultipleSelection = true
    panel.canChooseDirectories = true
    panel.canChooseFiles = true
    panel.prompt = "Add"
    panel.message = "Choose files or folders to add to Lockling. They're encrypted on this Mac first."
    if panel.runModal() == .OK, !panel.urls.isEmpty {
        model.handleDrop(panel.urls, into: folder)
    }
}

// MARK: - Card rows

/// Cards side by side when each gets at least `minItemWidth`, stacked
/// otherwise, so a narrow window never squeezes a card's text and buttons.
/// Side by side, the cards share the width equally and the row is as tall as
/// the tallest; stacked, each takes the full width.
struct CardRow: Layout {
    var spacing: CGFloat = 16
    var minItemWidth: CGFloat = 360

    private func sideBySide(_ width: CGFloat, _ n: Int) -> Bool {
        n <= 1 || width >= CGFloat(n) * minItemWidth + CGFloat(n - 1) * spacing
    }

    private func itemWidth(_ width: CGFloat, _ n: Int) -> CGFloat {
        (width - CGFloat(n - 1) * spacing) / CGFloat(n)
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let n = subviews.count
        guard n > 0 else { return .zero }
        let width = proposal.width ?? (CGFloat(n) * minItemWidth + CGFloat(n - 1) * spacing)
        if sideBySide(width, n) {
            let w = itemWidth(width, n)
            let h = subviews.map { $0.sizeThatFits(ProposedViewSize(width: w, height: nil)).height }.max() ?? 0
            return CGSize(width: width, height: h)
        }
        let heights = subviews.map { $0.sizeThatFits(ProposedViewSize(width: width, height: nil)).height }
        return CGSize(width: width, height: heights.reduce(0, +) + CGFloat(n - 1) * spacing)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        let n = subviews.count
        guard n > 0 else { return }
        if sideBySide(bounds.width, n) {
            let w = itemWidth(bounds.width, n)
            var x = bounds.minX
            for s in subviews {
                s.place(at: CGPoint(x: x, y: bounds.minY), proposal: ProposedViewSize(width: w, height: bounds.height))
                x += w + spacing
            }
        } else {
            var y = bounds.minY
            for s in subviews {
                let h = s.sizeThatFits(ProposedViewSize(width: bounds.width, height: nil)).height
                s.place(at: CGPoint(x: bounds.minX, y: y), proposal: ProposedViewSize(width: bounds.width, height: h))
                y += h + spacing
            }
        }
    }
}
