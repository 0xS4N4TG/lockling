import SwiftUI

/// What was uploaded in the last five minutes, in slots of five seconds.
struct UploadHistory: Equatable {
    static let slots = 60
    static let slotSeconds = 5.0

    struct Slot: Equatable {
        var bytes: Int64 = 0
        var files = 0
    }

    private(set) var list = [Slot](repeating: Slot(), count: slots)
    private var current = 0

    var bytes: Int64 { list.reduce(0) { $0 + $1.bytes } }
    var files: Int { list.reduce(0) { $0 + $1.files } }

    mutating func add(bytes: Int64, files: Int, at now: Date) {
        let slot = Int(now.timeIntervalSinceReferenceDate / Self.slotSeconds)
        if current == 0 { current = slot }
        let gone = min(max(slot - current, 0), Self.slots)
        if gone > 0 {
            list.removeFirst(gone)
            list.append(contentsOf: [Slot](repeating: Slot(), count: gone))
            current = slot
        }
        list[Self.slots - 1].bytes += max(0, bytes)
        list[Self.slots - 1].files += max(0, files)
    }
}

/// The last five minutes of uploads: data sent goes up, finished files go
/// down. Unlike a bar it shows whether uploads move, and how fast.
struct UploadGraph: View {
    var history: UploadHistory
    var paused = false
    var height: CGFloat = 92
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    private static let up = Color.adaptive(light: 0xA94FE0, dark: 0xD183FF)
    private static let down = Color.adaptive(light: 0x2F7DF0, dark: 0x4C97FF)

    var body: some View {
        let most = max(history.list.map(\.bytes).max() ?? 0, 1)
        let mostFiles = max(history.list.map(\.files).max() ?? 0, 1)
        VStack(spacing: 5) {
            GeometryReader { geo in
                let step = geo.size.width / CGFloat(UploadHistory.slots)
                let width = max(1.5, step * 0.66)
                let above = (geo.size.height - 2) * 0.66
                let below = (geo.size.height - 2) * 0.34
                HStack(spacing: 0) {
                    ForEach(0..<UploadHistory.slots, id: \.self) { i in
                        let slot = history.list[i]
                        VStack(spacing: 2) {
                            ZStack(alignment: .bottom) {
                                RoundedRectangle(cornerRadius: width / 2).fill(Color.primary.opacity(0.05))
                                RoundedRectangle(cornerRadius: width / 2).fill(Self.up)
                                    .frame(height: max(3, above * CGFloat(slot.bytes) / CGFloat(most)))
                            }
                            .frame(height: above)
                            ZStack(alignment: .top) {
                                RoundedRectangle(cornerRadius: width / 2).fill(Color.primary.opacity(0.05))
                                RoundedRectangle(cornerRadius: width / 2).fill(Self.down)
                                    .frame(height: max(3, below * CGFloat(slot.files) / CGFloat(mostFiles)))
                            }
                            .frame(height: below)
                        }
                        .frame(width: width)
                        .frame(width: step)
                    }
                }
                .opacity(paused ? 0.4 : 1)
                .animation(reduceMotion ? nil : .easeOut(duration: 0.35), value: history)
            }
            .frame(height: height)
            .overlay(alignment: .topLeading) { tag(Fmt.bytes(history.bytes), Self.up) }
            .overlay(alignment: .bottomLeading) { tag(history.files == 1 ? "1 file" : "\(history.files) files", Self.down) }
            HStack {
                Text("5 minutes ago")
                Spacer()
                Text(paused ? "paused" : "now")
            }
            .font(.system(size: 10, weight: .medium))
            .foregroundStyle(.tertiary)
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("In the last five minutes, \(Fmt.bytes(history.bytes)) and \(history.files) files uploaded")
    }

    private func tag(_ text: String, _ color: Color) -> some View {
        Text(text)
            .font(.system(size: 11, weight: .semibold))
            .monospacedDigit()
            .foregroundStyle(.primary)
            .padding(.horizontal, 7)
            .padding(.vertical, 2.5)
            .background(RoundedRectangle(cornerRadius: 5, style: .continuous).fill(color.opacity(0.28)))
            .background(RoundedRectangle(cornerRadius: 5, style: .continuous).fill(Surface.card.opacity(0.75)))
            .padding(4)
    }
}
