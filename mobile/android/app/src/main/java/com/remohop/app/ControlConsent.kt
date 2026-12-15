package com.remohop.app

import android.app.Activity
import android.app.Application
import android.content.Context
import android.content.Intent
import android.os.Bundle
import android.provider.Settings
import androidx.core.content.edit
import java.text.DateFormat
import java.util.Date
import java.util.Locale
import java.util.TimeZone

/**
 * The owner's agreement to the accessibility service disclosure
 * ([ControlDisclosureActivity]): when they tapped Agree, kept in the app's
 * private storage on this phone only (never sent anywhere), shown on the
 * This device page ("Agreed on …") and withdrawn there.
 *
 * It is also the only way to the system's accessibility settings: to turn
 * the service on only after Agree ([openSettingsToTurnOn], called from the
 * disclosure's Agree), to turn it off at any time ([withdraw]). Nothing
 * else in the app opens them (ControlConsentTest checks the sources).
 *
 * The disclosure also comes up by itself the first time the app is opened
 * ([introduceOnFirstOpen]) and the first time host mode is switched on,
 * whichever comes first, unless the owner already agreed or switched the
 * service on.
 *
 * Without a recorded agreement the service does nothing even when it is
 * switched on (the owner switched it on straight from the system settings):
 * [ControlInjector] refuses input and the core is told control is not
 * available, and the disclosure shows the next time the app is opened.
 */
object ControlConsent {
    private const val PREFS = "control_consent"

    private lateinit var held: ConsentRecord
    private var installed = false

    /**
     * Whether the disclosure comes up by itself the first time the app is
     * opened. Google Play asks that a prominent disclosure appear in the
     * normal use of the app, without going into a menu or settings, so it
     * is the first thing a new user (and a reviewer) sees. Off only for
     * instrumented tests that open the main screen (RemoHopTestRunner).
     */
    @Volatile var introduceOnFirstOpen = true

    /** Once, from the Application: loads the record and asks on opening when the service is on without agreement. */
    fun install(app: Application) {
        if (installed) return
        installed = true
        val record = record(app)
        app.registerActivityLifecycleCallbacks(object : Application.ActivityLifecycleCallbacks {
            override fun onActivityResumed(a: Activity) {
                // The app's own screens only: not over the approval dialog or the disclosure itself.
                if (a !is MainActivity && a !is SettingsActivity) return
                val enabled = ControlService.enabledInSettings(a) || ControlService.instance != null
                if (record.askOnOpen(enabled)) {
                    Diag.log("control: the accessibility service is on without the owner's agreement; showing the disclosure")
                    ControlDisclosure.show(a, ControlDisclosure.Reason.ENABLED_WITHOUT_AGREEMENT)
                } else if (a is MainActivity && introduceOnFirstOpen && record.introduceOnFirstOpen(enabled)) {
                    ControlDisclosure.show(a, ControlDisclosure.Reason.FIRST_OPEN)
                }
            }
            override fun onActivityStarted(a: Activity) {}
            override fun onActivityStopped(a: Activity) {}
            override fun onActivityCreated(a: Activity, b: Bundle?) {}
            override fun onActivityPaused(a: Activity) {}
            override fun onActivitySaveInstanceState(a: Activity, b: Bundle) {}
            override fun onActivityDestroyed(a: Activity) {}
        })
    }

    private fun record(context: Context): ConsentRecord {
        if (!::held.isInitialized) {
            synchronized(this) {
                if (!::held.isInitialized) {
                    held = ConsentRecord(PrefsStore(context.applicationContext.getSharedPreferences(PREFS, Context.MODE_PRIVATE)))
                }
            }
        }
        return held
    }

    /** When the owner agreed (ms since the epoch), or 0. */
    fun agreedAt(context: Context): Long = record(context).agreedAt

    fun agreed(context: Context): Boolean = agreedAt(context) > 0

    /** The service is connected and the owner agreed: control can work. */
    fun ready(context: Context): Boolean = ControlService.instance != null && agreed(context)

    /** What the This device page shows. */
    fun state(context: Context): ControlPolicy.State =
        ControlPolicy.state(agreedAt(context), ControlService.enabledInSettings(context), ControlService.instance != null)

    /** Agree in the disclosure: records the time and tells the core control may be offered. */
    fun agree(context: Context) {
        record(context).agree(System.currentTimeMillis())
        Diag.log("control: the owner agreed to the accessibility service disclosure")
        HostMode.refresh()
    }

    /**
     * Whether the disclosure should come up as host mode is switched on:
     * only the first time, and only while the owner has neither agreed nor
     * switched the service on. Asking marks it done.
     */
    fun introduceOnHostModeOn(context: Context): Boolean =
        record(context).introduceOnHostModeOn(ControlService.enabledInSettings(context))

    /**
     * Opens the system's accessibility settings to switch the service on,
     * only once the owner agreed (the disclosure's Agree calls it).
     */
    fun openSettingsToTurnOn(context: Context): Boolean {
        if (!ControlPolicy.mayOpenSettings(ControlPolicy.Purpose.TURN_ON, agreedAt(context))) {
            Diag.log("control: refused to open the accessibility settings without the owner's agreement")
            return false
        }
        return openAccessibilitySettings(context)
    }

    /**
     * Withdraws the agreement: control ends at once (devices that control
     * the phone go back to viewing, and input is refused), the service
     * switches itself off when it is connected, and otherwise the system's
     * accessibility settings open so the owner can switch it off there.
     */
    fun withdraw(context: Context) {
        val r = record(context)
        r.withdraw()
        Diag.log("control: the owner withdrew the agreement")
        for (x in HostMode.state.sessions) if (x.control) HostMode.setControl(x.id, false)
        val svc = ControlService.instance
        if (svc != null) {
            svc.disableSelf()
            Diag.log("control: the accessibility service switched itself off")
        } else if (ControlService.enabledInSettings(context)) {
            openAccessibilitySettings(context)
        }
        HostMode.refresh()
    }

    /** The service is on without agreement and the owner wants it off: the settings, where they switch it off. */
    fun openSettingsToTurnOff(context: Context) {
        val svc = ControlService.instance
        if (svc != null) {
            svc.disableSelf()
            Diag.log("control: the accessibility service switched itself off")
            HostMode.refresh()
        } else {
            openAccessibilitySettings(context)
        }
    }

    /** "Agreed on …" in the app's language. */
    fun agreedText(context: Context, at: Long): String = context.getString(R.string.hm_ax_agreed_on,
        ControlPolicy.formatDate(at, context.resources.configuration.locales[0] ?: Locale.getDefault(), TimeZone.getDefault()))

    /** For tests on a device: forgets the agreement and that the first-time disclosure was shown. */
    @androidx.annotation.VisibleForTesting
    fun resetForTest(context: Context) = record(context).reset()
}

/** The system's accessibility settings. Private to this file: [ControlConsent] guards every way here. */
private fun openAccessibilitySettings(context: Context): Boolean {
    val i = Intent(Settings.ACTION_ACCESSIBILITY_SETTINGS).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
    return try {
        context.startActivity(i)
        true
    } catch (e: Exception) {
        Diag.log("control: accessibility settings did not open: ${e.javaClass.simpleName}")
        false
    }
}

/** Where [ConsentRecord] keeps its values (SharedPreferences on the phone, a map in tests). */
interface ConsentStore {
    fun getLong(key: String): Long
    fun putLong(key: String, value: Long)
    fun getBoolean(key: String): Boolean
    fun putBoolean(key: String, value: Boolean)
    fun remove(key: String)
}

private class PrefsStore(private val p: android.content.SharedPreferences) : ConsentStore {
    override fun getLong(key: String) = p.getLong(key, 0L)
    override fun putLong(key: String, value: Long) = p.edit { putLong(key, value) }
    override fun getBoolean(key: String) = p.getBoolean(key, false)
    override fun putBoolean(key: String, value: Boolean) = p.edit { putBoolean(key, value) }
    override fun remove(key: String) = p.edit { remove(key) }
}

/**
 * The agreement and the first-time disclosure, over a [ConsentStore].
 * Pure Kotlin: unit-tested. The agreement is read once and then held in
 * memory, since input checks it for every event.
 */
class ConsentRecord(private val store: ConsentStore) {
    @Volatile var agreedAt: Long = store.getLong(KEY_AGREED_AT)
        private set

    /** The disclosure was shown in this process because the service was on without agreement. */
    @Volatile private var askedThisRun = false

    fun agree(now: Long) {
        agreedAt = now
        store.putLong(KEY_AGREED_AT, now)
        // Agreeing is also having seen the disclosure.
        store.putBoolean(KEY_INTRO_SHOWN, true)
    }

    fun withdraw() {
        agreedAt = 0
        store.remove(KEY_AGREED_AT)
        // Not asked again in this process: the owner just said no.
        askedThisRun = true
    }

    /** See [ControlConsent.introduceOnHostModeOn]. */
    fun introduceOnHostModeOn(enabledInSettings: Boolean): Boolean = introduce(enabledInSettings)

    /**
     * The first time the app is opened: the same one-time introduction as
     * when host mode is first switched on, so whichever comes first shows
     * it and the other does not show it again.
     */
    fun introduceOnFirstOpen(enabledInSettings: Boolean): Boolean = introduce(enabledInSettings)

    private fun introduce(enabledInSettings: Boolean): Boolean {
        val shown = store.getBoolean(KEY_INTRO_SHOWN)
        if (!ControlPolicy.introduceOnHostModeOn(shown, agreedAt, enabledInSettings)) return false
        store.putBoolean(KEY_INTRO_SHOWN, true)
        return true
    }

    /** Whether to show the disclosure as the app opens; once per process, so No thanks does not bring it back at once. */
    fun askOnOpen(enabledInSettings: Boolean): Boolean {
        if (!ControlPolicy.askOnOpen(agreedAt, enabledInSettings, askedThisRun)) return false
        askedThisRun = true
        return true
    }

    fun reset() {
        agreedAt = 0
        askedThisRun = false
        store.remove(KEY_AGREED_AT)
        store.remove(KEY_INTRO_SHOWN)
    }

    companion object {
        const val KEY_AGREED_AT = "agreed_at"
        const val KEY_INTRO_SHOWN = "intro_shown"
    }
}

/** The decisions about the accessibility service. Pure Kotlin: unit-tested. */
object ControlPolicy {
    /** The service as the This device page shows it. */
    enum class State {
        /** Not switched on (agreed or not). */
        OFF,
        /** Agreed and switched on; the system has not connected it yet. */
        STARTING,
        /** Agreed, switched on and connected: control works. */
        ON,
        /** Switched on in the system settings, but the owner never agreed: RemoHop does not use it. */
        ON_WITHOUT_AGREEMENT,
    }

    fun state(agreedAt: Long, enabledInSettings: Boolean, connected: Boolean): State = when {
        !enabledInSettings && !connected -> State.OFF
        agreedAt <= 0 -> State.ON_WITHOUT_AGREEMENT
        connected -> State.ON
        else -> State.STARTING
    }

    /** Input is performed only with a recorded agreement. */
    fun mayAct(agreedAt: Long): Boolean = agreedAt > 0

    enum class Purpose { TURN_ON, TURN_OFF }

    /** The accessibility settings open to turn the service on only after Agree; to turn it off, always. */
    fun mayOpenSettings(purpose: Purpose, agreedAt: Long): Boolean = purpose == Purpose.TURN_OFF || agreedAt > 0

    /** The first time the app opens or host mode is switched on, the disclosure comes up unless the owner already decided. */
    fun introduceOnHostModeOn(shownBefore: Boolean, agreedAt: Long, enabledInSettings: Boolean): Boolean =
        !shownBefore && agreedAt <= 0 && !enabledInSettings

    /** The service is on without agreement: the disclosure as the app opens, once per process. */
    fun askOnOpen(agreedAt: Long, enabledInSettings: Boolean, askedThisRun: Boolean): Boolean =
        agreedAt <= 0 && enabledInSettings && !askedThisRun

    /**
     * Why the phone cannot be controlled now, for the core (and through it
     * the controller); "" when it can.
     */
    fun unavailable(agreedAt: Long, enabledInSettings: Boolean, connected: Boolean): String = when (state(agreedAt, enabledInSettings, connected)) {
        State.ON -> ""
        State.STARTING -> "the phone's control service is starting"
        State.ON_WITHOUT_AGREEMENT -> "the phone's owner has not agreed to RemoHop's use of its accessibility service, so it can only be viewed"
        State.OFF -> "the phone's owner has not switched on RemoHop's accessibility service, so it can only be viewed"
    }

    /** The date and time of an agreement, as the card shows it. */
    fun formatDate(at: Long, locale: Locale, zone: TimeZone): String =
        DateFormat.getDateTimeInstance(DateFormat.MEDIUM, DateFormat.SHORT, locale).apply { timeZone = zone }.format(Date(at))
}

/**
 * When a tap on the disclosure's Agree counts as the owner's agreement.
 * Pure Kotlin: unit-tested.
 *
 * Agreement must be a deliberate tap. In a test on the owner's phone,
 * agreement was once recorded during a run of swipes up through the
 * disclosure with no tap on Agree: a swipe that starts or ends on the
 * button, which stays in view under the text, can reach it as a click. So
 * Agree counts only:
 * - once the owner has scrolled to the end of the disclosure (until then
 *   the button scrolls the text on instead of agreeing);
 * - for a tap that stayed within the touch slop and was not held as a
 *   long press;
 * - not at the tail of a scroll: some time after the text last moved.
 */
object AgreeGuard {
    /** How long after the text last scrolled a tap on Agree is not taken. */
    const val AFTER_SCROLL_MS = 500L

    enum class Verdict { AGREE, READ_ON, IGNORE }

    fun verdict(readToEnd: Boolean, msSinceScroll: Long, movedPx: Float, slopPx: Int, pressMs: Long, longPressMs: Long): Verdict = when {
        movedPx > slopPx || pressMs >= longPressMs -> Verdict.IGNORE
        msSinceScroll < AFTER_SCROLL_MS -> Verdict.IGNORE
        !readToEnd -> Verdict.READ_ON
        else -> Verdict.AGREE
    }
}

