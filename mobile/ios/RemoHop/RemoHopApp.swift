import AppIntents
import Network
import Remohopcore
import SwiftUI
import UIKit

/// The Home Screen quick action and the Siri shortcut that open the
/// sharing page at once.
enum ShareShortcut {
    static let type = "com.remohop.app.share-screen"

    static func handles(_ type: String) -> Bool { type == Self.type }

    /// A request that came before an AppModel was observing.
    @MainActor static var pending = false
    /// Whether an AppModel is observing the notification.
    @MainActor static var observing = false

    /// Asks the app to open the sharing page: posts the same notification
    /// as a tapped request, or remembers the request until the AppModel
    /// exists (a cold launch).
    @MainActor
    static func request() {
        if observing {
            NotificationCenter.default.post(name: BroadcastApprovals.openSharePage, object: nil)
        } else {
            pending = true
        }
    }
}

/// "Share screen with RemoHop": opens the app on the sharing page. The
/// title and the phrase are translated in zh-Hans.lproj (Localizable.strings
/// and AppShortcuts.strings): Shortcuts and Siri use the system language,
/// not the app's own choice.
struct ShareScreenIntent: AppIntent {
    static var title: LocalizedStringResource = "Share this screen"
    static var openAppWhenRun = true

    @MainActor
    func perform() async throws -> some IntentResult {
        ShareShortcut.request()
        return .result()
    }
}

struct RemoHopShortcuts: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(
            intent: ShareScreenIntent(),
            phrases: ["Share screen with \(.applicationName)"]
        )
    }
}

@main
struct RemoHopApp: App {
    @UIApplicationDelegateAdaptor(AppDelegate.self) private var appDelegate
    @StateObject private var model = AppModel()
    @Environment(\.scenePhase) private var scenePhase

    var body: some Scene {
        WindowGroup {
            ContentView()
                .environmentObject(model)
        }
        .onChange(of: scenePhase) { phase in
            // iOS takes a suspended app's sockets away. On the way into the
            // background the app asks for time to finish (so that a short
            // trip to another app keeps the host sessions), and closes the
            // gateway's listener when that time is up; on the way back it
            // checks (reopens) the listener before the page needs it, and
            // the gateway re-establishes host sessions that dropped. Then
            // the web view checks its page (it may have been killed or left
            // half loaded meanwhile) and loads it again if needed.
            switch phase {
            case .active: model.enterForeground()
            case .background: model.enterBackground()
            default: break
            }
        }
    }
}

/// App state shared by the web view and the native screens.
@MainActor
final class AppModel: ObservableObject {
    /// The page's URL with its token, handed to the web view only: the
    /// gateway's page, or on a Mac the desktop app's (Core.desk).
    @Published private(set) var gatewayURL: URL?
    /// On a Mac, the gateway's URL, which the desktop app's page shows in
    /// its tabs (frames); the same as gatewayURL elsewhere.
    private(set) var frameURL: URL?
    /// Hears the desktop app's page on a Mac.
    private let deskEvents = DeskEvents()
    /// Changes when the page must be loaded again (a new gateway).
    @Published private(set) var loadID = UUID()
    @Published var error: String?
    @Published var fullscreen = false
    @Published var showSettings = false
    /// The Settings page to open on (the page asked for one), or nil.
    @Published var settingsPage: SettingsPage?
    /// A saved host chosen with Settings → Saved hosts → Connect.
    var pendingConnect: String?
    /// Runs a script in the loaded page (set by the web view's coordinator).
    var runOnPage: ((String) -> Void)?
    /// What covers the web view: nothing, the logo while the page loads, or
    /// "Try again" (set by the web view's coordinator, see PageRecovery).
    @Published var pageCover: PageCover = .loading
    /// Back in the foreground, after the gateway check (whether it answers):
    /// the coordinator checks its page. Set by the coordinator.
    var onForeground: (@MainActor (Bool) -> Void)?
    /// On the way into the background (set by the coordinator).
    var onBackground: (@MainActor () -> Void)?
    /// "Try again" on the cover (set by the coordinator).
    var retryPage: (@MainActor () -> Void)?

    /// Settings closed: the page connects to the host chosen there, or lists
    /// the saved hosts again (they may have been renamed or forgotten).
    func settingsClosed() {
        if reopenOnSharePage {
            reopenOnSharePage = false
            settingsPage = .shareScreen
            showSettings = true
            return
        }
        // The phone page's remohopMobile, or the desktop app's remohopDesk.
        let page = "(window.remohopMobile || window.remohopDesk)"
        if let t = pendingConnect, let data = try? JSONEncoder().encode(t), let q = String(data: data, encoding: .utf8) {
            pendingConnect = nil
            runOnPage?("\(page) && \(page).connect && \(page).connect(\(q))")
        } else {
            runOnPage?("\(page) && \(page).peersChanged && \(page).peersChanged()")
        }
    }

    /// Gateway calls run here in the order they were made (pausing on the
    /// way into the background must not overtake the check on the way back).
    private let gatewayQueue = DispatchQueue(label: "com.remohop.gateway", qos: .userInitiated)

    /// Background time asked for on the way into the background.
    private var backgroundTask: UIBackgroundTaskIdentifier = .invalid
    /// Network changes: sessions on the old network are checked at once.
    private let pathMonitor = NWPathMonitor()
    private var lastPath: String?

    init() {
        if Core.desk {
            deskEvents.model = self
            Core.setDeskListener(deskEvents)
            Core.setDeskLanguage(DeskEvents.code(UserDefaults.standard.string(forKey: L10n.key)))
        }
        ensureGateway()
        pathMonitor.pathUpdateHandler = { [weak self] path in
            let desc = path.status == .satisfied ? path.availableInterfaces.map(\.name).joined(separator: ",") : "none"
            Task { @MainActor in self?.networkChanged(desc) }
        }
        pathMonitor.start(queue: DispatchQueue(label: "com.remohop.path"))
        // A screen-sharing request notification was tapped, or the quick
        // action or the Siri shortcut was used: the sharing page.
        sharePageObserver = NotificationCenter.default.addObserver(forName: BroadcastApprovals.openSharePage, object: nil, queue: .main) { [weak self] _ in
            Task { @MainActor in self?.openShareScreen() }
        }
        ShareShortcut.observing = true
        if ShareShortcut.pending {
            ShareShortcut.pending = false
            openShareScreen()
        }
    }

    private var sharePageObserver: NSObjectProtocol?
    /// Settings was open when the sharing page was asked for: it opens
    /// again on that page once it has closed (settingsClosed).
    private var reopenOnSharePage = false

    /// Opens Settings → Share this screen. An open sheet keeps the page it
    /// was opened on, so it is closed first and opened again from its
    /// onDismiss (presenting before the dismissal ends can be dropped).
    func openShareScreen() {
        settingsPage = .shareScreen
        if showSettings {
            reopenOnSharePage = true
            showSettings = false
        } else {
            showSettings = true
        }
    }

    private func networkChanged(_ desc: String) {
        defer { lastPath = desc }
        guard let last = lastPath, last != desc, desc != "none" else { return }
        gatewayQueue.async { Core.checkSessions() }
    }

    /// The app went to the background. iOS suspends it within seconds
    /// unless it asks for time: it asks (about 30 seconds) when a host
    /// session or a connection attempt exists, so that copying a password from another app does not
    /// drop the session, and closes the gateway's listener when the time is
    /// up or right away when there is nothing to keep (Apple's TN2277). No
    /// background mode is used: once suspended, the sessions drop, and the
    /// gateway re-establishes them on return.
    func enterBackground() {
        // A Mac does not suspend the app: its window is only hidden,
        // covered or another app is in front, and the sessions in its
        // tabs must go on.
        if Core.desk { return }
        onBackground?()
        endBackgroundTask()
        gatewayQueue.async {
            // A session, or an attempt waiting for the host's owner to approve.
            let keep = Core.busy
            Task { @MainActor in
                // Back in front meanwhile: nothing to do (ensureGateway ran).
                guard UIApplication.shared.applicationState == .background else { return }
                guard keep else { self.pauseGateway(); return }
                self.backgroundTask = UIApplication.shared.beginBackgroundTask(withName: "RemoHop sessions") { [weak self] in
                    // Time is up: close the listener before iOS suspends us.
                    Core.pauseGateway()
                    self?.endBackgroundTask() // on the main thread, before the handler returns
                }
                if self.backgroundTask == .invalid { self.pauseGateway() }
            }
        }
    }

    private func endBackgroundTask() {
        guard backgroundTask != .invalid else { return }
        UIApplication.shared.endBackgroundTask(backgroundTask)
        backgroundTask = .invalid
    }

    /// The app is active again: the gateway is checked (reopened), then the
    /// page (the coordinator reloads it if it is dead).
    func enterForeground() {
        ensureGateway { [weak self] up in self?.onForeground?(up) }
    }

    /// Makes sure the gateway answers (starting it, or reopening its
    /// listener) and loads the page again only if its URL changed. `done`
    /// (on the main actor) gets whether the gateway is up; the page's
    /// "gateway.ensure" bridge call waits for it.
    func ensureGateway(done: (@MainActor (Bool) -> Void)? = nil) {
        endBackgroundTask()
        let device = AppInfo.modelIdentifier()
        let version = Bundle.main.object(forInfoDictionaryKey: "CFBundleShortVersionString") as? String ?? "dev"
        gatewayQueue.async {
            let result = Result { () throws -> (URL, URL) in
                try Core.initialize(deviceName: device, appVersion: version)
                // On a Mac the desktop app's page first: the gateway then
                // starts allowing it to frame the gateway's page.
                var page: URL?
                if Core.desk { page = try Core.deskURL() }
                let gateway = try Core.gatewayURL()
                return (page ?? gateway, gateway)
            }
            Task { @MainActor in
                switch result {
                case .success(let (url, gateway)):
                    // A new gateway (port or token) on a Mac: its tabs
                    // frame the old one, so the page is loaded again too.
                    if url != self.gatewayURL || gateway != self.frameURL {
                        self.gatewayURL = url
                        self.frameURL = gateway
                        self.loadID = UUID()
                    }
                    self.error = nil
                    done?(true)
                case .failure(let error):
                    self.error = error.localizedDescription
                    done?(false)
                }
            }
        }
    }

    /// The app is going to the background: close the gateway's listener.
    func pauseGateway() {
        gatewayQueue.async { Core.pauseGateway() }
    }
}

/// What the desktop app's page asks of the app on a Mac (internal/mobile,
/// desk.go). The core calls on its own threads.
final class DeskEvents: NSObject, RemohopcoreDeskListenerProtocol, @unchecked Sendable {
    @MainActor weak var model: AppModel?

    /// The core's language code for a stored AppLanguage: "" for the system's.
    static func code(_ stored: String?) -> String {
        switch AppLanguage(rawValue: stored ?? "") {
        case .zh: return "zh"
        case .en: return "en"
        default: return ""
        }
    }

    /// Chosen on the page: kept as the app's language (ContentView passes
    /// it back to the core).
    func deskLanguage(_ lang: String?) {
        let value: AppLanguage = lang == "zh" ? .zh : lang == "en" ? .en : .system
        Task { @MainActor in UserDefaults.standard.set(value.rawValue, forKey: L10n.key) }
    }

    /// RemoHop's own pages (the core only asks for those), in the browser.
    func deskOpenURL(_ url: String?) {
        guard let s = url, let u = URL(string: s), u.scheme == "https" else { return }
        Task { @MainActor in UIApplication.shared.open(u) }
    }

    /// The app's own settings, over the page.
    func deskOpenSettings() {
        Task { @MainActor [weak self] in
            guard let model = self?.model else { return }
            model.settingsPage = nil
            model.showSettings = true
        }
    }
}
