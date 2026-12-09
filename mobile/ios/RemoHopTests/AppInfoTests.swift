import Remohopcore
import XCTest
@testable import RemoHop

final class AppInfoTests: XCTestCase {
    func testLinksFollowTheLanguage() {
        XCTAssertEqual(AppInfo.privacyPolicy("zh").absoluteString, "https://remohop.com/privacy/")
        XCTAssertEqual(AppInfo.privacyPolicy("en").absoluteString, "https://remohop.com/en/privacy/")
        XCTAssertEqual(AppInfo.terms("zh").absoluteString, "https://remohop.com/terms/")
        XCTAssertEqual(AppInfo.terms("en").absoluteString, "https://remohop.com/en/terms/")
        XCTAssertEqual(AppInfo.contactEmail, "info@remohop.com")
        XCTAssertEqual(AppInfo.supportEmail, "support@remohop.com")
        XCTAssertEqual(AppInfo.privacyEmail, "privacy@remohop.com")
        XCTAssertTrue(AppInfo.notice.contains("AGPL-3.0-only"))
    }

    func testVersionAndReportInfo() throws {
        let info: [String: Any] = ["CFBundleShortVersionString": "1.2.3", "CFBundleVersion": "45"]
        XCTAssertEqual(AppInfo.versionLine(info), "1.2.3 (45)")
        XCTAssertEqual(AppInfo.versionLine(nil), "dev (0)")
        let json = AppInfo.reportInfo(info: info, os: "18.1", device: "iPhone15,2", language: "zh")
        let obj = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(json.utf8)) as? [String: String])
        XCTAssertEqual(obj, ["app_version": "1.2.3", "build": "45", "platform": "iOS", "os": "18.1", "device": "iPhone15,2", "language": "zh"])
    }

    func testSizesMailtoAndStatus() {
        XCTAssertEqual(AppInfo.size(0), "0 KB")
        XCTAssertEqual(AppInfo.size(12 * 1024), "12 KB")
        XCTAssertEqual(AppInfo.size(1536 * 1024), "1.5 MB")
        let m = AppInfo.supportMailto(subject: "RemoHop logs", body: "a & b")?.absoluteString ?? ""
        XCTAssertTrue(m.hasPrefix("mailto:support@remohop.com?subject=RemoHop%20logs&body=a%20%26%20b"), m)
        XCTAssertEqual(RendezvousStatus(code: "ok"), .ok)
        XCTAssertEqual(RendezvousStatus(code: "signal_is_host"), .isHost)
        XCTAssertEqual(RendezvousStatus(code: "signal_wrong_protocol"), .wrongProtocol)
        XCTAssertEqual(RendezvousStatus(code: "unreachable"), .unreachable)
        XCTAssertEqual(RendezvousStatus(code: "key_mismatch"), .keyMismatch)
        XCTAssertEqual(RendezvousStatus(code: "boom", message: "x"), .failed("x"))
        XCTAssertFalse(AppInfo.modelIdentifier().isEmpty)
    }

    func testEveryNewStringIsTranslated() {
        for s in L10n.settingsStrings { XCTAssertNotNil(L10n.zh[s], s) }
    }

    /// Saved hosts in the screens' words: paired (or by key) connect without a password, the rest are recent.
    func testSavedHostKinds() {
        let paired = SavedHost(json: ["target": "123456789", "alias": "Office PC", "login": "pairing", "presence": "not_checked",
                                      "last_seen": "2026-11-24T10:00:00Z"])
        XCTAssertEqual(paired.kind, .paired)
        XCTAssertEqual(paired.label, "Office PC")
        XCTAssertTrue(paired.isID)
        XCTAssertEqual(paired.lastSeen?.timeIntervalSince1970, 1795514400)
        XCTAssertTrue(paired.detail.hasPrefix("123456789 · "))
        let recent = SavedHost(json: ["target": "10.0.0.2:21118", "login": "password", "presence": "online",
                                      "last_seen": "2026-11-24T10:00:00.5Z"])
        XCTAssertEqual(recent.kind, .recent)
        XCTAssertEqual(recent.label, "10.0.0.2:21118")
        XCTAssertFalse(recent.isID)
        XCTAssertNotNil(recent.lastSeen)
        XCTAssertEqual(SavedHost(json: ["target": "x:1", "login": "key"]).kind, .key)
        XCTAssertEqual(SavedHost(json: ["target": "x:1", "login": "account"]).kind, .recent)
        XCTAssertNil(SavedHost.date("yesterday"))
    }

    /// A host that does not pair, with its password saved: it connects without one, like a paired host.
    func testSavedPasswordHost() {
        let h = SavedHost(json: ["target": "10.0.0.3:21118", "login": "saved_password", "presence": "not_checked"])
        XCTAssertEqual(h.kind, .savedPassword)
        XCTAssertEqual(h.status, L("Password saved: connects without typing a password"))
        XCTAssertEqual(L10n.zh["Password saved · connects without a password"], "已保存密码 · 免密码连接")
        XCTAssertTrue(h.detail.contains(h.kindSummary))
        XCTAssertNotEqual(h.kindSummary, SavedHost(json: ["target": "x:1", "login": "password"]).kindSummary)
    }

    /// The rendezvous check offers the key the server presented.
    func testRendezvousCheckKey() {
        let ok = RendezvousCheck.parse(#"{"ok":true,"code":"ok","server":"s:21116","key":"AAAA"}"#)
        XCTAssertEqual(ok?.status, .ok)
        XCTAssertEqual(ok?.key, "AAAA")
        let bad = RendezvousCheck.parse(#"{"ok":false,"code":"unreachable","error":"no answer"}"#)
        XCTAssertEqual(bad?.status, .unreachable)
        XCTAssertEqual(bad?.key, "")
        XCTAssertNil(RendezvousCheck.parse("not json"))
    }
}

/// The rendezvous server choice: the core's JSON in the app's terms, the
/// Settings row, the first-start question and the error texts.
@MainActor
final class ServerChoiceTests: XCTestCase {
    func testChoiceJSON() {
        let c = ServerChoice(json: #"{"mode":"official","addr":"signal.remohop.com","official":"signal.remohop.com"}"#)
        XCTAssertEqual(c, ServerChoice(mode: .official, addr: "signal.remohop.com", official: "signal.remohop.com"))
        XCTAssertEqual(ServerChoice(json: #"{"mode":"custom","addr":" r.example.net:21116 ","official":"o"}"#).addr, "r.example.net:21116")
        XCTAssertEqual(ServerChoice(json: #"{"mode":"none","addr":"","official":"o"}"#).mode, .none)
        XCTAssertEqual(ServerChoice(json: #"{"mode":"unset","addr":"","official":"o"}"#).mode, .unset)
        // Anything the app does not know is asked about again.
        XCTAssertEqual(ServerChoice(json: #"{"mode":"later"}"#).mode, .unset)
        XCTAssertEqual(ServerChoice(json: "not json").mode, .unset)
    }

    func testSetOutcome() {
        XCTAssertNil(ServerChoice.failure(#"{"ok":true,"mode":"none","addr":""}"#))
        let f = ServerChoice.failure(#"{"ok":false,"code":"bad_address","error":"no"}"#)
        XCTAssertEqual(f?.code, "bad_address")
        XCTAssertEqual(f?.message, "no")
        XCTAssertEqual(ServerChoice.failure(#"{"ok":false}"#)?.code, "error")
        XCTAssertEqual(ServerChoice.failure("")?.code, "error")
    }

    func testModesInOrderWithTheDesktopWords() {
        XCTAssertEqual(ServerMode.choices, [.official, .custom, .none])
        XCTAssertEqual(L10n.text("Official server", lang: "zh"), "官方服务器")
        XCTAssertEqual(L10n.text("My own server", lang: "zh"), "我自己的服务器")
        XCTAssertEqual(L10n.text("No server", lang: "zh"), "不用服务器")
    }

    func testSummary() {
        XCTAssertEqual(ServerChoice.summary(mode: .unset, addr: "", status: nil), L("Not set"))
        XCTAssertEqual(ServerChoice.summary(mode: .none, addr: "", status: nil), L("No server"))
        XCTAssertEqual(ServerChoice.summary(mode: .official, addr: "signal.remohop.com", status: .ok), L("Official server") + " · " + L("Working"))
        XCTAssertEqual(ServerChoice.summary(mode: .official, addr: "signal.remohop.com", status: nil), L("Official server"))
        XCTAssertEqual(ServerChoice.summary(mode: .custom, addr: "r.example.net", status: nil), "r.example.net")
        XCTAssertEqual(ServerChoice.summary(mode: .custom, addr: "r.example.net", status: .unreachable), "r.example.net · " + L("Problem"))
    }

    func testAskedOnlyWhenUnsetAndNotUnderTest() {
        let plain: [String: String] = [:]
        XCTAssertTrue(ServerChoice.shouldAsk(.unset, environment: plain, arguments: ["RemoHop"]))
        for m in [ServerMode.official, .custom, .none] {
            XCTAssertFalse(ServerChoice.shouldAsk(m, environment: plain, arguments: ["RemoHop"]), m.rawValue)
        }
        XCTAssertFalse(ServerChoice.shouldAsk(nil, environment: plain, arguments: ["RemoHop"]))
        XCTAssertFalse(ServerChoice.shouldAsk(.unset, environment: ["XCTestConfigurationFilePath": "/x"], arguments: ["RemoHop"]))
        XCTAssertFalse(ServerChoice.shouldAsk(.unset, environment: plain, arguments: ["RemoHop", ServerChoice.noPromptArgument]))
        // These tests are hosted by the app: it must not have asked.
        XCTAssertFalse(ServerChoice.shouldAsk(.unset))
    }

    func testErrorTexts() {
        XCTAssertEqual(L10n.serverError(code: "no_address"), L("Enter the server's address."))
        XCTAssertEqual(L10n.serverError(code: "bad_address"), L10n.settingError(code: "bad_address"))
        XCTAssertEqual(L10n.serverError(code: "bad_mode"), L("The setting could not be saved."))
        XCTAssertEqual(L10n.serverError(code: "something new"), L("The setting could not be saved."))
        for (_, english) in L10n.serverErrors { XCTAssertNotNil(L10n.zh[english], english) }
    }

    /// The real core (the app hosting these tests has started it): each
    /// choice is saved and read back; the choice found is put back after.
    func testCoreRoundTrip() throws {
        try Core.initialize(deviceName: "test", appVersion: "test")
        let before = try Core.serverChoice()
        let pinBefore = (try Core.settings())["signal-pin"] ?? ""
        defer {
            switch before.mode {
            case .official, .none: _ = Core.setServer(before.mode)
            case .custom: _ = Core.setServer(.custom, before.addr); try? Core.setSetting("signal-pin", pinBefore)
            case .unset: try? Core.setSetting("signal", "") // "none" stays remembered: the closest there is
            }
        }
        XCTAssertEqual(RemohopcoreOfficialServer(), "signal.remohop.com")
        XCTAssertEqual(before.official, RemohopcoreOfficialServer())

        XCTAssertNil(Core.setServer(.official))
        var c = try Core.serverChoice()
        XCTAssertEqual(c.mode, .official)
        XCTAssertEqual(c.addr, RemohopcoreOfficialServer())

        XCTAssertEqual(Core.setServer(.custom, "")?.code, "no_address")
        XCTAssertEqual(Core.setServer(.custom, "not a server!")?.code, "bad_address")
        XCTAssertEqual(Core.setServer(.unset)?.code, "bad_mode")
        XCTAssertEqual(try Core.serverChoice().mode, .official, "a refused choice changes nothing")

        XCTAssertNil(Core.setServer(.custom, "rendezvous.example.net:21116"))
        c = try Core.serverChoice()
        XCTAssertEqual(c.mode, .custom)
        XCTAssertEqual(c.addr, "rendezvous.example.net:21116")
        XCTAssertEqual((try Core.settings())["signal"], "rendezvous.example.net:21116")

        XCTAssertNil(Core.setServer(.none))
        c = try Core.serverChoice()
        XCTAssertEqual(c.mode, .none)
        XCTAssertEqual(c.addr, "")
    }

    /// The model behind Settings → Rendezvous server follows the core.
    func testSettingsModelChooses() async throws {
        try Core.initialize(deviceName: "test", appVersion: "test")
        let before = try Core.serverChoice()
        defer {
            switch before.mode {
            case .official, .none: _ = Core.setServer(before.mode)
            case .custom: _ = Core.setServer(.custom, before.addr)
            case .unset: try? Core.setSetting("signal", "")
            }
        }
        let m = SettingsModel()
        m.chooseMode(.none)
        try await waitFor { m.savedMode == .none }
        XCTAssertEqual(m.rendezvousSummary, L("No server"))
        // My own server without an address: shown, nothing saved yet.
        m.signal = ""
        m.chooseMode(.custom)
        XCTAssertEqual(m.serverMode, .custom)
        try await Task.sleep(nanoseconds: 300_000_000)
        XCTAssertEqual(m.savedMode, .none)
        // Typed and committed: saved as the own server.
        m.signal = "rendezvous.example.net"
        m.commit(.signal)
        try await waitFor { m.savedMode == .custom }
        XCTAssertEqual(m.savedAddr, "rendezvous.example.net")
        // Official keeps the typed own address for a later switch back.
        m.chooseMode(.official)
        try await waitFor { m.savedMode == .official }
        XCTAssertEqual(m.signal, "rendezvous.example.net")
        XCTAssertEqual(m.officialAddr, RemohopcoreOfficialServer())
        XCTAssertTrue(m.rendezvousSummary.hasPrefix(L("Official server")))
        // A bad own address is refused in the app's words.
        m.signal = "not a server!"
        m.chooseMode(.custom)
        try await waitFor { !m.fieldError.isEmpty }
        XCTAssertEqual(m.savedMode, .official, "a refused address changes nothing")
        XCTAssertEqual(m.fieldError, L10n.serverError(code: "bad_address"))
    }

    private func waitFor(_ cond: @escaping @MainActor () -> Bool, timeout: Double = 5) async throws {
        let end = Date().addingTimeInterval(timeout)
        while !cond() {
            if Date() > end { XCTFail("timed out"); return }
            try await Task.sleep(nanoseconds: 50_000_000)
        }
    }
}
