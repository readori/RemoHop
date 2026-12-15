package com.remohop.app

import android.app.Activity
import android.content.Intent
import android.widget.Button
import android.widget.TextView
import androidx.lifecycle.Lifecycle
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.runner.lifecycle.ActivityLifecycleMonitorRegistry
import androidx.test.runner.lifecycle.Stage
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import org.junit.runner.RunWith

/**
 * On a device or emulator: the This device page shows the control card at
 * the top while host mode is off, its Turn on opens the accessibility
 * service disclosure, and only Agree records the agreement (Back and No
 * thanks do not). The accessibility service is off on a fresh emulator.
 */
@RunWith(AndroidJUnit4::class)
class ControlDisclosureTest {
    private val ins = InstrumentationRegistry.getInstrumentation()
    private val ctx = ins.targetContext

    @Before fun clean() {
        Core.init(ctx)
        ControlConsent.resetForTest(ctx)
    }

    @After fun reset() {
        ControlConsent.resetForTest(ctx)
    }

    private fun waitUntil(ms: Long, cond: () -> Boolean): Boolean {
        val end = System.currentTimeMillis() + ms
        while (System.currentTimeMillis() < end) {
            if (cond()) return true
            Thread.sleep(100)
        }
        return cond()
    }

    private fun resumed(): Activity? {
        var a: Activity? = null
        ins.runOnMainSync { a = ActivityLifecycleMonitorRegistry.getInstance().getActivitiesInStage(Stage.RESUMED).firstOrNull() }
        return a
    }

    private fun disclosure() = ActivityScenario.launch(ControlDisclosureActivity::class.java)

    @Test fun theDisclosureOpensByItselfTheFirstTimeTheAppOpens() {
        ControlConsent.introduceOnFirstOpen = true
        try {
            ActivityScenario.launch(MainActivity::class.java).use {
                assertTrue("the disclosure did not open on the first start", waitUntil(10_000) { resumed() is ControlDisclosureActivity })
                val d = resumed() as ControlDisclosureActivity
                ins.runOnMainSync { d.findViewById<Button>(R.id.ax_disclosure_decline).performClick() }
                assertTrue(waitUntil(5_000) { resumed() is MainActivity })
                assertFalse(ControlConsent.agreed(ctx))
            }
            // Only the first time: the next start goes straight to the app.
            ActivityScenario.launch(MainActivity::class.java).use {
                assertTrue(waitUntil(5_000) { resumed() is MainActivity })
                Thread.sleep(1_000)
                assertTrue("the disclosure came up again", resumed() is MainActivity)
            }
        } finally {
            ControlConsent.introduceOnFirstOpen = false
        }
    }

    @Test fun theCardIsAtTheTopAndOpensTheDisclosure() {
        HostMode.setEnabled(ctx, false)
        ActivityScenario.launch<SettingsActivity>(
            Intent(ctx, SettingsActivity::class.java).putExtra(SettingsActivity.EXTRA_PAGE, SettingsActivity.PAGE_THIS_DEVICE)
        ).use { s ->
            ins.waitForIdleSync()
            var action: Button? = null
            s.onActivity { a ->
                val card = a.findViewById<android.view.View>(R.id.ax_card)
                assertNotNull("no control card", card)
                assertTrue(card.isShown)
                action = a.findViewById(R.id.ax_card_action)
                assertEquals(a.getString(R.string.hm_ax_turn_on), action!!.text.toString())
                action!!.performClick()
            }
            assertTrue("the disclosure did not open", waitUntil(5_000) { resumed() is ControlDisclosureActivity })
            val d = resumed() as ControlDisclosureActivity
            ins.runOnMainSync { d.findViewById<Button>(R.id.ax_disclosure_decline).performClick() }
            assertTrue(waitUntil(5_000) { resumed() is SettingsActivity })
            assertFalse(ControlConsent.agreed(ctx))
        }
    }

    @Test fun theDisclosureSaysWhatItIs() {
        disclosure().use { s ->
            s.onActivity { a ->
                assertEquals(a.getString(R.string.hm_ax_title), a.findViewById<TextView>(R.id.ax_disclosure_title).text.toString())
                val intro = a.findViewById<TextView>(R.id.ax_disclosure_intro).text.toString()
                assertTrue(intro, intro.contains("AccessibilityService"))
                assertTrue(a.findViewById<Button>(R.id.ax_disclosure_agree).isShown)
                assertTrue(a.findViewById<Button>(R.id.ax_disclosure_decline).isShown)
            }
        }
    }

    @Test fun backIsADecline() {
        disclosure().use { s ->
            s.onActivity { a -> a.onBackPressedDispatcher.onBackPressed() }
            assertTrue(waitUntil(5_000) { s.state == Lifecycle.State.DESTROYED })
            assertFalse(ControlConsent.agreed(ctx))
        }
    }

    @Test fun noThanksIsADecline() {
        disclosure().use { s ->
            s.onActivity { a -> a.findViewById<Button>(R.id.ax_disclosure_decline).performClick() }
            assertTrue(waitUntil(5_000) { s.state == Lifecycle.State.DESTROYED })
            assertFalse(ControlConsent.agreed(ctx))
        }
    }

    @Test fun agreeBeforeReadingToTheEndReadsOn() {
        disclosure().use { s ->
            var scrollable = false
            s.onActivity { a -> scrollable = a.findViewById<androidx.core.widget.NestedScrollView>(R.id.ax_disclosure_scroll).canScrollVertically(1) }
            if (!scrollable) return // the whole text fits this screen
            s.onActivity { a -> a.findViewById<Button>(R.id.ax_disclosure_agree).performClick() }
            Thread.sleep(800)
            assertEquals(Lifecycle.State.RESUMED, s.state)
            assertFalse(ControlConsent.agreed(ctx))
        }
    }

    @Test fun agreeRecordsTheAgreement() {
        disclosure().use { s ->
            val before = System.currentTimeMillis()
            // Read to the end, then wait past the scroll guard (AgreeGuard).
            s.onActivity { a -> a.findViewById<androidx.core.widget.NestedScrollView>(R.id.ax_disclosure_scroll).fullScroll(android.view.View.FOCUS_DOWN) }
            Thread.sleep(1_000)
            s.onActivity { a -> a.findViewById<Button>(R.id.ax_disclosure_agree).performClick() }
            assertTrue(waitUntil(5_000) { s.state == Lifecycle.State.DESTROYED })
            assertTrue(ControlConsent.agreedAt(ctx) >= before)
        }
        // Agree opened Android's accessibility settings; come back to the app.
        ins.uiAutomation.performGlobalAction(android.accessibilityservice.AccessibilityService.GLOBAL_ACTION_HOME)
    }
}
