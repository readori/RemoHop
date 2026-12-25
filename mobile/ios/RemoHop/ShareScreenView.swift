import ReplayKit
import SwiftUI
import UIKit
import UniformTypeIdentifiers

/// Settings → Share this screen: view-only screen sharing through the
/// broadcast extension. Only the essentials are on the page (status, the
/// start button, ID and password with Copy, Password settings, requests,
/// viewers, and until it is dismissed a short privacy reminder card); every
/// other explanation, the scam warning included, is behind the ⓘ.
/// Each request keeps a short scam reminder of its own.
///
/// The password is a random temporary one, kept for the next share unless
/// "Keep the same password next time" is off; New password replaces it at any
/// time while sharing (after a confirmation). Or it is the owner's own
/// (Password settings): that one is shown as dots until the eye is tapped,
/// and hidden again when the app leaves the foreground.
@MainActor
struct ShareScreenView: View {
    @StateObject private var b = BroadcastModel()
    @State private var copied: String?
    @State private var confirmStop = false
    @State private var confirmNewPassword = false
    @State private var passwordSettings = false
    @State private var revealed = false
    @State private var reminderDismissed = !PrivacyReminder.shouldShow()
    @State private var notifyHintDismissed = !ShareNotifyHint.shouldShow()
    @State private var hintsOn = true
    @Environment(\.scenePhase) private var scenePhase

    private func loadHints() {
        let device = AppInfo.modelIdentifier()
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev"
        Task.detached {
            try? Core.initialize(deviceName: device, appVersion: version)
            let on = Core.shareHints
            await MainActor.run { hintsOn = on }
        }
    }

    private func setHints(_ on: Bool) {
        hintsOn = on
        let device = AppInfo.modelIdentifier()
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev"
        Task.detached {
            try? Core.initialize(deviceName: device, appVersion: version)
            try? Core.setShareHints(on)
            let now = Core.shareHints
            await MainActor.run { hintsOn = now }
        }
    }

    var body: some View {
        let s = b.state
        let live = b.live
        Form {
            Section {
                LabeledContent(L("Status")) {
                    Text(statusText(s, live: live)).foregroundStyle(live ? .green : .secondary)
                }
                if b.available && b.notificationsAllowed && !notifyHintDismissed { notifyHint }
                if !live {
                    if b.available && !reminderDismissed { privacyReminder }
                    BroadcastButton(title: L("Start sharing"))
                        .disabled(!b.available)
                } else {
                    Button(role: .destructive) { confirmStop = true } label: {
                        Label(L("Stop sharing"), systemImage: "stop.circle")
                    }
                }
            } footer: {
                // The system's card stays in front after the start, and on
                // recent iOS the app cannot close it (BroadcastPicker.closeSheet).
                if !live && b.available {
                    Text(L("Once sharing starts, tap outside the system's Screen Sharing card to come back here."))
                }
            }
            if live || b.available {
                Section {
                    if live {
                        if !s.id.isEmpty { copyRow(L("ID"), s.id, mono: true) }
                        ForEach(s.id.isEmpty ? s.addresses : [], id: \.self) { a in copyRow(L("Address"), a, mono: true) }
                        if !s.password.isEmpty {
                            if s.passwordFixed { ownPasswordRow(s.password) } else { copyRow(L("Password"), s.password, mono: true) }
                        }
                        if !s.passwordFixed {
                            Button { confirmNewPassword = true } label: {
                                Label(L("New password"), systemImage: "arrow.triangle.2.circlepath")
                            }
                        }
                    }
                    Button { passwordSettings = true } label: {
                        LabeledContent(L("Password settings")) {
                            Text(b.passwordFixed ? L("My own") : L("Random"))
                        }
                        .foregroundStyle(.primary)
                    }
                    Picker(selection: Binding(get: { ReadmitChoice.index(b.readmitMinutes) },
                                              set: { b.setReadmit(ReadmitChoice.minutes[$0]) })) {
                        ForEach(ReadmitChoice.minutes.indices, id: \.self) { i in
                            Text(ReadmitChoice.label(ReadmitChoice.minutes[i])).tag(i)
                        }
                    } label: {
                        Text(L("Reconnect without asking"))
                    }
                    .pickerStyle(.navigationLink)
                    if !b.passwordFixed {
                        Toggle(L("Keep the same password next time"),
                               isOn: Binding(get: { b.keepAcross }, set: { b.setKeepAcross($0) }))
                    }
                    Toggle(L("Viewers can send hints"), isOn: Binding(get: { hintsOn }, set: { setHints($0) }))
                } footer: {
                    Text(L("A short text from a viewer shows here as a notification."))
                    if live && !s.passwordFixed {
                        Text(L("Tap New password if someone else may have seen the password."))
                    }
                }
            }
            if !b.notificationsAllowed {
                Section {
                    Label(L("Notifications are off: answer requests here."), systemImage: "bell.slash")
                        .foregroundStyle(.orange)
                    Button(L("Open Settings")) {
                        if let u = URL(string: UIApplication.openNotificationSettingsURLString) { UIApplication.shared.open(u) }
                    }
                }
            }
            if live && !s.requests.isEmpty {
                Section(L("Requests")) {
                    ForEach(s.requests) { r in RequestRow(request: r) { b.decide(r, allow: $0) } }
                }
            }
            if live && !s.viewers.isEmpty {
                Section(L("Viewers")) {
                    ForEach(s.viewers) { v in
                        HStack {
                            VStack(alignment: .leading, spacing: 2) {
                                Text(v.label.isEmpty ? L("A device") : v.label)
                                if !v.from.isEmpty { Text(v.from).font(.caption).foregroundStyle(.secondary) }
                            }
                            Spacer()
                            Button(L("Disconnect"), role: .destructive) { b.disconnect(v.id) }
                                .buttonStyle(.borderless)
                        }
                    }
                    if s.viewers.count > 1 {
                        Button(L("Disconnect all"), role: .destructive) { b.disconnect(0) }
                    }
                }
            }
        }
        .navigationTitle(L("Share this screen"))
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .primaryAction) {
                InfoButton(title: L("Share this screen"), items: Self.info)
            }
        }
        .confirmationDialog(L("Stop sharing"), isPresented: $confirmStop, titleVisibility: .hidden) {
            Button(L("Stop sharing"), role: .destructive) { b.stop() }
        }
        .confirmationDialog(L("Make a new password? Viewers already connected stay connected; anyone who only has the old password can no longer connect."),
                            isPresented: $confirmNewPassword, titleVisibility: .visible) {
            Button(L("New password"), role: .destructive) { b.newPassword() }
        }
        .sheet(isPresented: $passwordSettings) {
            SharePasswordSheet(fixedNow: b.passwordFixed) { pw, done in
                b.savePassword(pw) { failure in
                    if failure == nil { revealed = false }
                    done(failure)
                }
            }
        }
        .onAppear { b.appear(); loadHints() }
        .onDisappear { b.disappear(); revealed = false }
        .onChange(of: scenePhase) { p in if p != .active { revealed = false } }
        // Once sharing has started, close the system's broadcast sheet where
        // the app can (it presented it), so the page shows the ID, the
        // password and the requests instead of the sheet staying in front.
        .onChange(of: live) { now in if now { BroadcastPicker.closeSheet() } }
    }

    /// The ⓘ: what sharing is, how it starts and ends, what viewers see, and the scam warning.
    static var info: [InfoItem] {
        [
            InfoItem(title: L("View only"), text: L("Viewers see this screen and hear what this device plays. They cannot tap, type or open anything on this device. Your microphone is shared only if you turn it on in the Start Broadcast sheet.")),
            InfoItem(title: L("Start and stop"), text: L("Sharing starts only when you tap Start sharing and then Start Broadcast. Stop it any time from the red status bar or Control Center, or with Stop sharing here.")),
            InfoItem(title: L("Who can connect"), text: L("Someone with the ID and the password shown here. You are asked every time, in a notification and on this page; a request you do not answer is refused after a minute. A random password stays the same for the next share unless you tap New password or turn off Keep the same password next time; your own password stays until you change it.")),
            InfoItem(title: L("Coming back"), text: L("A viewer you allowed that drops out, for example because its app went to the background, comes back without asking you again: for 10 minutes, or as long as you choose in Reconnect without asking, up to always (unattended). That also holds for your next sharing, for example after the phone locked, unless Keep the same password next time is off. Disconnecting the viewer ends it; a new device is always asked.")),
            InfoItem(title: L("What viewers see"), text: L("Everything on the screen while sharing: notification banners and alerts, incoming calls with the caller's number and location, keyboard suggestions (which can show your e-mail addresses) and the Wi-Fi name in Control Center. Password fields show dots, but the number of characters can be seen. Turn on a Focus (Do Not Disturb) and close anything private first.")),
            InfoItem(title: L("When it ends"), text: L("When you stop it, when you lock the phone, when the phone restarts, or when the system ends it, for example when memory runs short. Viewers are disconnected at once and told why; after a lock, start sharing again.")),
            InfoItem(title: L("Scams"), text: L("Did someone call you saying they are from support, your bank or the police, and ask you to install this or share your screen? Do not share. That is a scam.")),
        ]
    }

    /// iOS hides every notification while the screen is shared unless
    /// Settings → Notifications → Screen Sharing allows them, and the app
    /// cannot read that switch: so say it before (and while) sharing, until
    /// dismissed. Without it requests and hints arrive silently. No Settings
    /// button: no public URL opens the Notifications list, where the switch
    /// is, and RemoHop's own page there would mislead.
    private var notifyHint: some View {
        VStack(alignment: .leading, spacing: 6) {
            Label(L("While sharing, iOS hides notifications unless you allow them, so requests and viewers' hints neither pop up nor make a sound."), systemImage: "bell.badge")
                .foregroundStyle(.orange)
            Text(L("In the Settings app, open Notifications → Screen Sharing and turn on Allow Notifications. Viewers then see all your notifications too, including codes in messages. On silent, they make no sound."))
                .font(.footnote).foregroundStyle(.secondary)
            Button(L("Don't show again")) {
                ShareNotifyHint.dismiss()
                notifyHintDismissed = true
            }
            .buttonStyle(.borderless)
        }
    }

    private var privacyReminder: some View {
        VStack(alignment: .leading, spacing: 6) {
            Label(L("Viewers can see notifications, incoming callers' numbers and keyboard suggestions. Turn on a Focus (Do Not Disturb) first."), systemImage: "exclamationmark.shield")
                .foregroundStyle(.orange)
            Text(controlCenterHint)
                .font(.footnote).foregroundStyle(.secondary)
            Button(L("Don't show again")) {
                PrivacyReminder.dismiss()
                reminderDismissed = true
            }
            .buttonStyle(.borderless)
        }
    }

    /// Control Center opens from the top-right corner, except on an iPhone
    /// with a Home button (no bottom safe area), where it opens from the
    /// bottom edge.
    private var controlCenterHint: String {
        let window = UIApplication.shared.connectedScenes
            .compactMap { ($0 as? UIWindowScene)?.keyWindow }.first
        let homeButton = UIDevice.current.userInterfaceIdiom == .phone && window?.safeAreaInsets.bottom == 0
        return homeButton
            ? L("Swipe up from the bottom edge to open Control Center, then tap Focus.")
            : L("Swipe down from the top-right corner to open Control Center, then tap Focus.")
    }

    private func statusText(_ s: BroadcastState, live: Bool) -> String {
        if !b.available { return L("Not available in this build") }
        if live { return s.phase == .ready ? L("Sharing") : L("Starting…") }
        if s.phase == .failed { return L("Stopped because of an error") }
        return L("Not sharing")
    }

    private func copyRow(_ title: String, _ value: String, mono: Bool) -> some View {
        Button {
            UIPasteboard.general.string = value
            UINotificationFeedbackGenerator().notificationOccurred(.success)
            copied = title
        } label: {
            HStack {
                Text(title).foregroundStyle(.primary)
                Spacer()
                Text(value).font(mono ? .system(.body, design: .monospaced) : .body).foregroundStyle(.primary)
                Image(systemName: copied == title ? "checkmark" : "doc.on.doc")
                    .foregroundStyle(copied == title ? Color.green : Color.accentColor)
            }
        }
        .accessibilityLabel("\(title) \(value)")
        .accessibilityHint(L("Copy"))
    }

    /// The owner's own password: dots until the eye is tapped; Copy copies
    /// the password itself, to this device only and for two minutes (unlike
    /// a temporary one, it does not change by itself). No "new password"
    /// here: only Password settings changes it.
    private func ownPasswordRow(_ value: String) -> some View {
        let title = L("My own password", context: "label")
        return HStack {
            Text(title)
            Spacer()
            if revealed {
                Text(verbatim: value).font(.system(.body, design: .monospaced)).lineLimit(1).truncationMode(.middle)
            } else {
                Text(verbatim: "••••••••").accessibilityLabel(title)
            }
            Button { revealed.toggle() } label: {
                Image(systemName: revealed ? "eye.slash" : "eye")
            }
            .buttonStyle(.borderless)
            .accessibilityLabel(revealed ? L("Hide password") : L("Show password"))
            Button {
                UIPasteboard.general.setItems([[UTType.utf8PlainText.identifier: value]],
                                              options: [.localOnly: true, .expirationDate: Date().addingTimeInterval(120)])
                UINotificationFeedbackGenerator().notificationOccurred(.success)
                copied = title
            } label: {
                Image(systemName: copied == title ? "checkmark" : "doc.on.doc")
                    .foregroundStyle(copied == title ? Color.green : Color.accentColor)
            }
            .buttonStyle(.borderless)
            .accessibilityLabel(L("Copy"))
        }
    }
}

/// Whether the "allow notifications while sharing" card is still shown;
/// "Don't show again" stores true.
enum ShareNotifyHint {
    static let key = "remohop.share.notifyHintDismissed"
    static func shouldShow(defaults: UserDefaults = .standard) -> Bool { !defaults.bool(forKey: key) }
    static func dismiss(defaults: UserDefaults = .standard) { defaults.set(true, forKey: key) }
}

/// Whether the "turn on Do Not Disturb" card is still shown; "Don't show
/// again" stores true.
enum PrivacyReminder {
    static let key = "remohop.share.privacyReminderDismissed"
    static func shouldShow(defaults: UserDefaults = .standard) -> Bool { !defaults.bool(forKey: key) }
    static func dismiss(defaults: UserDefaults = .standard) { defaults.set(true, forKey: key) }
}

/// The owner's own password, by the core's rule (hostd.CheckOwnPassword,
/// behind SetHostFixedPassword), so that the sheet says what is wrong
/// before saving; the core checks again when it saves.
enum OwnPassword {
    enum Problem: Equatable {
        /// The two entries differ.
        case mismatch
        /// Too short, too long, or fewer than two kinds of characters.
        case weak
    }

    enum Outcome: Equatable {
        /// Save this (trimmed, otherwise as typed).
        case save(String)
        /// Both entries empty while an own password is set: keep it.
        case unchanged
        case problem(Problem)
    }

    /// Without spaces and dashes, as the core compares passwords
    /// (auth.NormalizePassword).
    static func normalized(_ s: String) -> String {
        var out = String.UnicodeScalarView()
        for u in s.unicodeScalars where u != "-" && !u.properties.isWhitespace { out.append(u) }
        return String(out)
    }

    /// Normalized: at least 8 and at most 256 bytes of UTF-8 (the core
    /// counts bytes), with at least two of: letters, digits, other
    /// characters.
    static func isStrong(_ password: String) -> Bool {
        let n = normalized(password)
        guard n.utf8.count >= 8, n.utf8.count <= 256 else { return false }
        var letters = false, digits = false, other = false
        for u in n.unicodeScalars {
            switch u.properties.generalCategory {
            case .uppercaseLetter, .lowercaseLetter, .titlecaseLetter, .modifierLetter, .otherLetter: letters = true
            case .decimalNumber: digits = true
            default: other = true
            }
        }
        return [letters, digits, other].filter { $0 }.count >= 2
    }

    /// What Save does with the two entries of "My own password".
    static func check(_ first: String, _ second: String, alreadyFixed: Bool) -> Outcome {
        if normalized(first).isEmpty && normalized(second).isEmpty {
            return alreadyFixed ? .unchanged : .problem(.weak)
        }
        if first != second { return .problem(.mismatch) }
        if !isStrong(first) { return .problem(.weak) }
        return .save(first.trimmingCharacters(in: .whitespacesAndNewlines))
    }
}

/// Password settings: a new random password at every start, or the
/// owner's own (typed twice, with an eye to show what was typed). The core
/// saves it in the configuration directory shared with the broadcast
/// extension: used from the next start, and at once while sharing.
/// Explanations are behind the ⓘ.
@MainActor
struct SharePasswordSheet: View {
    enum Mode { case temporary, fixed }
    enum Field { case first, second }

    let fixedNow: Bool
    /// Saves ("" = temporary); the callback gets nil, or the text to show.
    let save: @MainActor (String, @escaping @MainActor (String?) -> Void) -> Void
    @Environment(\.dismiss) private var dismiss
    @State private var mode: Mode
    @State private var first = ""
    @State private var second = ""
    @State private var shown = false
    @State private var error = ""
    @State private var saving = false
    @FocusState private var focus: Field?

    init(fixedNow: Bool, save: @escaping @MainActor (String, @escaping @MainActor (String?) -> Void) -> Void) {
        self.fixedNow = fixedNow
        self.save = save
        _mode = State(initialValue: fixedNow ? .fixed : .temporary)
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    choice(.temporary, L("A new random password"))
                    choice(.fixed, L("My own password"))
                } footer: {
                    if mode == .temporary && !error.isEmpty { Text(error).foregroundStyle(.red) }
                }
                if mode == .fixed {
                    Section {
                        HStack {
                            field(L("Password"), $first, .first)
                            Button { shown.toggle() } label: {
                                Image(systemName: shown ? "eye.slash" : "eye")
                            }
                            .buttonStyle(.borderless)
                            .accessibilityLabel(shown ? L("Hide password") : L("Show password"))
                        }
                        field(L("Repeat password"), $second, .second)
                    } footer: {
                        if !error.isEmpty { Text(error).foregroundStyle(.red) }
                    }
                }
            }
            .navigationTitle(L("Password for incoming connections"))
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(L("Cancel")) { dismiss() }
                }
                ToolbarItemGroup(placement: .confirmationAction) {
                    InfoButton(title: L("Password settings"), items: Self.info)
                    if saving {
                        ProgressView()
                    } else {
                        Button(L("Save")) { submit() }
                    }
                }
            }
            .interactiveDismissDisabled(saving)
            .onChange(of: first) { _ in error = "" }
            .onChange(of: second) { _ in error = "" }
        }
    }

    static var info: [InfoItem] {
        [
            InfoItem(title: L("A new random password"), text: L("Made each time sharing starts.")),
            InfoItem(title: L("My own password"), text: L("Stays the same until you change it; at least 8 characters, with letters and digits.")),
            InfoItem(title: L("While sharing"), text: L("A change applies at once, also while sharing; viewers already connected stay connected.")),
            InfoItem(title: "", text: L("Either way, every connection still asks you first.")),
        ]
    }

    private func choice(_ m: Mode, _ title: String) -> some View {
        Button {
            mode = m
            error = ""
            // The fields appear with this choice: focus once they are there.
            if m == .fixed && !fixedNow { DispatchQueue.main.async { focus = .first } }
        } label: {
            HStack {
                Text(title).foregroundStyle(.primary)
                Spacer()
                if mode == m { Image(systemName: "checkmark").foregroundStyle(Color.accentColor) }
            }
        }
        .accessibilityAddTraits(mode == m ? .isSelected : [])
    }

    @ViewBuilder
    private func field(_ title: String, _ text: Binding<String>, _ f: Field) -> some View {
        Group {
            if shown {
                TextField(title, text: text).font(.body.monospaced())
            } else {
                SecureField(title, text: text)
            }
        }
        .textInputAutocapitalization(.never)
        .autocorrectionDisabled()
        .focused($focus, equals: f)
        .submitLabel(f == .first ? .next : .done)
        .onSubmit { if f == .first { focus = .second } else { submit() } }
    }

    private func submit() {
        guard !saving else { return }
        error = ""
        switch mode {
        case .temporary:
            if fixedNow { run("") } else { dismiss() }
        case .fixed:
            switch OwnPassword.check(first, second, alreadyFixed: fixedNow) {
            case .unchanged: dismiss()
            case .problem(.mismatch): error = L("The two passwords do not match.")
            case .problem(.weak): error = L("Use at least 8 characters, with at least two of: letters, digits, other characters.")
            case .save(let pw): run(pw)
            }
        }
    }

    private func run(_ password: String) {
        saving = true
        save(password) { failure in
            saving = false
            if let failure {
                error = failure
            } else {
                first = ""
                second = ""
                dismiss()
            }
        }
    }
}

/// A waiting login: who, whether it is new, the short scam reminder, and Allow / Deny.
struct RequestRow: View {
    let request: BroadcastState.Request
    let decide: (Bool) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack {
                Text(request.device.isEmpty ? L("A device") : request.device).font(.headline)
                Text(request.firstSeen ? L("New device") : L("Connected before"))
                    .font(.caption).padding(.horizontal, 6).padding(.vertical, 2)
                    .background((request.firstSeen ? Color.orange : Color.gray).opacity(0.2), in: Capsule())
                Spacer()
                TimelineView(.periodic(from: .now, by: 1)) { ctx in
                    Text(L("Refused in %d s", max(0, Int(request.deadline.timeIntervalSince(ctx.date).rounded(.up)))))
                        .font(.caption).foregroundStyle(.secondary).monospacedDigit()
                }
            }
            if !request.from.isEmpty { Text(request.from).font(.caption).foregroundStyle(.secondary) }
            Label(L("Did someone call and ask you to share your screen? Deny: that is a scam."), systemImage: "exclamationmark.triangle.fill")
                .font(.footnote).foregroundStyle(.orange)
            HStack {
                Button(L("Deny"), role: .destructive) { decide(false) }.buttonStyle(.bordered)
                Spacer()
                Button(L("Allow (view only)")) { decide(true) }.buttonStyle(.borderedProminent)
            }
        }
        .padding(.vertical, 4)
    }
}

/// The start button: the system's broadcast picker (it alone may start a
/// broadcast) set to RemoHop's extension, behind a button in the app's style.
struct BroadcastButton: View {
    let title: String
    @State private var picker = BroadcastPicker.make()

    var body: some View {
        Button {
            BroadcastPicker.tap(picker)
        } label: {
            Label(title, systemImage: "record.circle")
        }
        .background(BroadcastPickerHost(picker: picker).frame(width: 1, height: 1).opacity(0.01))
    }
}

enum BroadcastPicker {
    /// The extension's bundle ID: the app's plus ".broadcast".
    static var extensionID: String { (Bundle.main.bundleIdentifier ?? "com.remohop.app") + ".broadcast" }

    @MainActor
    static func make() -> RPSystemBroadcastPickerView {
        let p = RPSystemBroadcastPickerView(frame: CGRect(x: 0, y: 0, width: 44, height: 44))
        p.preferredExtension = extensionID
        p.showsMicrophoneButton = false
        return p
    }

    /// The picker has no API to open it: its own button is tapped.
    @MainActor
    static func tap(_ p: RPSystemBroadcastPickerView) {
        Diag.log("screen sharing: broadcast picker opened")
        for case let button as UIButton in p.subviews {
            button.sendActions(for: .touchUpInside)
            return
        }
    }
}

extension BroadcastPicker {
    /// Closes the system's broadcast sheet if the app presented it. On older
    /// iOS the picker presents it from the app's window, and it stays open
    /// after Start Broadcast (showing Stop Broadcast) until the user swipes
    /// it away. Only that sheet is closed: nothing of the app's own.
    ///
    /// On iOS 27 (TestFlight 1.0.4 on two iPhones) the card is SpringBoard's
    /// ("Screen Sharing", with a timer and Stop Sharing): it is not among
    /// the app's view controllers, no public API closes it, and it goes when
    /// the user taps outside it. The page says so before the start, and the
    /// diagnostics say which case this was.
    @MainActor
    static func closeSheet() {
        let roots = UIApplication.shared.connectedScenes
            .compactMap { $0 as? UIWindowScene }
            .flatMap { $0.windows }
            .compactMap { $0.rootViewController }
        for root in roots {
            var vc = root
            while let next = vc.presentedViewController {
                if isBroadcastSheet(next) {
                    Diag.log("screen sharing: broadcast sheet closed after the start")
                    next.dismiss(animated: true)
                    return
                }
                vc = next
            }
        }
        Diag.log("screen sharing: the broadcast card is not the app's (the system shows it); it stays until tapped outside")
    }

    /// Whether vc is ReplayKit's picker sheet (its class is private, named
    /// like RPBroadcastPickerStandaloneViewController).
    static func isBroadcastSheet(_ vc: UIViewController) -> Bool {
        let name = String(describing: type(of: vc))
        return name.hasPrefix("RP") && name.contains("Broadcast")
    }
}

/// Keeps the picker in the view hierarchy (it presents from its window).
struct BroadcastPickerHost: UIViewRepresentable {
    let picker: RPSystemBroadcastPickerView
    func makeUIView(context: Context) -> RPSystemBroadcastPickerView { picker }
    func updateUIView(_ uiView: RPSystemBroadcastPickerView, context: Context) {}
}

/// The choices of "Reconnect without asking" (Core.setShareReadmit):
/// minutes, and `always` for as long as sharing runs (unattended).
enum ReadmitChoice {
    static let defaultMinutes = 10
    static let always = -1
    static let minutes = [10, 30, 60, 24 * 60, 7 * 24 * 60, 30 * 24 * 60, always]

    /// The choice that shows `m`: itself, or the nearest shorter one (a value set elsewhere).
    static func index(_ m: Int) -> Int {
        if m == always { return minutes.count - 1 }
        return minutes.indices.last { minutes[$0] != always && minutes[$0] <= m } ?? 0
    }

    static func label(_ m: Int, lang: String = L10n.effective) -> String {
        let t = { (en: String) in L10n.text(en, lang: lang) }
        switch m {
        case always: return t("Always (unattended)")
        case 60: return t("1 hour")
        case 24 * 60: return t("1 day")
        case let x where x % (24 * 60) == 0: return String(format: t("%d days"), x / (24 * 60))
        default: return String(format: t("%d minutes"), m)
        }
    }
}
