import SwiftUI

/// A recovery key that is being made. It lives in the model, so nothing that
/// happens to the window can lose a key the person hasn't saved.
struct NewRecoveryKey: Equatable {
    var key: String?
    var busy = false
    var error: String?
    var warning: String?
    var inUse = false
}

/// Makes a new recovery key in one window that stays until it is done. The
/// old key works until the new one has been saved and put to use here.
struct NewRecoveryKeySheet: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        let s = model.newKey ?? NewRecoveryKey()
        VStack(alignment: .leading, spacing: 14) {
            if s.inUse {
                Image(systemName: "checkmark.circle.fill").font(.system(size: 30)).foregroundStyle(.green)
                Text("Your new recovery key is in use").font(.system(size: 20, weight: .semibold))
                Text(s.warning ?? "The old one no longer works, so you can throw it away. Your password and your files stay the same.")
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                HStack {
                    Spacer()
                    Button("Done") { model.newKey = nil }
                        .glassButton(prominent: true)
                        .keyboardShortcut(.defaultAction)
                }
            } else if let key = s.key {
                RecoveryKeyView(key: key, title: "Save your new recovery key",
                                subtitle: "Your old key still works. It is replaced only when you press Use This Key. macOS may then ask for your Mac's login password.",
                                doneTitle: "Use This Key", busy: s.busy, error: s.error,
                                onCancel: { model.newKey = nil }) {
                    Task { await model.useNewRecoveryKey() }
                }
            } else {
                ProgressView().controlSize(.small)
                if let error = s.error { ErrorLine(text: error) }
                HStack {
                    Spacer()
                    Button("Cancel") { model.newKey = nil }.glassButton()
                }
            }
        }
        .padding(24)
        .frame(width: 520)
        .background(Surface.card)
        .tint(Palette.accent)
        .interactiveDismissDisabled()
    }
}
