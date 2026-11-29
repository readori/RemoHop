package com.remohop.app

import android.content.Context
import android.content.DialogInterface
import android.content.Intent
import android.content.res.ColorStateList
import android.media.projection.MediaProjectionConfig
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.view.View
import android.view.ViewGroup
import android.widget.LinearLayout
import android.widget.TextView
import android.widget.Toast
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AlertDialog
import androidx.appcompat.app.AppCompatActivity
import androidx.core.widget.TextViewCompat
import com.google.android.material.checkbox.MaterialCheckBox
import com.google.android.material.dialog.MaterialAlertDialogBuilder
import com.google.android.material.shape.MaterialShapeDrawable
import com.google.android.material.shape.ShapeAppearanceModel
import com.google.android.material.R as M

/**
 * The approval dialog for a connection request to this phone (or a
 * connected device's request for control), like the desktop app's: who
 * asks (name, key fingerprint, address, a "new device" mark), the scam
 * warning, what the device may do (it sees the screen; control is a tick,
 * possible only while the accessibility service is on, and ticked already
 * for a device that had control earlier in this sharing), Allow and Deny,
 * and the countdown after which the core refuses by itself. The countdown
 * follows the core's own deadline for the request, ticking here between
 * two states; when it runs out the dialog says the request has expired,
 * and nothing it would have started (screen sharing) starts.
 *
 * Allowing a login starts the screen sharing first: Android asks the owner
 * for consent to capture the screen (every sharing, as Android 14
 * requires); refused, the request is denied. While that prompt is up the
 * core holds the request a little longer (HostMode.hold).
 *
 * Opened with [EXTRA_ALLOW] (the notification's Allow, offered only for a
 * device allowed earlier in this sharing), it allows at once, with the
 * control the device had, and shows only the screen sharing prompt.
 */
class ApprovalActivity : AppCompatActivity() {
    private var n = 0
    @androidx.annotation.VisibleForTesting internal var dialog: AlertDialog? = null
    private var left: TextView? = null
    private var control: MaterialCheckBox? = null
    private var controlNote: View? = null
    private var mayText: View? = null
    private var answered = false
    private var pendingControl = false
    private var consentShowing = false
    /** The request no longer waits and the dialog says so. */
    private var over = false
    private lateinit var ui: SettingsUi
    private val main = Handler(Looper.getMainLooper())
    /** Closes a dialog left saying its request no longer waits (finding 2 of
     *  the round-2 phone test: one stayed until 关闭 was tapped). */
    private val closeStale = Runnable { if (stale) { Diag.log("host mode: closing a dialog whose request ended"); finish() } }
    private val ticker = object : Runnable {
        override fun run() {
            tick()
            if (!over && !answered) main.postDelayed(this, TICK_MS)
        }
    }

    /** The request this dialog is for (0 before it shows one). */
    val showing: Int get() = n

    /** For the instrumented tests' failure output. */
    val debugState: String get() = "n=$n over=$over answered=$answered consent=$consentShowing finishing=$isFinishing dialog=${dialog?.isShowing}"

    private val listener: (HostState) -> Unit = { s -> onState(s) }

    private val consent = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { r ->
        consentShowing = false
        val data = r.data
        if (r.resultCode == RESULT_OK && data != null) {
            if (stillWaiting()) {
                Diag.log("screen: the owner allowed screen capture")
                HostService.project(this, r.resultCode, data)
                decide(true, pendingControl)
            } else {
                // Too late: the device was refused meanwhile. Nothing is shared.
                Diag.log("screen: the owner allowed screen capture after the request had expired; nothing is shared")
                showOver()
            }
        } else {
            Diag.log("screen: the owner did not allow screen capture")
            Toast.makeText(this, R.string.hm_consent_denied, Toast.LENGTH_LONG).show()
            decide(false, false)
        }
    }

    override fun attachBaseContext(newBase: Context) {
        super.attachBaseContext(Lang.wrap(newBase))
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        Core.init(this)
        ui = SettingsUi(this)
        n = savedInstanceState?.getInt(EXTRA_N) ?: intent.getIntExtra(EXTRA_N, 0)
        val r = HostMode.request(n)
        if (r == null || HostMode.gone(n)) {
            if (!HostMode.answeredHere(n)) Toast.makeText(this, goneText(r), Toast.LENGTH_SHORT).show()
            finish()
            return
        }
        current = java.lang.ref.WeakReference(this)
        if (savedInstanceState == null && intent.getBooleanExtra(EXTRA_ALLOW, false) && r.allowFromNotification) {
            // The notification's Allow: no dialog, only the screen sharing prompt if one is needed.
            Diag.log("host mode: allowed from the notification")
            show(r, visible = false)
            HostMode.listen(listener)
            allow(r, r.control && ControlService.instance != null)
            return
        }
        show(r)
        HostMode.listen(listener)
    }

    /**
     * The notification of another request, tapped while this dialog is up
     * (singleTop delivers it here): a dialog whose request no longer waits
     * shows that one instead. One still waiting stays; [next] opens the
     * other when it is answered.
     */
    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        val m = intent.getIntExtra(EXTRA_N, 0)
        if (m != 0 && m != n && stale) replaceWith(m)
    }

    /** The dialog only says its request no longer waits (Close): a new request may take its place. */
    val stale: Boolean get() = over && !answered && !consentShowing

    /**
     * Shows request [m] in place of this dialog's, which no longer waits.
     * Before, the expired dialog stayed in front, and HostMode opened no
     * dialog over it: the next request from the same device went unseen
     * until the core refused it.
     */
    fun replaceWith(m: Int) {
        val r = HostMode.request(m)
        if (r == null || HostMode.gone(m) || HostMode.answeredHere(m)) return
        Diag.log("host mode: a new request replaces the dialog of one that no longer waits")
        main.removeCallbacks(ticker)
        main.removeCallbacks(closeStale)
        dialog?.setOnDismissListener(null)
        dialog?.dismiss()
        dialog = null
        left = null; control = null; controlNote = null; mayText = null
        answered = false; over = false; pendingControl = false
        n = m
        setIntent(intent(this, m))
        show(r)
    }

    override fun onSaveInstanceState(outState: Bundle) {
        super.onSaveInstanceState(outState)
        outState.putInt(EXTRA_N, n)
    }

    override fun onResume() {
        super.onResume()
        // Back from the accessibility settings: control may be possible now.
        refreshControl()
    }

    override fun onDestroy() {
        main.removeCallbacks(ticker)
        main.removeCallbacks(closeStale)
        HostMode.unlisten(listener)
        dialog?.setOnDismissListener(null)
        dialog?.dismiss()
        if (current?.get() === this) current = null
        super.onDestroy()
    }

    /** What the owner is told of a request that no longer waits: expired, or just gone. */
    private fun goneText(r: HostRequest?): Int =
        if (r == null || r.expired(System.currentTimeMillis())) R.string.hm_req_expired else R.string.hm_req_gone

    /** [visible] false: built but not shown (the notification's Allow); it shows if the request expires meanwhile. */
    private fun show(r: HostRequest, visible: Boolean = true) {
        lastKnown = r
        val who = r.label.ifEmpty { getString(R.string.hm_unknown_device) }
        val (scroll, col) = ui.page()
        scroll.setBackgroundColor(android.graphics.Color.TRANSPARENT)
        col.setPadding(ui.dp(24), ui.dp(4), ui.dp(24), ui.dp(8))
        // Allowed earlier in this sharing, new, or known device.
        val (badge, tone) = when {
            r.returning -> R.string.hm_req_returning to SettingsUi.Tone.PRIMARY
            r.firstSeen -> R.string.hm_req_new to SettingsUi.Tone.ERROR
            else -> R.string.hm_req_known to SettingsUi.Tone.PRIMARY
        }
        col.addView(ui.badge(getString(badge), tone),
            LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        detail(col, R.string.hm_req_device, who)
        detail(col, R.string.hm_req_key, AppInfo.shortFingerprint(r.identity))
        if (r.from.isNotEmpty()) detail(col, R.string.hm_req_from, r.from)
        // The scam warning: always shown.
        col.addView(TextView(this).apply {
            text = getString(R.string.hm_req_scam)
            TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceBodyMedium))
            setTextColor(ui.color(M.attr.colorOnErrorContainer))
            setPadding(ui.dp(12), ui.dp(10), ui.dp(12), ui.dp(10))
            background = MaterialShapeDrawable(ShapeAppearanceModel.builder().setAllCornerSizes(ui.dp(12).toFloat()).build()).apply {
                fillColor = ColorStateList.valueOf(ui.color(M.attr.colorErrorContainer))
            }
            id = R.id.host_scam_warning
        }, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(12) })
        val offered = HostMode.state.controlOffered
        if (!r.isAccess) {
            mayText = body(getString(R.string.hm_req_may)).also {
                col.addView(it, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(12) })
            }
            if (offered) {
                control = MaterialCheckBox(this).apply {
                    text = getString(R.string.hm_req_control)
                    id = R.id.host_req_control
                    // A device that had control earlier in this sharing gets it again unless unticked.
                    isChecked = r.control
                }
                col.addView(control)
            }
        }
        // Control needs the accessibility service: a short note and a way to turn it on.
        val note = LinearLayout(this).apply { orientation = LinearLayout.VERTICAL }
        note.addView(body(getString(R.string.hm_req_control_off)))
        note.addView(ui.button(getString(R.string.hm_req_enable_control), SettingsUi.ButtonStyle.OUTLINED).apply {
            setOnClickListener { ControlDisclosure.show(this@ApprovalActivity) }
        }, LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(4) })
        if (offered) {
            col.addView(note)
            controlNote = note
        }
        left = body(getString(R.string.hm_req_left, r.secondsLeft(System.currentTimeMillis()))).also {
            col.addView(it, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(8) })
        }
        refreshControl()
        val d = MaterialAlertDialogBuilder(this)
            .setTitle(getString(if (r.isAccess) R.string.hm_req_title_access else R.string.hm_req_title, who))
            .setView(scroll)
            .setCancelable(false)
            .setNegativeButton(R.string.hm_deny) { _, _ -> decide(false, false) }
            // Its click is set below, so that a request that expired keeps the dialog to say so.
            .setPositiveButton(R.string.hm_allow_btn, null)
            .setOnDismissListener { if (!answered && !consentShowing) finish() }
            .create()
        dialog = d
        if (visible) showDialog()
        main.post(ticker)
    }

    /** Shows the built dialog and wires Allow. */
    private fun showDialog() {
        val d = dialog ?: return
        if (d.isShowing || isFinishing) return
        d.show()
        d.getButton(DialogInterface.BUTTON_POSITIVE)?.setOnClickListener { HostMode.request(n)?.let { allow(it) } ?: showOver() }
    }

    private fun detail(col: LinearLayout, label: Int, value: String) {
        val row = LinearLayout(this).apply { orientation = LinearLayout.HORIZONTAL }
        row.addView(body(getString(label)).apply { minWidth = ui.dp(72) })
        row.addView(TextView(this).apply {
            text = value
            TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceBodyMedium))
            setTextColor(ui.color(M.attr.colorOnSurface))
            setTextIsSelectable(true)
        }, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        col.addView(row, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(8) })
    }

    private fun body(s: String) = TextView(this).apply {
        text = s
        TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceBodyMedium))
        setTextColor(ui.color(M.attr.colorOnSurfaceVariant))
    }

    private fun refreshControl() {
        val on = ControlService.instance != null
        // Off for a moment (the service restarting): the tick stays as the owner left it.
        control?.isEnabled = on
        controlNote?.shown(!on && !over)
    }

    private fun onState(s: HostState) {
        if (answered || over) return
        refreshControl()
        tick()
    }

    /** The countdown, from the request's deadline; a request that no longer waits ends the dialog. */
    private fun tick() {
        if (answered || over) return
        val now = System.currentTimeMillis()
        val r = HostMode.request(n)
        if (r == null || HostMode.gone(n, now)) {
            if (HostMode.answeredHere(n)) {
                // Answered elsewhere (the notification's Deny).
                if (!consentShowing) finish()
            } else if (!consentShowing) showOver()
            // With the screen sharing prompt up, its result says it (consent).
            return
        }
        left?.text = getString(R.string.hm_req_left, r.secondsLeft(now))
    }

    /** The core's own word: the request still waits. */
    private fun stillWaiting(): Boolean = !HostMode.gone(n) && HostMode.leftMillis(n) > 0

    /**
     * The request no longer waits: the dialog says it expired (or is gone)
     * and offers only Close. Nothing is allowed or shared any more.
     */
    private fun showOver() {
        if (over || answered) return
        // Another request already waits (the same device asking again, say): show that one.
        val other = HostMode.state.requests.firstOrNull { it.n != n && !HostMode.gone(it.n) && !HostMode.answeredHere(it.n) }
        if (other != null && !consentShowing) { replaceWith(other.n); return }
        over = true
        main.removeCallbacks(ticker)
        Diag.log("host mode: the request ended while its dialog was open; the dialog says so")
        val d = dialog
        if (d == null) { finish(); return }
        if (!d.isShowing) showDialog()
        left?.apply {
            text = getString(goneText(HostMode.request(n) ?: lastKnown))
            setTextColor(ui.color(M.attr.colorError))
        }
        control?.shown(false)
        controlNote?.shown(false)
        mayText?.shown(false)
        d.getButton(DialogInterface.BUTTON_POSITIVE)?.shown(false)
        d.getButton(DialogInterface.BUTTON_NEGATIVE)?.apply {
            setText(R.string.hm_close)
            setOnClickListener { finish() }
        }
        main.removeCallbacks(closeStale)
        main.postDelayed(closeStale, STALE_CLOSE_MS)
    }

    /** The request as last shown, for the words once it is gone. */
    private var lastKnown: HostRequest? = null

    private fun allow(r: HostRequest, preset: Boolean? = null) {
        lastKnown = r
        if (!stillWaiting()) { showOver(); return }
        val withControl = preset ?: (control?.isChecked == true && ControlService.instance != null)
        if (r.isAccess || ScreenCapture.active) {
            decide(true, withControl)
            return
        }
        pendingControl = withControl
        // Android's prompt follows: the core waits a little longer meanwhile.
        HostMode.hold(n)
        val mpm = getSystemService(MediaProjectionManager::class.java)
        if (mpm == null) { decide(false, false); return }
        // The whole screen (Android 14 otherwise offers a single app).
        val i = if (Build.VERSION.SDK_INT >= 34) mpm.createScreenCaptureIntent(MediaProjectionConfig.createConfigForDefaultDisplay())
        else mpm.createScreenCaptureIntent()
        consentShowing = true
        consent.launch(i)
    }

    private fun decide(allow: Boolean, withControl: Boolean) {
        answered = true
        consentShowing = false
        main.removeCallbacks(ticker)
        HostMode.decide(n, allow, withControl) { err ->
            if (err != null && allow) Toast.makeText(applicationContext, goneText(lastKnown), Toast.LENGTH_SHORT).show()
            next()
        }
    }

    /** The next request still waiting, if any, else done. */
    private fun next() {
        val other = HostMode.state.requests.firstOrNull { it.n != n && !HostMode.gone(it.n) && !HostMode.answeredHere(it.n) }
        if (other != null && !isFinishing) startActivity(intent(this, other.n))
        finish()
    }

    companion object {
        const val EXTRA_N = "request"
        /** The notification's Allow ([HostRequest.allowFromNotification]). */
        const val EXTRA_ALLOW = "allow"
        private const val TICK_MS = 250L
        /** How long a dialog says its request ended before closing by itself. */
        const val STALE_CLOSE_MS = 15_000L

        /** The dialog alive now, if any (HostMode opens no second one over it). */
        @Volatile var current: java.lang.ref.WeakReference<ApprovalActivity>? = null

        fun intent(context: Context, n: Int): Intent = Intent(context, ApprovalActivity::class.java)
            .putExtra(EXTRA_N, n)
            .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
            // One dialog per request; the data makes the pending intents distinct.
            .setData(android.net.Uri.parse("remohop-request:$n"))
    }
}
