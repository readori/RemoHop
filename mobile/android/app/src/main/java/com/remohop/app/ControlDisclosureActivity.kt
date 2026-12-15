package com.remohop.app

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.os.Bundle
import android.os.SystemClock
import android.view.Gravity
import android.view.MotionEvent
import android.view.ViewConfiguration
import android.view.ViewGroup
import android.widget.LinearLayout
import android.widget.TextView
import androidx.activity.OnBackPressedCallback
import androidx.appcompat.app.AppCompatActivity
import androidx.core.view.ViewCompat
import androidx.core.view.WindowCompat
import androidx.core.view.WindowInsetsCompat
import androidx.core.widget.NestedScrollView
import androidx.core.widget.TextViewCompat
import com.google.android.material.R as M

/** Opens the accessibility service disclosure. */
object ControlDisclosure {
    /** Why it opens (for the diagnostic log only). */
    enum class Reason { FIRST_OPEN, CARD, HOST_MODE_ON, ALLOW_CONTROL, REQUEST, ENABLED_WITHOUT_AGREEMENT }

    /**
     * Shows the disclosure over [a]. With [session], Agree also gives that
     * connected device control (Allow control on the This device page).
     */
    fun show(a: Activity, reason: Reason, session: Int = 0) {
        Diag.log("control: disclosure shown (${reason.name.lowercase()})")
        a.startActivity(Intent(a, ControlDisclosureActivity::class.java)
            .putExtra(ControlDisclosureActivity.EXTRA_SESSION, session))
    }
}

/**
 * The prominent disclosure Google Play's User Data policy asks of an app
 * that uses the AccessibilityService API without being an accessibility
 * tool, shown in the app before the service can be switched on: a full
 * screen of its own, titled for what it is, that says the app uses the API
 * and why, what the service does, what data it can read and that nothing
 * leaves the phone, when it acts and how to switch it off, with Agree and
 * No thanks.
 *
 * Only Agree is consent: it records the agreement ([ControlConsent]) and
 * only then opens the system's accessibility settings. No thanks, Back and
 * leaving the screen (Home, another app, the screen going off) are a
 * decline and change nothing.
 *
 * It opens by itself the first time the app is opened (Play wants it in the
 * normal use of the app, not behind a menu), from the This device page's
 * card (Turn on), from Allow control for a connected device, from a
 * request's Turn on control, the first time host mode is switched on (when
 * the app's first opening did not already show it), and as the app opens
 * when the service was switched on in the system settings without the
 * owner's agreement.
 *
 * History: Google Play rejected the app twice for "missing prominent
 * disclosure" (Dec 2026). The disclosure was then a dialog reachable only
 * deep in host mode, and its first version said the service reads nothing
 * on the screen, which the system's own "retrieve window content" contradicts.
 * A third rejection (1.0.6, Dec 9) came with the disclosure reachable from
 * Settings and host mode: from 1.0.7 it also opens on the app's first start.
 */
class ControlDisclosureActivity : AppCompatActivity() {
    private lateinit var ui: SettingsUi
    private var decided = false
    // Agree's guard (see AgreeGuard): read to the end, when the text last
    // moved, and the last press on Agree.
    private var readToEnd = false
    private lateinit var scroll: NestedScrollView
    private lateinit var yes: android.widget.Button
    private var lastScrollAt = 0L
    private var downAt = 0L
    private var downX = 0f
    private var downY = 0f
    private var moved = 0f

    override fun attachBaseContext(newBase: Context) {
        super.attachBaseContext(Lang.wrap(newBase))
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        Core.init(this)
        ui = SettingsUi(this)
        WindowCompat.setDecorFitsSystemWindows(window, false)
        WindowCompat.getInsetsController(window, window.decorView).apply {
            isAppearanceLightStatusBars = !ui.night
            isAppearanceLightNavigationBars = !ui.night
        }
        setTitle(R.string.hm_ax_title)
        val root = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setBackgroundColor(ui.color(M.attr.colorSurface))
        }
        val col = LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(ui.dp(24), ui.dp(24), ui.dp(24), ui.dp(24))
        }
        col.addView(TextView(this).apply {
            id = R.id.ax_disclosure_title
            text = getString(R.string.hm_ax_title)
            TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceHeadlineMedium))
            setTextColor(ui.color(M.attr.colorOnSurface))
            ViewCompat.setAccessibilityHeading(this, true)
        })
        paragraph(col, getString(R.string.hm_ax_intro), top = 16).id = R.id.ax_disclosure_intro
        for ((t, b) in listOf(
            R.string.hm_ax_what_t to R.string.hm_ax_what,
            R.string.hm_ax_data_t to R.string.hm_ax_data,
            R.string.hm_ax_use_t to R.string.hm_ax_use,
            R.string.hm_ax_when_t to R.string.hm_ax_when,
            R.string.hm_ax_off_t to R.string.hm_ax_off,
        )) {
            col.addView(TextView(this).apply {
                text = getString(t)
                TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceTitleLarge))
                setTextColor(ui.color(M.attr.colorOnSurface))
                ViewCompat.setAccessibilityHeading(this, true)
            }, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(24) })
            paragraph(col, getString(b), top = 8)
        }
        paragraph(col, getString(R.string.hm_ax_choice), top = 24)
        val scroll = NestedScrollView(this).apply { id = R.id.ax_disclosure_scroll; addView(col) }
        this.scroll = scroll
        root.addView(scroll, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f))
        // The two answers, always in view under the text.
        val bar = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setPadding(ui.dp(24), ui.dp(12), ui.dp(24), ui.dp(16))
            setBackgroundColor(ui.color(M.attr.colorSurfaceContainer))
        }
        val no = ui.button(getString(R.string.hm_ax_not_now), SettingsUi.ButtonStyle.OUTLINED).apply {
            id = R.id.ax_disclosure_decline
            setOnClickListener { decline("No thanks") }
        }
        val yes = ui.button(getString(R.string.hm_ax_read_on)).apply {
            id = R.id.ax_disclosure_agree
            setOnTouchListener { _, e -> trackPress(e); false }
            setOnClickListener { agreeTapped() }
        }
        this.yes = yes
        // No answer through an overlay drawn over this screen by another app.
        no.filterTouchesWhenObscured = true
        yes.filterTouchesWhenObscured = true
        scroll.setOnScrollChangeListener(NestedScrollView.OnScrollChangeListener { _, _, _, _, _ ->
            lastScrollAt = SystemClock.uptimeMillis()
            checkReadToEnd()
        })
        // Text that fits without scrolling has been read to the end.
        scroll.post { checkReadToEnd() }
        bar.addView(no, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f).apply { marginEnd = ui.dp(12) })
        bar.addView(yes, LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f))
        root.addView(bar, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        ViewCompat.setOnApplyWindowInsetsListener(root) { v, insets ->
            val b = insets.getInsets(WindowInsetsCompat.Type.systemBars() or WindowInsetsCompat.Type.displayCutout())
            v.setPadding(b.left, b.top, b.right, b.bottom)
            insets
        }
        setContentView(root)
        // Back is No thanks.
        onBackPressedDispatcher.addCallback(this, object : OnBackPressedCallback(true) {
            override fun handleOnBackPressed() = decline("Back")
        })
    }

    /** Shown again while it is up (singleTop): the newest caller's session counts. */
    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
    }

    private fun paragraph(col: LinearLayout, s: String, top: Int): TextView {
        val t = TextView(this).apply {
            text = s
            // Large, readable body text: the disclosure has no fine print.
            TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceBodyLarge))
            setTextColor(ui.color(M.attr.colorOnSurface))
            setLineSpacing(ui.dp(2).toFloat(), 1f)
        }
        col.addView(t, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(top) })
        return t
    }

    private fun checkReadToEnd() {
        if (readToEnd || scroll.canScrollVertically(1)) return
        readToEnd = true
        yes.text = getString(R.string.hm_ax_agree)
    }

    private fun trackPress(e: MotionEvent) {
        when (e.actionMasked) {
            MotionEvent.ACTION_DOWN -> { downAt = e.eventTime; downX = e.rawX; downY = e.rawY; moved = 0f }
            MotionEvent.ACTION_MOVE, MotionEvent.ACTION_UP ->
                moved = maxOf(moved, Math.hypot((e.rawX - downX).toDouble(), (e.rawY - downY).toDouble()).toFloat())
        }
    }

    /** A click on Agree: agreement only if it was a deliberate tap on the read disclosure (AgreeGuard). */
    private fun agreeTapped() {
        val now = SystemClock.uptimeMillis()
        val sinceScroll = if (lastScrollAt == 0L) Long.MAX_VALUE else now - lastScrollAt
        val press = if (downAt == 0L) 0L else now - downAt
        val vc = ViewConfiguration.get(this)
        val v = AgreeGuard.verdict(readToEnd, sinceScroll, moved, vc.scaledTouchSlop, press, ViewConfiguration.getLongPressTimeout().toLong())
        Diag.log("control: Agree pressed: ${v.name.lowercase()} (read to the end $readToEnd, ${if (sinceScroll == Long.MAX_VALUE) "no scroll" else "${sinceScroll} ms after scrolling"}, held ${press} ms, moved ${moved.toInt()} px)")
        // This press is used up. A click with no touch of its own (Switch
        // Access, an accessibility action) must not be judged by an earlier
        // press's hold or movement.
        downAt = 0L
        moved = 0f
        when (v) {
            AgreeGuard.Verdict.AGREE -> agree()
            // Not read yet: the button takes the owner on through the text.
            AgreeGuard.Verdict.READ_ON -> scroll.smoothScrollBy(0, scroll.height * 4 / 5)
            AgreeGuard.Verdict.IGNORE -> {}
        }
    }

    private fun agree() {
        if (decided) return
        decided = true
        ControlConsent.agree(this)
        val session = intent.getIntExtra(EXTRA_SESSION, 0)
        if (session != 0) HostMode.setControl(session, true)
        // Switched on already (from the system settings, before agreeing): nothing more to do there.
        if (!ControlService.enabledInSettings(this)) {
            Diag.log("control: opening the accessibility settings after Agree")
            ControlConsent.openSettingsToTurnOn(this)
        }
        setResult(Activity.RESULT_OK)
        finish()
    }

    private fun decline(how: String) {
        if (decided) return
        decided = true
        Diag.log("control: disclosure declined ($how)")
        setResult(Activity.RESULT_CANCELED)
        finish()
    }

    /** Leaving the screen without an answer (Home, another app, the screen going off) is a decline. */
    override fun onStop() {
        super.onStop()
        if (!isChangingConfigurations && !isFinishing) decline("left the screen")
    }

    /** For the instrumented tests. */
    val answered: Boolean get() = decided

    companion object {
        const val EXTRA_SESSION = "session"
    }
}
