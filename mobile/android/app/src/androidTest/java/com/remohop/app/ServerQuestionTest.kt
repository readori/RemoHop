package com.remohop.app

import android.content.DialogInterface
import android.widget.EditText
import android.widget.RadioButton
import androidx.appcompat.app.AlertDialog
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import com.remohop.app.core.remohopcore.Remohopcore
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.junit.runner.RunWith

/** The first start asks which rendezvous server to use, as the desktop app does. */
@RunWith(AndroidJUnit4::class)
class ServerQuestionTest {
    private val inst = InstrumentationRegistry.getInstrumentation()

    private fun idle() = inst.waitForIdleSync()

    private fun waitUntil(ms: Long, cond: () -> Boolean): Boolean {
        val end = System.currentTimeMillis() + ms
        while (System.currentTimeMillis() < end) {
            if (cond()) return true
            Thread.sleep(100)
        }
        return false
    }

    @After fun after() {
        Remohopcore.setServerJSON(SettingsActivity.SERVER_NONE, "")
        Remohopcore.stopGateway()
    }

    /** Waits for the question in [s] and returns it. */
    private fun question(s: ActivityScenario<MainActivity>): AlertDialog {
        var d: AlertDialog? = null
        assertTrue("the question shows", waitUntil(15_000) {
            s.onActivity { a -> d = a.serverQuestion }
            d?.isShowing == true
        })
        return d!!
    }

    @Test fun theOfficialServerIsTheDefaultAndIsAskedOnce() {
        TestServer.unset()
        ActivityScenario.launch(MainActivity::class.java).use { s ->
            val d = question(s)
            s.onActivity { _ ->
                assertTrue("official is chosen at first", d.findViewById<RadioButton>(R.id.server_official)!!.isChecked)
                d.getButton(DialogInterface.BUTTON_POSITIVE).performClick()
            }
            assertTrue("the official server is saved", waitUntil(5_000) { TestServer.mode() == SettingsActivity.SERVER_OFFICIAL })
            assertEquals(Remohopcore.officialServer(), Remohopcore.getSetting("signal"))
        }
        // Chosen: the next start does not ask.
        ActivityScenario.launch(MainActivity::class.java).use { s ->
            Thread.sleep(3_000)
            idle()
            s.onActivity { a -> assertEquals(null, a.serverQuestion) }
        }
    }

    @Test fun noServer() {
        TestServer.unset()
        ActivityScenario.launch(MainActivity::class.java).use { s ->
            val d = question(s)
            s.onActivity { _ ->
                d.findViewById<RadioButton>(R.id.server_none)!!.isChecked = true
                d.getButton(DialogInterface.BUTTON_POSITIVE).performClick()
            }
            assertTrue("no server is saved", waitUntil(5_000) { TestServer.mode() == SettingsActivity.SERVER_NONE })
        }
    }

    @Test fun myOwnServerOpensItsSettings() {
        TestServer.unset()
        ActivityScenario.launch(MainActivity::class.java).use { s ->
            val d = question(s)
            val mon = inst.addMonitor(SettingsActivity::class.java.name, null, false)
            s.onActivity { _ ->
                d.findViewById<RadioButton>(R.id.server_custom)!!.isChecked = true
                d.getButton(DialogInterface.BUTTON_POSITIVE).performClick()
            }
            val settings = inst.waitForMonitorWithTimeout(mon, 10_000)
            assertNotNull("the rendezvous settings open", settings)
            idle()
            var field: EditText? = null
            inst.runOnMainSync { field = settings.findViewById(R.id.field_signal) }
            assertNotNull("with the address field", field)
            // Nothing is saved until an address is.
            assertEquals(SettingsActivity.SERVER_UNSET, TestServer.mode())
            inst.runOnMainSync { settings.finish() }
            inst.removeMonitor(mon)
        }
    }
}
