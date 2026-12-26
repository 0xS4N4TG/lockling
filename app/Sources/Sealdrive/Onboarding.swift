import AppKit
import SwiftUI
import UniformTypeIdentifiers

struct OnboardingView: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        VStack(spacing: 0) {
            Spacer(minLength: 24)
            content
                .frame(maxWidth: 460)
                .padding(28)
                .cleanCard(radius: 14)
                .padding(.horizontal, 28)
            Spacer(minLength: 20)
            if let a = model.account, showsAccount {
                HStack(spacing: 6) {
                    Text("Signed in as \(a.bucket == nil ? (a.email.isEmpty ? a.name : a.email) : a.name)").foregroundStyle(.secondary)
                    Button("Use another account") { Task { await model.signOut() } }
                        .buttonStyle(TextLinkStyle())
                }
                .font(.system(size: 11.5))
                .padding(.bottom, 16)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(Surface.window.ignoresSafeArea())
    }

    private var signingInHint: String {
        switch model.storageProvider {
        case .cloudflare:
            return "Turn on Account API Tokens Write on the Cloudflare consent screen. Lockling uses it to create a temporary credential for the R2 bucket you choose."
        case .dropbox:
            return "Dropbox asks you to let Lockling use its own folder in your Dropbox (Apps/Lockling). Lockling can't see your other files."
        default:
            return "Google asks you to let Lockling use its own folder in your Drive. Lockling can't see your other files."
        }
    }

    private var showsAccount: Bool {
        switch model.phase {
        case .createPassword, .unlock, .recover: return true
        default: return false
        }
    }

    @ViewBuilder
    private var content: some View {
        switch model.phase {
        case .starting, .checking:
            VStack(spacing: 14) {
                AppLogo(size: 72)
                ProgressView()
                Text(model.phase == .starting ? "Starting Lockling…" : "Looking for your drive…").foregroundStyle(.secondary)
            }
        case .failed(let message):
            VStack(spacing: 14) {
                AppLogo(size: 72)
                Text("Lockling couldn't start").font(.system(size: 18, weight: .semibold))
                Text(message).multilineTextAlignment(.center).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                Button("Try Again") { Task { await model.resume() } }.glassButton(prominent: true)
                if model.storageProvider != .google {
                    Button("Sign Out") { Task { await model.signOut() } }
                }
            }
        case .signedOut:
            WelcomeStep()
        case .signingIn:
            VStack(spacing: 14) {
                AppLogo(size: 72)
                Text("Finish signing in in your browser").font(.system(size: 18, weight: .semibold))
                Text(signingInHint)
                    .multilineTextAlignment(.center).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                ProgressView().padding(.top, 4)
                Button("Cancel") { model.cancelSignIn() }
            }
        case .pickCloudflareBucket(let accounts):
            CloudflareBucketStep(accounts: accounts)
        case .connectBackblaze:
            BackblazeStep()
        case .createPassword:
            CreatePasswordStep()
        case .showRecoveryKey(let key):
            RecoveryKeyView(key: key, title: "Save your recovery key",
                            subtitle: "It's the only way back into your files if you forget your password. Lockling can't reset it for you.") {
                Task { await model.finishRecoveryKey() }
            }
        case .unlock:
            UnlockStep()
        case .recover:
            RecoverStep()
        case .turnOnFinder:
            TurnOnFinderStep()
        case .ready:
            EmptyView()
        }
    }
}

/// Onboarding step 4 (PRD 4): macOS asks the person to allow Sealdrive's
/// Finder location once, in System Settings. The status below updates
/// live, and the next step opens by itself when it turns on.
private struct TurnOnFinderStep: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        VStack(spacing: 16) {
            AppLogo(size: 72)
            Text("Turn on Lockling in Finder").font(.system(size: 20, weight: .semibold))
            Text("macOS asks you to allow Lockling once. Open System Settings, find Lockling under File Providers, and switch it on.")
                .multilineTextAlignment(.center).foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            Text("Your drive then shows under Locations in Finder's sidebar. Files take no space until you open them.")
                .font(.system(size: 12)).multilineTextAlignment(.center).foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            Button("Open System Settings") { model.finder.openSystemSettings() }
                .glassButton(prominent: true).controlSize(.large)
            FinderStatusLine()
            ErrorLine(text: model.message)
        }
    }
}

/// One line on whether Sealdrive is on in Finder, shared by onboarding,
/// the Drive tab and Settings.
struct FinderStatusLine: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        HStack(spacing: 6) {
            switch model.finder.state {
            case .on:
                Image(systemName: "checkmark.circle").foregroundStyle(.primary)
                Text("On in Finder")
            case .off:
                ProgressView().controlSize(.small)
                Text("Waiting for you to turn it on…")
            case .none:
                Image(systemName: "circle.dashed").foregroundStyle(.secondary)
                Text("Not in Finder")
            case .failed(let m):
                Image(systemName: "exclamationmark.triangle.fill").foregroundStyle(Theme.danger)
                Text(m).fixedSize(horizontal: false, vertical: true)
            }
        }
        .font(.system(size: 12))
        .foregroundStyle(.secondary)
    }
}

/// The top of a provider's connect step: the app icon with the provider's
/// mark on a small tile at its corner, a title and one line of help.
struct ProviderHeader: View {
    let mark: BrandMark
    let title: String
    let subtitle: String

    var body: some View {
        VStack(spacing: 12) {
            AppLogo(size: 64)
                .overlay(alignment: .bottomTrailing) {
                    BrandMarkView(mark: mark)
                        .frame(width: 16, height: 16)
                        .padding(5)
                        .background(RoundedRectangle(cornerRadius: 8, style: .continuous).fill(Surface.raised))
                        .overlay(RoundedRectangle(cornerRadius: 8, style: .continuous).strokeBorder(Surface.line, lineWidth: 1))
                        .shadow(color: .black.opacity(0.12), radius: 4, y: 2)
                        .offset(x: 8, y: 6)
                }
                .padding(.bottom, 4)
            Text(title).font(.system(size: 18, weight: .semibold))
            Text(subtitle)
                .font(.system(size: 12.5)).multilineTextAlignment(.center).foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
        }
    }
}

/// A grouped form: rows on a soft inset panel, split by hairlines, labels on
/// the left and controls lined up on the right (like System Settings).
struct FormGroup<Content: View>: View {
    @ViewBuilder var content: () -> Content

    var body: some View {
        VStack(spacing: 0) { content() }
            .background(RoundedRectangle(cornerRadius: 12, style: .continuous).fill(Surface.wash))
            .overlay(RoundedRectangle(cornerRadius: 12, style: .continuous).strokeBorder(Surface.line, lineWidth: 1))
    }
}

struct FormRow<Control: View>: View {
    let label: String
    @ViewBuilder var control: () -> Control

    var body: some View {
        HStack(spacing: 12) {
            Text(label).font(.system(size: 13)).foregroundStyle(.secondary)
                .fixedSize()
            Spacer(minLength: 8)
            control()
        }
        .frame(minHeight: 28)
        .padding(.horizontal, 14)
        .padding(.vertical, 8)
    }
}

/// A menu picker that sits at the right of a FormRow and truncates long names.
private struct RowPicker: View {
    @Binding var selection: String
    let options: [(id: String, name: String)]
    var placeholder: String?

    var body: some View {
        Picker("", selection: $selection) {
            if let placeholder { Text(placeholder).tag("") }
            ForEach(options, id: \.id) { Text($0.name).tag($0.id) }
        }
        .labelsHidden()
        .pickerStyle(.menu)
        .fixedSize(horizontal: true, vertical: false)
        .frame(maxWidth: 250, alignment: .trailing)
    }
}

/// A borderless text field for a FormRow, right-aligned like a value.
private struct RowField: View {
    let placeholder: String
    @Binding var text: String
    var secure = false

    var body: some View {
        Group {
            if secure { SecureField(placeholder, text: $text) } else { TextField(placeholder, text: $text) }
        }
        .textFieldStyle(.plain)
        .multilineTextAlignment(.trailing)
        .font(.system(size: 13, design: .monospaced))
        .autocorrectionDisabled()
        .noFocusRing()
        .frame(maxWidth: 250)
    }
}

/// The bottom of a connect step: the main button, a spinner while working,
/// and Cancel as a quiet link.
private struct StepActions: View {
    let title: String
    let enabled: Bool
    let working: Bool
    let action: () -> Void
    let cancel: () -> Void

    var body: some View {
        VStack(spacing: 10) {
            Button(action: action) {
                HStack(spacing: 8) {
                    if working { ProgressView().controlSize(.small) }
                    Text(title)
                }
                .frame(maxWidth: 260)
            }
            .glassButton(prominent: true).controlSize(.large)
            .disabled(!enabled || working)
            Button("Cancel", action: cancel)
                .buttonStyle(.plain)
                .font(.system(size: 13))
                .foregroundStyle(.secondary)
                .disabled(working)
        }
        .padding(.top, 4)
    }
}

/// Backblaze B2 has no sign-in page. The person makes an application key in
/// Backblaze, pastes both halves here, and picks the bucket. The key goes to
/// the engine, which checks it with Backblaze and keeps it in the Keychain.
private struct BackblazeStep: View {
    @EnvironmentObject var model: AppModel
    @State private var keyID = ""
    @State private var key = ""
    @State private var bucket = ""
    /// Set once the key has been checked.
    @State private var check: BackblazeCheck?
    @State private var checkedKeyID = ""
    @State private var checkedKey = ""

    private var keyChanged: Bool { check != nil && (keyID != checkedKeyID || key != checkedKey) }
    private var canCheck: Bool { !keyID.trimmingCharacters(in: .whitespaces).isEmpty && !key.trimmingCharacters(in: .whitespaces).isEmpty }
    private var checked: BackblazeCheck? { keyChanged ? nil : check }

    var body: some View {
        VStack(spacing: 16) {
            ProviderHeader(mark: .backblaze, title: "Connect Backblaze B2",
                           subtitle: "Make an application key in Backblaze for one private bucket, with Read and Write access, and paste it here.")
            FormGroup {
                FormRow(label: "Key ID") { RowField(placeholder: "005a1b2c…", text: $keyID) }
                Hairline()
                FormRow(label: "Application key") { RowField(placeholder: "Paste the key", text: $key, secure: true) }
                if let checked {
                    Hairline()
                    FormRow(label: "Bucket") {
                        if checked.buckets.count > 1 || (checked.buckets.count == 1 && !checked.restricted) {
                            RowPicker(selection: $bucket, options: checked.buckets.map { ($0, $0) },
                                      placeholder: checked.buckets.count > 1 ? "Choose a bucket" : nil)
                        } else if checked.buckets.isEmpty {
                            RowField(placeholder: "Bucket name", text: $bucket)
                        } else {
                            Text(checked.buckets[0]).font(.system(size: 13))
                        }
                    }
                }
            }
            .disabled(model.working)
            if let checked, !checked.restricted {
                Text("This key can reach every bucket in your account. A key limited to one bucket is safer.")
                    .font(.system(size: 11.5)).foregroundStyle(.secondary).multilineTextAlignment(.center)
                    .fixedSize(horizontal: false, vertical: true)
            }
            Button("How to make a key") {
                if let url = URL(string: "https://www.backblaze.com/docs/cloud-storage-create-and-manage-app-keys") { NSWorkspace.shared.open(url) }
            }
            .buttonStyle(TextLinkStyle())
            .font(.system(size: 12))
            ErrorLine(text: model.message)
            if let checked {
                StepActions(title: "Connect Bucket",
                            enabled: !bucket.trimmingCharacters(in: .whitespaces).isEmpty,
                            working: model.working,
                            action: { Task { await model.connectBackblaze(keyID: keyID, key: key, bucket: bucket) } },
                            cancel: { model.cancelBackblaze() })
                    .onAppear { if checked.buckets.count == 1 { bucket = checked.buckets[0] } }
            } else {
                StepActions(title: "Check Key", enabled: canCheck, working: model.working,
                            action: {
                                Task {
                                    let id = keyID, k = key
                                    if let result = await model.checkBackblazeKey(keyID: id, key: k) {
                                        checkedKeyID = id
                                        checkedKey = k
                                        bucket = result.buckets.count == 1 ? result.buckets[0] : ""
                                        check = result
                                        if result.buckets.isEmpty { model.message = nil }
                                    }
                                }
                            },
                            cancel: { model.cancelBackblaze() })
            }
            Text("Lockling keeps the key in your Mac's keychain.")
                .font(.system(size: 11)).foregroundStyle(.secondary)
        }
    }
}

private struct CloudflareBucketStep: View {
    @EnvironmentObject var model: AppModel
    let accounts: [CloudflareAccount]
    @State private var accountID = ""
    @State private var bucket = ""
    @State private var buckets: [String] = []
    @State private var loading = false

    var body: some View {
        VStack(spacing: 16) {
            ProviderHeader(mark: .cloudflare, title: "Choose an R2 bucket",
                           subtitle: "Pick a private bucket. Lockling keeps its encrypted files in a Sealdrive folder inside it.")
            FormGroup {
                FormRow(label: "Account") {
                    if accounts.count > 1 {
                        RowPicker(selection: $accountID, options: accounts.map { ($0.id, $0.name) })
                    } else {
                        Text(accounts.first?.name ?? "").font(.system(size: 13))
                            .lineLimit(1).truncationMode(.middle)
                    }
                }
                Hairline()
                FormRow(label: "Bucket") {
                    if loading {
                        ProgressView().controlSize(.small)
                    } else if buckets.isEmpty {
                        Text("None found").font(.system(size: 13)).foregroundStyle(.secondary)
                    } else {
                        RowPicker(selection: $bucket, options: buckets.map { ($0, $0) },
                                  placeholder: buckets.count > 1 ? "Choose a bucket" : nil)
                    }
                }
            }
            .disabled(model.working)
            ErrorLine(text: model.message)
            StepActions(title: "Connect Bucket",
                        enabled: !loading && !bucket.isEmpty,
                        working: model.working,
                        action: {
                            guard let account = accounts.first(where: { $0.id == accountID }) else { return }
                            Task { await model.connectCloudflare(account, bucket: bucket) }
                        },
                        cancel: { model.cancelSignIn() })
        }
        .onAppear { accountID = accounts.first?.id ?? "" }
        .task(id: accountID) {
            guard let account = accounts.first(where: { $0.id == accountID }) else { return }
            loading = true
            bucket = ""
            buckets = []
            model.message = nil
            do {
                let names = try await model.cloudflareBuckets(account)
                guard !Task.isCancelled else { return }
                buckets = names
                bucket = names.count == 1 ? names[0] : ""
                if names.isEmpty {
                    model.message = "No R2 buckets found. Create a private bucket in Cloudflare, then reconnect."
                }
            } catch {
                guard !Task.isCancelled else { return }
                model.message = error.localizedDescription
            }
            loading = false
        }
    }
}

private struct WelcomeStep: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        VStack(spacing: 16) {
            AppLogo(size: 88)
            Text("Lockling").font(.system(size: 28, weight: .bold))
            Text("An encrypted drive in Finder, stored in your own cloud account. Files are locked on this Mac before they upload, so only you can open them.")
                .multilineTextAlignment(.center).foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)
            VStack(alignment: .leading, spacing: 8) {
                feature("lock.fill", "Encrypted on your Mac, names included")
                feature("externaldrive.fill", "Shows up in Finder, takes zero bytes until you open a file")
                feature("play.circle.fill", "Big files stream, no waiting for the whole download")
                feature("laptopcomputer.and.iphone", "Open it on your other Macs with your password")
            }
            .padding(.vertical, 6)
            Button {
                model.signIn()
            } label: {
                HStack(spacing: 10) {
                    GoogleMark().frame(width: 18, height: 18)
                    Text("Sign in with Google")
                }
                .frame(maxWidth: 260)
            }
            .glassButton(prominent: true).controlSize(.large)
            // Only builds with a Dropbox app key (config/dropbox.env) offer Dropbox.
            if !AppConfig.dropboxAppKey.isEmpty {
                Button {
                    model.signIn(.dropbox)
                } label: {
                    HStack(spacing: 10) {
                        BrandMarkView(mark: .dropbox).frame(width: 18, height: 18)
                        Text("Connect Dropbox")
                    }
                    .frame(maxWidth: 260)
                }
                .glassButton().controlSize(.large)
            }
            // Backblaze B2 needs no build setup: the person pastes their own key.
            Button {
                model.startBackblaze()
            } label: {
                HStack(spacing: 10) {
                    BrandMarkView(mark: .backblaze).frame(width: 18, height: 18)
                    Text("Connect Backblaze B2")
                }
                .frame(maxWidth: 260)
            }
            .glassButton().controlSize(.large)
            // Only builds with a Cloudflare OAuth client (config/cloudflare.env) offer R2.
            if !AppConfig.cloudflareClientID.isEmpty && !AppConfig.cloudflareScopes.isEmpty {
                Button {
                    model.signIn(.cloudflare)
                } label: {
                    HStack(spacing: 10) {
                        BrandMarkView(mark: .cloudflare).frame(width: 18, height: 18)
                        Text("Connect Cloudflare R2")
                    }
                    .frame(maxWidth: 260)
                }
                .glassButton().controlSize(.large)
            }
            ErrorLine(text: model.message)
            Text("Free and open source under the GPL-3.0 licence.").font(.system(size: 11)).foregroundStyle(.secondary)
        }
    }

    private func feature(_ icon: String, _ text: String) -> some View {
        HStack(spacing: 10) {
            Image(systemName: icon).foregroundStyle(.secondary).frame(width: 20)
            Text(text).font(.system(size: 13))
        }
    }
}

/// The engine's verdict on a password (zxcvbn, run in the engine so the
/// app and the engine always agree).
struct PasswordStrength: Decodable, Equatable {
    var score: Int
    var log10: Double
    var ok: Bool
    var warning: String?
}

struct PasswordFields: View {
    @EnvironmentObject var model: AppModel
    @Binding var password: String
    @Binding var confirm: String
    /// True once the engine says the password is hard enough to guess and
    /// both fields match.
    @Binding var ready: Bool
    @State private var strength: PasswordStrength?
    @State private var checking = false
    static let minLength = 12

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            SecureField("Password (at least \(Self.minLength) characters)", text: $password)
                .cleanField()
            SecureField("Type it again", text: $confirm)
                .cleanField()
            HStack(alignment: .top, spacing: 6) {
                strengthBar.padding(.top, 5)
                Text(hint).font(.system(size: 11)).foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
        }
        .task(id: password) { await check() }
        .onChange(of: confirm) { _ in updateReady() }
    }

    private func check() async {
        let p = password
        strength = nil
        updateReady()
        guard p.count >= Self.minLength else { return }
        checking = true
        defer { checking = false }
        try? await Task.sleep(nanoseconds: 250_000_000) // wait for typing to pause
        guard !Task.isCancelled else { return }
        let s: PasswordStrength? = try? await model.engine.post("/password/strength", ["password": p])
        guard !Task.isCancelled, p == password else { return }
        strength = s
        updateReady()
    }

    private func updateReady() {
        ready = password.count >= Self.minLength && password == confirm && (strength?.ok ?? false)
    }

    private var score: Int {
        guard password.count >= Self.minLength, let s = strength else { return 0 }
        return max(1, s.score)
    }

    private var strengthBar: some View {
        HStack(spacing: 3) {
            ForEach(0..<4) { i in
                Capsule().fill(i < score ? (strength?.ok == true ? Palette.ink : Theme.warn) : Color.secondary.opacity(0.2))
                    .frame(width: 22, height: 4)
            }
        }
    }

    private var hint: String {
        if password.isEmpty { return "A few unrelated words make a good password." }
        if password.count < Self.minLength { return "Too short." }
        guard let s = strength else { return checking ? "Checking…" : "Couldn't check this password." }
        if !s.ok { return s.warning ?? "Too easy to guess. Add another word or two." }
        if !confirm.isEmpty && confirm != password { return "The two don't match." }
        return s.score >= 4 && s.log10 >= 14 ? "Very strong." : "Strong."
    }
}

private struct CreatePasswordStep: View {
    @EnvironmentObject var model: AppModel
    @State private var password = ""
    @State private var confirm = ""
    @State private var ready = false

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            AppLogo(size: 56)
            Text("Choose a Lockling password").font(.system(size: 20, weight: .semibold))
            Text("You type it once on each new Mac to unlock your files. It locks your key before the key is stored in your cloud storage, so Google can't read it.")
                .foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            PasswordFields(password: $password, confirm: $confirm, ready: $ready)
            Callout(systemImage: "exclamationmark.shield.fill", title: "Pick one you don't use anywhere else",
                    text: "Anyone with this password and access to your cloud account could open your files. Turn on FileVault too: files you open are kept on this Mac unencrypted.")
            ErrorLine(text: model.message)
            HStack {
                Spacer()
                if model.working { ProgressView().controlSize(.small) }
                Button("Continue") { Task { await model.createVault(password: password) } }
                    .glassButton(prominent: true)
                    .keyboardShortcut(.defaultAction)
                    .disabled(model.working || !ready)
            }
        }
    }
}

/// Shows a recovery key once, in eight groups of four.
struct RecoveryKeyView: View {
    var key: String
    var title: String
    var subtitle: String
    var doneTitle = "Continue"
    var busy = false
    var error: String?
    var onCancel: (() -> Void)?
    var onDone: () -> Void
    @State private var saved = false
    @State private var copied = false

    private var groups: [String] { key.split(separator: "-").map(String.init) }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Image(systemName: "key.fill").font(.system(size: 30)).foregroundStyle(.secondary)
            Text(title).font(.system(size: 20, weight: .semibold))
            Text(subtitle).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            LazyVGrid(columns: Array(repeating: GridItem(.flexible(), spacing: 8), count: 4), spacing: 8) {
                ForEach(Array(groups.enumerated()), id: \.offset) { _, g in
                    Text(g)
                        .font(.system(size: 16, weight: .bold, design: .monospaced))
                        .foregroundStyle(.primary)
                        .frame(maxWidth: .infinity)
                        .padding(.vertical, 9)
                        .background(RoundedRectangle(cornerRadius: 9, style: .continuous).fill(Surface.wash))
                        .overlay(RoundedRectangle(cornerRadius: 9, style: .continuous).strokeBorder(Surface.line, lineWidth: 1))
                }
            }
            .textSelection(.enabled)
            HStack {
                Button(copied ? "Copied" : "Copy") {
                    copySecret(key)
                    copied = true
                }
                Button("Save as Text File…") { saveToFile() }
                Button("Print…") { printKey() }
            }
            Callout(systemImage: "exclamationmark.triangle.fill", title: "Keep it somewhere safe, not only on this Mac",
                    text: "A password manager or paper in a safe place both work. If you lose your password and this key, nobody can open your files.")
            HStack(spacing: 8) {
                CheckBox(checked: saved) { saved.toggle() }
                Text("I've saved my recovery key")
            }
            .contentShape(Rectangle())
            .onTapGesture { saved.toggle() }
            if let error { ErrorLine(text: error) }
            HStack {
                Spacer()
                if busy { ProgressView().controlSize(.small) }
                if let onCancel {
                    Button("Cancel", action: onCancel).glassButton().disabled(busy)
                }
                Button(doneTitle, action: onDone)
                    .glassButton(prominent: true)
                    .keyboardShortcut(.defaultAction)
                    .disabled(!saved || busy)
            }
        }
    }

    private var keyText: String {
        "Lockling recovery key\n\n\(key)\n\nKeep this somewhere safe. With access to your cloud storage it opens your encrypted files.\n"
    }

    private func saveToFile() {
        let panel = NSSavePanel()
        panel.nameFieldStringValue = "Lockling Recovery Key.txt"
        panel.allowedContentTypes = [.plainText]
        if panel.runModal() == .OK, let url = panel.url {
            do {
                try keyText.write(to: url, atomically: true, encoding: .utf8)
            } catch {
                NSAlert(error: error).runModal() // it must not look saved
            }
        }
    }

    private func printKey() {
        let view = NSTextView(frame: NSRect(x: 0, y: 0, width: 480, height: 200))
        view.string = keyText
        view.font = NSFont.monospacedSystemFont(ofSize: 14, weight: .regular)
        NSPrintOperation(view: view).run()
    }
}

private struct UnlockStep: View {
    @EnvironmentObject var model: AppModel
    @State private var password = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            AppLogo(size: 56)
            Text("Unlock Lockling").font(.system(size: 20, weight: .semibold))
            Text("This storage location already has a Lockling. Type its password to open your files on this Mac.")
                .foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            SecureField("Lockling password", text: $password)
                .cleanField()
                .onSubmit { unlock() }
            ErrorLine(text: model.message)
            HStack {
                Button("Forgot password?") { model.message = nil; model.phase = .recover }.buttonStyle(TextLinkStyle())
                Spacer()
                if model.working { ProgressView().controlSize(.small) }
                Button("Unlock") { unlock() }
                    .glassButton(prominent: true)
                    .keyboardShortcut(.defaultAction)
                    .disabled(model.working || password.isEmpty)
            }
        }
    }

    private func unlock() {
        guard !password.isEmpty, !model.working else { return }
        Task { await model.unlock(password: password) }
    }
}

private struct RecoverStep: View {
    @EnvironmentObject var model: AppModel
    @State private var key = ""
    @State private var password = ""
    @State private var confirm = ""
    @State private var ready = false

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Image(systemName: "key.fill").font(.system(size: 30)).foregroundStyle(.secondary)
            Text("Use your recovery key").font(.system(size: 20, weight: .semibold))
            Text("Type the 32-character key you saved when you set up Lockling. Case and dashes don't matter. Then choose a new password.")
                .foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            TextField("XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX-XXXX", text: $key)
                .cleanField()
                .font(.system(size: 14, design: .monospaced))
            PasswordFields(password: $password, confirm: $confirm, ready: $ready)
            ErrorLine(text: model.message)
            HStack {
                Button("Back") { model.message = nil; model.phase = .unlock }.buttonStyle(TextLinkStyle())
                Spacer()
                if model.working { ProgressView().controlSize(.small) }
                Button("Unlock") { Task { await model.recover(recoveryKey: key, newPassword: password) } }
                    .glassButton(prominent: true)
                    .keyboardShortcut(.defaultAction)
                    .disabled(model.working || key.count < 32 || !ready)
            }
        }
    }
}

/// A text button in the label colour with an underline, instead of the
/// system's blue link style.
struct TextLinkStyle: ButtonStyle {
    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .underline()
            .foregroundStyle(.primary)
            .opacity(configuration.isPressed ? 0.6 : 0.85)
            .contentShape(Rectangle())
    }
}

/// Copies a secret so clipboard managers and Universal Clipboard are told to
/// skip it, and clears it again after a minute if it's still there.
func copySecret(_ text: String) {
    let pb = NSPasteboard.general
    pb.clearContents()
    let item = NSPasteboardItem()
    item.setString(text, forType: .string)
    item.setString("", forType: NSPasteboard.PasteboardType("org.nspasteboard.ConcealedType"))
    item.setString("", forType: NSPasteboard.PasteboardType("org.nspasteboard.TransientType"))
    pb.writeObjects([item])
    let count = pb.changeCount
    DispatchQueue.main.asyncAfter(deadline: .now() + 60) {
        if NSPasteboard.general.changeCount == count { NSPasteboard.general.clearContents() }
    }
}
