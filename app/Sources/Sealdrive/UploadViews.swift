import SwiftUI
import UniformTypeIdentifiers

// MARK: - Upload progress

/// Upload progress: a line with the percentage, "Uploading" and the file
/// name, and under it a 9 pt bar, ink on a grey track, with an
/// optional pause button at the end of the line.
///
/// The engine has no per-file cancel, so there is no cancel button.
struct UploadPill: View {
    @EnvironmentObject var model: AppModel
    var height: CGFloat = 56
    var showsControls = true
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var fraction: Double {
        let s = model.status
        guard s.uploadBytes > 0 else { return 0 }
        return min(1, max(0, Double(s.uploadDone) / Double(s.uploadBytes)))
    }

    private var fileLine: String {
        let s = model.status
        let n = max(s.uploadList.count, s.pendingUploads)
        guard let first = s.uploadList.first else {
            return n == 1 ? "1 file" : "\(n) files"
        }
        let name = (first.name as NSString).lastPathComponent
        return n > 1 ? "\(name) · \(n - 1) more" : name
    }

    var body: some View {
        let paused = model.status.paused
        let fill: Color = paused ? Palette.ink.opacity(0.45) : Palette.ink
        VStack(alignment: .leading, spacing: 9) {
            HStack(spacing: 8) {
                Text("\(Int((fraction * 100).rounded()))%")
                    .font(.system(size: 13, weight: .semibold))
                    .monospacedDigit()
                    .numericTransition()
                Text(paused ? "Paused" : "Uploading")
                    .font(.system(size: 13))
                    .foregroundStyle(.secondary)
                Spacer(minLength: 8)
                Text(fileLine)
                    .font(.system(size: 12.5))
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .truncationMode(.middle)
                if showsControls {
                    Button {
                        model.togglePause()
                    } label: {
                        Image(systemName: paused ? "play.fill" : "pause.fill")
                            .font(.system(size: 10, weight: .semibold))
                            .frame(width: 24, height: 24)
                            .background(Circle().fill(Surface.track))
                            .contentShape(Circle())
                    }
                    .buttonStyle(.plain)
                    .help(paused ? "Resume uploads" : "Pause uploads")
                    .accessibilityLabel(paused ? "Resume uploads" : "Pause uploads")
                }
            }
            GeometryReader { geo in
                ZStack(alignment: .leading) {
                    Capsule().fill(Surface.track)
                    ZStack(alignment: .trailing) {
                        Capsule().fill(fill)
                        BarHairlines()
                        if !paused { BarFizz(active: !reduceMotion) }
                    }
                    .frame(width: max(9, geo.size.width * fraction))
                    .clipShape(Capsule())
                }
            }
            .frame(height: 12)
        }
        .animation(.easeOut(duration: reduceMotion ? 0.1 : 0.2), value: fraction)
        .animation(.easeOut(duration: 0.2), value: paused)
        .accessibilityElement(children: .contain)
        .accessibilityLabel("\(Int(fraction * 100)) percent uploaded")
    }
}

/// Fine diagonal lines across the bar's fill: static texture, a touch
/// lighter than the fill.
struct BarHairlines: View {
    var body: some View {
        Canvas { gc, size in
            var p = Path()
            var x: CGFloat = -size.height
            while x < size.width {
                p.move(to: CGPoint(x: x, y: size.height))
                p.addLine(to: CGPoint(x: x + size.height, y: 0))
                x += 5
            }
            gc.stroke(p, with: .color(Palette.onInk.opacity(0.09)), lineWidth: 0.75)
        }
        .allowsHitTesting(false)
    }
}

/// A few small bubbles drifting back from the fill's leading edge.
/// With Reduce Motion on nothing is drawn, so the bar stays still.
struct BarFizz: View {
    var active: Bool

    var body: some View {
        TimelineView(.animation(minimumInterval: 1 / 30, paused: !active)) { ctx in
            Canvas { gc, size in
                guard active else { return }
                let t = ctx.date.timeIntervalSinceReferenceDate
                for i in 0..<8 {
                    let seed = Double(i) * 12.9898
                    let speed = 0.35 + (sin(seed) + 1) * 0.25
                    let life = (t * speed + Double(i) / 8).truncatingRemainder(dividingBy: 1)
                    // Born at the right end (the fill's edge), drifting left into it.
                    let x = size.width - 3 - life * min(44, size.width * 0.8)
                    let y = size.height / 2 + sin(t * 1.7 + seed) * size.height * 0.22 * (0.4 + life)
                    let r = (0.9 + (cos(seed) + 1) * 0.5) * (1 - life * 0.5)
                    let alpha = sin(life * .pi) * 0.3
                    gc.fill(Path(ellipseIn: CGRect(x: x - r, y: y - r, width: r * 2, height: r * 2)),
                            with: .color(Palette.onInk.opacity(alpha)))
                }
            }
        }
        .allowsHitTesting(false)
    }
}

/// Upload progress for the popover and the Files view: the pill, then
/// bytes and time left when it's a real transfer.
struct UploadSection: View {
    @EnvironmentObject var model: AppModel
    var height: CGFloat = 56

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            UploadPill(height: height)
            UploadCaption()
                .padding(.horizontal, 8)
        }
    }
}

/// "1.2 GB of 2 GB" on the left and the time left on the right. Bytes only
/// for real transfers: with many small files the total is tiny and jumps.
struct UploadCaption: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        let s = model.status
        if s.uploadBytes >= 1 << 20 {
            HStack {
                Text("\(Fmt.bytes(s.uploadDone)) of \(Fmt.bytes(s.uploadBytes))")
                Spacer()
                if let left = timeLeft { Text(left) }
            }
            .font(.caption)
            .foregroundStyle(.secondary)
            .monospacedDigit()
        }
    }

    private var timeLeft: String? {
        let s = model.status
        let left = s.uploadBytes - s.uploadDone
        guard !s.paused, model.uploadRate > 1, left > 0 else { return nil }
        return "about \(Fmt.duration(Double(left) / model.uploadRate)) left"
    }
}

/// The Overview's upload card: a heading with the speed, a pause button,
/// the pill and the caption.
struct UploadCard: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        let s = model.status
        let n = max(s.uploadList.count, s.pendingUploads)
        VStack(alignment: .leading, spacing: 14) {
            HStack(alignment: .firstTextBaseline, spacing: 6) {
                Text(s.paused ? "Paused" : "Uploading \(n == 1 ? "1 file" : "\(n) files")")
                    .font(.headline)
                    .numericTransition()
                if !s.paused && model.uploadRate > 1 {
                    Text("· \(Fmt.bytes(Int64(model.uploadRate)))/s")
                        .foregroundStyle(.secondary)
                        .monospacedDigit()
                }
                Spacer()
                Button {
                    model.togglePause()
                } label: {
                    Image(systemName: s.paused ? "play.fill" : "pause.fill")
                        .frame(width: 14, height: 14)
                }
                .glassButton(circle: true)
                .help(s.paused ? "Resume uploads" : "Pause uploads")
                .accessibilityLabel(s.paused ? "Resume uploads" : "Pause uploads")
            }
            UploadPill(height: 50, showsControls: false)
            UploadCaption()
        }
        .padding(18)
        .liquidGlassSurface(cornerRadius: 22)
    }
}

// MARK: - Drop card

/// A big glass card with a folder and an up arrow. Drop files on it, or
/// click it to choose files. Files go into `folder` ("" is the top).
/// `wide` lays it out sideways with buttons, for the Overview.
struct FolderDropCard: View {
    @EnvironmentObject var model: AppModel
    var compact = false
    var wide = false
    var folder: String = ""
    @State private var targeted = false
    @State private var hovering = false
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private var enabled: Bool { model.status.connected && model.phase == .ready }

    var body: some View {
        Group {
            if wide {
                wideLayout
            } else {
                Button {
                    pickFilesToUpload(model: model, into: folder)
                } label: {
                    tallLayout
                }
                .buttonStyle(.plain)
            }
        }
        .disabled(!enabled)
        .background(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .fill(targeted ? Surface.selection : (hovering ? Surface.hover : Surface.wash))
        )
        .overlay(
            RoundedRectangle(cornerRadius: 14, style: .continuous)
                .strokeBorder(Color.primary.opacity(targeted ? 0.45 : 0.18),
                              style: StrokeStyle(lineWidth: 1.25, dash: [6, 5]))
                .allowsHitTesting(false)
        )
        .animation(Motion.spring(reduceMotion), value: targeted)
        .animation(Motion.hover(reduceMotion), value: hovering)
        .onHover { hovering = $0 && enabled }
        .onDrop(of: [UTType.fileURL], isTargeted: $targeted) { providers in
            guard enabled else { return false }
            model.handleDrop(providers: providers, into: folder)
            return true
        }
    }

    private var tallLayout: some View {
        VStack(spacing: compact ? 8 : 12) {
            UploadFolderGlyph(size: compact ? 50 : 72, lifted: targeted || hovering)
            VStack(spacing: 2) {
                Text(targeted ? "Drop to add to Lockling" : "Drag & drop files here")
                    .font(compact ? .callout.weight(.semibold) : .headline)
                    .contentTransition(.opacity)
                Text("or click to choose")
                    .font(compact ? .caption : .callout)
                    .foregroundStyle(.secondary)
            }
        }
        .frame(maxWidth: .infinity)
        .padding(.vertical, compact ? 14 : 22)
        .padding(.horizontal, 12)
        .contentShape(RoundedRectangle(cornerRadius: 14, style: .continuous))
        .help("Add files to Lockling. They're encrypted on this Mac first.")
    }

    private var wideLayout: some View {
        HStack(spacing: 22) {
            UploadFolderGlyph(size: 64, lifted: targeted || hovering)
                .padding(.leading, 4)
            VStack(alignment: .leading, spacing: 6) {
                Text(targeted ? "Drop to add to Lockling" : "Drop files to upload")
                    .font(.title3.weight(.semibold))
                    .contentTransition(.opacity)
                Text("They're encrypted on this Mac before anything leaves it.")
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                // Buttons keep their size: side by side if they fit, else
                // one under the other. Never squeezed.
                ViewThatFits(in: .horizontal) {
                    HStack(spacing: 8) { dropButtons }
                    VStack(alignment: .leading, spacing: 8) { dropButtons }
                }
                .padding(.top, 6)
            }
            .layoutPriority(1)
            Spacer(minLength: 0)
        }
        .padding(20)
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

extension FolderDropCard {
    @ViewBuilder
    fileprivate var dropButtons: some View {
        Button {
            pickFilesToUpload(model: model, into: folder)
        } label: {
            Label("Choose Files…", systemImage: "arrow.up")
        }
        .glassButton(prominent: true)
        .fixedSize()
        if model.finder.state == .on {
            Button("Open in Finder") { model.openDrive() }
                .glassButton()
                .fixedSize()
        }
    }
}

/// A plain grey folder with an up arrow on it.
struct UploadFolderGlyph: View {
    var size: CGFloat
    var lifted = false

    var body: some View {
        Image(systemName: "folder.fill")
            .font(.system(size: size * 0.82))
            .foregroundStyle(Surface.folder)
            .overlay(alignment: .center) {
                Image(systemName: "arrow.up")
                    .font(.system(size: size * 0.26, weight: .semibold))
                    .foregroundStyle(Surface.card)
                    .offset(y: size * 0.06 + (lifted ? -2 : 0))
            }
            .frame(width: size * 1.1, height: size)
            .accessibilityHidden(true)
    }
}
