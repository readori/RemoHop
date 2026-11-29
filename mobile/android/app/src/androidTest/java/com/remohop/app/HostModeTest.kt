package com.remohop.app

import android.content.DialogInterface
import android.content.Intent
import android.util.Log
import android.view.View
import android.view.ViewGroup
import android.widget.TextView
import androidx.test.core.app.ActivityScenario
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import androidx.test.runner.lifecycle.ActivityLifecycleMonitorRegistry
import androidx.test.runner.lifecycle.Stage
import com.remohop.app.core.remohopcore.Remohopcore
import org.json.JSONObject
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.BeforeClass
import org.junit.Test
import org.junit.runner.RunWith
import java.util.concurrent.Executors
import java.util.concurrent.Future

/**
 * On a device or emulator: host mode starts from the "This device" page,
 * which then shows how to reach the phone (its ID, or without a rendezvous
 * server its address) and the temporary password; a connection request
 * brings up the approval dialog with the scam warning, and Deny refuses
 * it. (Screen capture needs the owner's consent in a system dialog, which
 * a test cannot give: the screen itself is covered by the core's tests.)
 */
@RunWith(AndroidJUnit4::class)
class HostModeTest {
    private val ins = InstrumentationRegistry.getInstrumentation()
    private val ctx = ins.targetContext

    @Before fun clean() {
        Core.init(ctx)
        Remohopcore.setSetting("signal", "")
        Remohopcore.setDiagnosticsEnabled(true)
    }

    @After fun off() {
        HostMode.setEnabled(ctx, false)
        waitUntil(10_000) { !Remohopcore.hostRunning() && !HostService.running }
    }

    private fun waitUntil(ms: Long, cond: () -> Boolean): Boolean {
        val end = System.currentTimeMillis() + ms
        while (System.currentTimeMillis() < end) {
            if (cond()) return true
            Thread.sleep(100)
        }
        return cond()
    }

    private fun texts(v: View, out: MutableList<String> = mutableListOf()): List<String> {
        if (v is TextView && v.isShown) out += v.text.toString()
        if (v is ViewGroup) for (i in 0 until v.childCount) texts(v.getChildAt(i), out)
        return out
    }

    /** What the stale-dialog tests saw, in the CI log (tag RemoHopE2E), when one fails. */
    private fun explain(label: String, a: ApprovalActivity?): String {
        var st = ""
        ins.runOnMainSync { st = a?.debugState ?: "no resumed ApprovalActivity" }
        val reqs = HostMode.state.requests.joinToString { "n=${it.n}" }
        val diag = runCatching { Remohopcore.diagnosticsReport("{}", "txt") }.getOrDefault("")
            .lines().filter { "host mode" in it }.takeLast(15)
        Log.i(TAG, "$label: dialog $st; requests [$reqs]")
        diag.forEach { Log.i(TAG, "  diag: ${it.take(200)}") }
        return "$label ($st; requests [$reqs])"
    }

    private fun page() = ActivityScenario.launch<SettingsActivity>(
        Intent(ctx, SettingsActivity::class.java).putExtra(SettingsActivity.EXTRA_PAGE, SettingsActivity.PAGE_THIS_DEVICE)
    )

    private fun startHost(): HostState {
        ins.runOnMainSync { HostMode.setEnabled(ctx, true) }
        assertTrue("host mode did not start", waitUntil(30_000) { HostMode.state.on && HostMode.state.password.isNotEmpty() && HostMode.state.reachableAs.isNotEmpty() })
        return HostMode.state
    }

    @Test fun startsAndShowsHowToConnect() {
        page().use { s ->
            ins.waitForIdleSync()
            val st = startHost()
            Log.i(TAG, "host mode: ${st.phase}, reachable as an ${if (st.id.isNotEmpty()) "ID" else "address"}")
            assertEquals(HostState.Status.NO_SERVER, st.status) // no rendezvous server set
            assertTrue("the service is not running", waitUntil(5_000) { HostService.running })
            assertTrue("the page does not show the address and the password", waitUntil(5_000) {
                var ok = false
                s.onActivity { a -> val t = texts(a.window.decorView); ok = st.reachableAs in t && st.password in t }
                ok
            })
            // A new password replaces the old one, and the page follows.
            ins.runOnMainSync { HostMode.regenerate() }
            assertTrue(waitUntil(5_000) { HostMode.state.password.isNotEmpty() && HostMode.state.password != st.password })
            HostMode.setEnabled(ctx, false)
            assertTrue("host mode did not stop", waitUntil(10_000) { !HostMode.state.on && !HostService.running })
        }
    }

    @Test fun requestShowsTheApprovalDialog() {
        page().use { _ ->
            ins.waitForIdleSync()
            val st = startHost()
            // This app's own controller side asks to connect to its host, by
            // address with the temporary password: the owner is asked.
            val target = st.addresses.first()
            val pair: Future<String> = Executors.newSingleThreadExecutor().submit<String> { Remohopcore.pairWithPassword(target, st.password, "") }
            var approval: ApprovalActivity? = null
            assertTrue("no approval dialog", waitUntil(30_000) {
                ins.runOnMainSync {
                    approval = ActivityLifecycleMonitorRegistry.getInstance().getActivitiesInStage(Stage.RESUMED).filterIsInstance<ApprovalActivity>().firstOrNull()
                }
                approval?.dialog?.isShowing == true
            })
            val req = HostMode.state.requests.firstOrNull()
            assertNotNull("the request is not in the state", req)
            ins.runOnMainSync {
                val d = approval!!.dialog!!
                val warning = d.findViewById<TextView>(R.id.host_scam_warning)
                assertNotNull("no scam warning", warning)
                assertTrue(warning!!.isShown && warning.text.isNotEmpty())
                val control = d.findViewById<View>(R.id.host_req_control)
                assertNotNull("no control choice", control)
                // The accessibility service is off on a fresh emulator: control cannot be ticked.
                if (ControlService.instance == null) assertFalse(control!!.isEnabled)
                d.getButton(DialogInterface.BUTTON_NEGATIVE).performClick()
            }
            val out = JSONObject(pair.get())
            Log.i(TAG, "pairing after Deny: ${out.optString("code")}")
            assertFalse(out.optBoolean("ok"))
            assertTrue(waitUntil(5_000) { HostMode.state.requests.isEmpty() && HostMode.state.sessions.isEmpty() })
        }
    }

    /**
     * A device that cancels its request and asks again: the dialog that
     * says the first request no longer waits gives way to the second one.
     * Before, the stale dialog stayed in front and the second request went
     * unseen until the core refused it (round-2 phone test, 10:44:51Z).
     */
    @Test fun aNewRequestReplacesAStaleDialog() {
        page().use { _ ->
            ins.waitForIdleSync()
            val st = startHost()
            val target = st.addresses.first()
            val pool = Executors.newSingleThreadExecutor()
            val first: Future<String> = pool.submit<String> { Remohopcore.pairWithPassword(target, st.password, "") }
            var approval: ApprovalActivity? = null
            fun resumedApproval() = ins.runOnMainSync {
                approval = ActivityLifecycleMonitorRegistry.getInstance().getActivitiesInStage(Stage.RESUMED).filterIsInstance<ApprovalActivity>().firstOrNull()
            }
            assertTrue("no approval dialog", waitUntil(30_000) { resumedApproval(); approval?.dialog?.isShowing == true })
            val n1 = approval!!.showing
            // The device gives up: the dialog says the request no longer waits.
            Remohopcore.cancelPair()
            first.get()
            if (!waitUntil(15_000) { resumedApproval(); approval?.stale == true }) throw AssertionError(explain("the dialog did not say the request ended", approval))
            // It asks again: the new request's dialog, with Allow, in its place.
            val second: Future<String> = pool.submit<String> { Remohopcore.pairWithPassword(target, st.password, "") }
            if (!waitUntil(30_000) {
                resumedApproval()
                val a = approval
                a != null && a.showing != n1 && a.showing != 0 && !a.stale && a.dialog?.isShowing == true &&
                    a.dialog?.getButton(DialogInterface.BUTTON_POSITIVE)?.isShown == true
            }) throw AssertionError(explain("the second request got no dialog", approval))
            ins.runOnMainSync { approval!!.dialog!!.getButton(DialogInterface.BUTTON_NEGATIVE).performClick() }
            assertFalse(JSONObject(second.get()).optBoolean("ok"))
            assertTrue(waitUntil(5_000) { HostMode.state.requests.isEmpty() && HostMode.state.sessions.isEmpty() })
            pool.shutdown()
        }
    }

    /**
     * A dialog left saying its request no longer waits closes by itself:
     * one stayed in front until 关闭 was tapped (round-2 phone test,
     * finding 2).
     */
    @Test fun aStaleDialogClosesByItself() {
        page().use { _ ->
            ins.waitForIdleSync()
            var st = startHost()
            val pool = Executors.newSingleThreadExecutor()
            var approval: ApprovalActivity? = null
            fun resumedApproval() = ins.runOnMainSync {
                approval = ActivityLifecycleMonitorRegistry.getInstance().getActivitiesInStage(Stage.RESUMED).filterIsInstance<ApprovalActivity>().firstOrNull()
            }
            // Request 1 of a host, denied; then host mode off and on: the new
            // host's request 1 is a new request, not one answered already
            // (it was taken as answered, and its dialog closed without a word).
            val denied: Future<String> = pool.submit<String> { Remohopcore.pairWithPassword(st.addresses.first(), st.password, "") }
            assertTrue("no approval dialog", waitUntil(30_000) { resumedApproval(); approval?.dialog?.isShowing == true })
            val n0 = approval!!.showing
            ins.runOnMainSync { approval!!.dialog!!.getButton(DialogInterface.BUTTON_NEGATIVE).performClick() }
            assertFalse(JSONObject(denied.get()).optBoolean("ok"))
            ins.runOnMainSync { HostMode.setEnabled(ctx, false) }
            assertTrue("host mode did not stop", waitUntil(10_000) { !Remohopcore.hostRunning() && !HostMode.state.on })
            st = startHost()
            val first: Future<String> = pool.submit<String> { Remohopcore.pairWithPassword(st.addresses.first(), st.password, "") }
            assertTrue("no approval dialog after the restart", waitUntil(30_000) { resumedApproval(); approval?.dialog?.isShowing == true })
            Log.i(TAG, "request numbers: ${n0} before the restart, ${approval!!.showing} after")
            Remohopcore.cancelPair()
            first.get()
            if (!waitUntil(15_000) { resumedApproval(); approval?.stale == true }) throw AssertionError(explain("the dialog did not say the request ended", approval))
            val since = System.currentTimeMillis()
            if (!waitUntil(ApprovalActivity.STALE_CLOSE_MS + 10_000) { resumedApproval(); approval == null }) throw AssertionError(explain("the stale dialog stayed", approval))
            assertTrue("closed too soon, before it could be read", System.currentTimeMillis() - since >= ApprovalActivity.STALE_CLOSE_MS - 2_000)
            pool.shutdown()
        }
    }

    companion object {
        const val TAG = "RemoHopE2E"

        /**
         * A crash of the app process later in the run (in any test) is
         * logged under the tag the CI prints, so a "Process crashed" comes
         * with its stack.
         */
        @JvmStatic @BeforeClass fun logCrashes() {
            val previous = Thread.getDefaultUncaughtExceptionHandler()
            Thread.setDefaultUncaughtExceptionHandler { t, e ->
                Log.e(TAG, "process crash on thread ${t.name}: " + Log.getStackTraceString(e).lines().take(40).joinToString(" | "))
                previous?.uncaughtException(t, e)
            }
        }
    }
}
