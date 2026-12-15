package com.remohop.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File
import java.util.Locale
import java.util.TimeZone

/**
 * The accessibility service's consent: the recorded agreement, the
 * decisions taken from it, and a check of the sources that nothing opens
 * the system's accessibility settings except through [ControlConsent].
 */
class ControlConsentTest {
    private class MapStore : ConsentStore {
        val m = HashMap<String, Any>()
        override fun getLong(key: String) = m[key] as? Long ?: 0L
        override fun putLong(key: String, value: Long) { m[key] = value }
        override fun getBoolean(key: String) = m[key] as? Boolean ?: false
        override fun putBoolean(key: String, value: Boolean) { m[key] = value }
        override fun remove(key: String) { m.remove(key) }
    }

    @Test fun agreeRecordsTheTimeAndWithdrawClearsIt() {
        val store = MapStore()
        val r = ConsentRecord(store)
        assertEquals(0L, r.agreedAt)
        assertFalse(ControlPolicy.mayAct(r.agreedAt))
        r.agree(1_765_000_000_000)
        assertEquals(1_765_000_000_000, r.agreedAt)
        assertTrue(ControlPolicy.mayAct(r.agreedAt))
        // Kept: a new record over the same store (the app started again) has it.
        assertEquals(1_765_000_000_000, ConsentRecord(store).agreedAt)
        r.withdraw()
        assertEquals(0L, r.agreedAt)
        assertFalse(ControlPolicy.mayAct(r.agreedAt))
        assertEquals(0L, ConsentRecord(store).agreedAt)
        assertFalse(store.m.containsKey(ConsentRecord.KEY_AGREED_AT))
    }

    @Test fun stateOfTheService() {
        val agreed = 1L
        assertEquals(ControlPolicy.State.OFF, ControlPolicy.state(0, enabledInSettings = false, connected = false))
        assertEquals(ControlPolicy.State.OFF, ControlPolicy.state(agreed, enabledInSettings = false, connected = false))
        assertEquals(ControlPolicy.State.STARTING, ControlPolicy.state(agreed, enabledInSettings = true, connected = false))
        assertEquals(ControlPolicy.State.ON, ControlPolicy.state(agreed, enabledInSettings = true, connected = true))
        // Connected before the settings say so is still on.
        assertEquals(ControlPolicy.State.ON, ControlPolicy.state(agreed, enabledInSettings = false, connected = true))
        // Switched on straight from the system settings: not used.
        assertEquals(ControlPolicy.State.ON_WITHOUT_AGREEMENT, ControlPolicy.state(0, enabledInSettings = true, connected = false))
        assertEquals(ControlPolicy.State.ON_WITHOUT_AGREEMENT, ControlPolicy.state(0, enabledInSettings = true, connected = true))
    }

    @Test fun controlIsUnavailableWithoutAgreement() {
        assertEquals("", ControlPolicy.unavailable(1, enabledInSettings = true, connected = true))
        assertTrue(ControlPolicy.unavailable(0, enabledInSettings = true, connected = true).contains("not agreed"))
        assertTrue(ControlPolicy.unavailable(0, enabledInSettings = false, connected = false).contains("not switched on"))
        assertTrue(ControlPolicy.unavailable(1, enabledInSettings = true, connected = false).contains("starting"))
    }

    @Test fun settingsOpenToTurnOnOnlyAfterAgree() {
        assertFalse(ControlPolicy.mayOpenSettings(ControlPolicy.Purpose.TURN_ON, 0))
        assertTrue(ControlPolicy.mayOpenSettings(ControlPolicy.Purpose.TURN_ON, 1))
        // Turning it off is always possible.
        assertTrue(ControlPolicy.mayOpenSettings(ControlPolicy.Purpose.TURN_OFF, 0))
        assertTrue(ControlPolicy.mayOpenSettings(ControlPolicy.Purpose.TURN_OFF, 1))
    }

    @Test fun disclosureTheFirstTimeHostModeIsSwitchedOn() {
        val store = MapStore()
        val r = ConsentRecord(store)
        assertTrue(r.introduceOnHostModeOn(enabledInSettings = false))
        // Only once, whatever the answer was.
        assertFalse(r.introduceOnHostModeOn(enabledInSettings = false))
        assertFalse(ConsentRecord(store).introduceOnHostModeOn(enabledInSettings = false))
        // Not when the owner already agreed, or the service is on.
        val agreed = ConsentRecord(MapStore()).apply { agree(5) }
        assertFalse(agreed.introduceOnHostModeOn(enabledInSettings = false))
        assertFalse(ConsentRecord(MapStore()).introduceOnHostModeOn(enabledInSettings = true))
    }

    @Test fun disclosureTheFirstTimeTheAppOpens() {
        val store = MapStore()
        val r = ConsentRecord(store)
        assertTrue(r.introduceOnFirstOpen(enabledInSettings = false))
        // Only once, whatever the answer was, also in a new process.
        assertFalse(r.introduceOnFirstOpen(enabledInSettings = false))
        assertFalse(ConsentRecord(store).introduceOnFirstOpen(enabledInSettings = false))
        // Shown at the first opening: not again when host mode is switched on.
        assertFalse(ConsentRecord(store).introduceOnHostModeOn(enabledInSettings = false))
        // Shown when host mode was switched on: not again as the app opens.
        val hostFirst = MapStore()
        assertTrue(ConsentRecord(hostFirst).introduceOnHostModeOn(enabledInSettings = false))
        assertFalse(ConsentRecord(hostFirst).introduceOnFirstOpen(enabledInSettings = false))
        // Not when the owner already agreed, or the service is on (then askOnOpen asks).
        assertFalse(ConsentRecord(MapStore()).apply { agree(5) }.introduceOnFirstOpen(enabledInSettings = false))
        assertFalse(ConsentRecord(MapStore()).introduceOnFirstOpen(enabledInSettings = true))
    }

    @Test fun serviceOnWithoutAgreementAsksAsTheAppOpensOncePerRun() {
        val store = MapStore()
        val r = ConsentRecord(store)
        assertFalse(r.askOnOpen(enabledInSettings = false))
        assertTrue(r.askOnOpen(enabledInSettings = true))
        // No thanks: not again in this run, so the app can be used.
        assertFalse(r.askOnOpen(enabledInSettings = true))
        // The next time the app opens (a new process), it asks again.
        assertTrue(ConsentRecord(store).askOnOpen(enabledInSettings = true))
        // Agreed: never.
        val agreed = ConsentRecord(MapStore()).apply { agree(5) }
        assertFalse(agreed.askOnOpen(enabledInSettings = true))
        // Withdrawn just now with the service still on: not at once (the owner is switching it off).
        val w = ConsentRecord(MapStore()).apply { agree(5); withdraw() }
        assertFalse(w.askOnOpen(enabledInSettings = true))
    }

    @Test fun agreementDate() {
        val utc = TimeZone.getTimeZone("UTC")
        val en = ControlPolicy.formatDate(1_765_281_600_000, Locale.ENGLISH, utc) // 2025-12-09 12:00 UTC
        assertTrue(en, en.contains("2025") && en.contains("Dec"))
        val zh = ControlPolicy.formatDate(1_765_281_600_000, Locale.SIMPLIFIED_CHINESE, utc)
        assertTrue(zh, zh.contains("2025") && zh.contains("12"))
    }

    // ---- the path guard ----

    private fun sources(): List<File> {
        val dir = listOf(File("src/main/java"), File("app/src/main/java"), File("mobile/android/app/src/main/java")).firstOrNull { it.isDirectory }
            ?: error("the app's sources were not found from ${File(".").absolutePath}")
        return dir.walkTopDown().filter { it.isFile && (it.name.endsWith(".kt") || it.name.endsWith(".java")) }.toList()
    }

    /** The source without comments, so that a mention in a comment does not count. */
    private fun code(f: File): String = f.readText()
        .replace(Regex("/\\*.*?\\*/", RegexOption.DOT_MATCHES_ALL), "")
        .replace(Regex("//[^\n]*"), "")

    @Test fun onlyControlConsentOpensTheAccessibilitySettings() {
        val files = sources()
        assertTrue(files.any { it.name == "ControlConsent.kt" })
        for (f in files) {
            val c = code(f)
            val opens = c.contains("ACTION_ACCESSIBILITY_SETTINGS") || c.contains("android.settings.ACCESSIBILITY_SETTINGS") ||
                c.contains("ACTION_ACCESSIBILITY_DETAILS_SETTINGS")
            if (f.name == "ControlConsent.kt") {
                assertTrue("ControlConsent.kt should open the settings", opens)
                // In one place: the file-private function its guarded entry points call.
                assertEquals(1, Regex("ACTION_ACCESSIBILITY_SETTINGS").findAll(c).count())
                assertTrue(c.contains("private fun openAccessibilitySettings("))
            } else {
                assertFalse("${f.name} opens the accessibility settings itself; go through ControlConsent", opens)
            }
        }
    }

    @Test fun onlyTheDisclosuresAgreeTurnsTheServiceOn() {
        for (f in sources()) {
            val c = code(f)
            val calls = Regex("openSettingsToTurnOn\\(").findAll(c).count()
            when (f.name) {
                "ControlConsent.kt" -> assertEquals("its definition only", 1, calls)
                "ControlDisclosureActivity.kt" -> {
                    assertEquals(1, calls)
                    // Called from agree(), after the agreement is recorded.
                    val agree = c.substringAfter("private fun agree()").substringBefore("private fun decline(")
                    assertTrue(agree.contains("ControlConsent.agree(this)"))
                    assertTrue(agree.indexOf("ControlConsent.agree(this)") < agree.indexOf("openSettingsToTurnOn("))
                    // Never on a decline.
                    val decline = c.substringAfter("private fun decline(").substringBefore("override fun onStop()")
                    assertFalse(decline.contains("openSettingsToTurnOn") || decline.contains("ControlConsent.agree"))
                }
                else -> assertEquals("${f.name} turns the service on without the disclosure", 0, calls)
            }
        }
    }

    @Test fun inputIsGuardedByTheAgreement() {
        val c = code(sources().first { it.name == "ControlService.kt" })
        val need = c.substringAfter("private fun need(): ControlService {").substringBefore("\n    }")
        assertTrue(need, need.contains("ControlPolicy.mayAct(ControlConsent.agreedAt(context))"))
    }

    // Agree counts only as a deliberate tap on the read disclosure: a swipe
    // through the text once recorded agreement without a tap.
    @Test fun agreeIsADeliberateTapOnTheReadDisclosure() {
        val slop = 16
        val lp = 400L
        fun v(read: Boolean, since: Long, moved: Float, press: Long) = AgreeGuard.verdict(read, since, moved, slop, press, lp)
        assertEquals(AgreeGuard.Verdict.AGREE, v(true, 2_000, 3f, 90))
        assertEquals(AgreeGuard.Verdict.AGREE, v(true, Long.MAX_VALUE, 0f, 0)) // fits without scrolling; a click with no touch (accessibility)
        assertEquals(AgreeGuard.Verdict.READ_ON, v(false, Long.MAX_VALUE, 0f, 80))
        assertEquals(AgreeGuard.Verdict.IGNORE, v(true, 2_000, 40f, 90)) // a swipe that ended on the button
        assertEquals(AgreeGuard.Verdict.IGNORE, v(true, 100, 0f, 90)) // the tail of a scroll
        assertEquals(AgreeGuard.Verdict.IGNORE, v(true, 2_000, 0f, 600)) // held
        assertEquals(AgreeGuard.Verdict.IGNORE, v(false, 100, 0f, 80)) // still scrolling: neither agree nor jump
    }
}
