package com.remohop.app

import android.app.Activity
import android.app.Application
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.PackageManager
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import androidx.core.app.NotificationCompat
import com.remohop.app.core.remohopcore.HostListener
import com.remohop.app.core.remohopcore.Remohopcore
import java.lang.ref.WeakReference
import java.util.Collections
import java.util.concurrent.CopyOnWriteArraySet
import java.util.concurrent.Executors

/**
 * Host mode on the app side: this phone can be viewed, and with its owner's
 * consent controlled, from other RemoHop devices (internal/mobile/host.go).
 *
 * Process wide, like the core. It hands the core the native screen
 * ([ScreenCapture]) and input ([ControlInjector]), keeps the latest state
 * for the screens ([state], [listen]), shows every incoming request as the
 * approval dialog ([ApprovalActivity]) when the app is in front (and again
 * whenever the app comes to the front while one waits) and as a
 * high-priority notification otherwise, and runs [HostService] while host
 * mode is on (it keeps the process reachable in the background and holds
 * the screen capture while someone watches, and with unattended access
 * while nobody does: [HostSharing]).
 *
 * A request reaches the app twice: at once as itself (the core's
 * HostRequest), and in the next state, a moment later. The dialog opens
 * from the first, so it must not take a state that does not list the
 * request yet for one that no longer waits: a request is gone only when a
 * state that listed it no longer does, or its deadline has passed
 * ([gone]).
 *
 * Host mode is never on by itself: the owner switches it on, and it is off
 * again whenever the process starts.
 */
object HostMode : HostListener {
    private val main = Handler(Looper.getMainLooper())
    private val bg = Executors.newSingleThreadExecutor()
    private val listeners = CopyOnWriteArraySet<(HostState) -> Unit>()
    private lateinit var app: Context
    @Volatile private var installed = false

    /** The latest state (main thread or not: it is replaced whole). */
    @Volatile var state: HostState = HostState.OFF
        private set

    /** Requests a dialog or notification was shown for, by number (main thread). */
    private val announced = HashSet<Int>()

    /** Requests as the core announced them, or as a state last listed them (main thread). */
    private val known = HashMap<Int, HostRequest>()

    /** Requests some state listed (main thread). */
    private val listed = HashSet<Int>()

    /** Requests the owner answered on this phone (the dialog or the notification). */
    private val answered: MutableSet<Int> = Collections.synchronizedSet(HashSet())

    /** Activities of the app in front (started and not stopped). */
    @Volatile private var visible = 0

    /** The app's activity in front (resumed), to open the dialog from. */
    private var resumed: WeakReference<Activity>? = null

    /** Once, from the Application: wires the core to the native side. */
    fun install(application: Application) {
        if (installed) return
        installed = true
        app = application
        application.registerActivityLifecycleCallbacks(object : Application.ActivityLifecycleCallbacks {
            override fun onActivityStarted(a: Activity) { visible++ }
            override fun onActivityStopped(a: Activity) { visible = maxOf(0, visible - 1) }
            override fun onActivityCreated(a: Activity, b: Bundle?) {}
            override fun onActivityResumed(a: Activity) {
                resumed = WeakReference(a)
                // Back in front (or unlocked) while a request waits: its dialog.
                if (a !is ApprovalActivity) main.post { showWaiting(a) }
            }
            override fun onActivityPaused(a: Activity) { if (resumed?.get() === a) resumed = null }
            override fun onActivitySaveInstanceState(a: Activity, b: Bundle) {}
            override fun onActivityDestroyed(a: Activity) {}
        })
        runCatching {
            Remohopcore.setHostListener(this)
            Remohopcore.setScreenSource(ScreenCapture)
            Remohopcore.setInputInjector(ControlInjector(application))
            // Nothing is shared yet: a device allowed earlier is asked again.
            Remohopcore.setHostScreenSharing(false)
        }.onFailure { Diag.log("host mode: the core could not be wired: ${it.javaClass.simpleName}") }
        createChannels(application)
    }

    /** Calls [l] on the main thread with every new state (and now with the current one). */
    fun listen(l: (HostState) -> Unit) {
        listeners += l
        main.post { l(state) }
    }

    fun unlisten(l: (HostState) -> Unit) { listeners -= l }

    /** Switches host mode on or off; the outcome arrives as a new state. */
    fun setEnabled(context: Context, on: Boolean) {
        val ctx = context.applicationContext
        bg.execute {
            if (on) {
                Diag.log("host mode: switched on")
                runCatching { Remohopcore.startHost() }.onFailure { Diag.log("host mode: could not start: ${it.message?.take(200)}") }
                if (Remohopcore.hostRunning()) main.post { HostService.start(ctx) }
            } else {
                Diag.log("host mode: switched off")
                Remohopcore.stopHost()
                // HostService stops itself when it sees host mode off: stopping
                // it from here could come before it entered the foreground,
                // which Android punishes by ending the app.
            }
            refresh()
        }
    }

    /** Asks the core for the state again (after something native changed, e.g. the accessibility service). */
    fun refresh() {
        bg.execute { runCatching { Remohopcore.hostStateJSON() }.getOrNull()?.let { hostChanged(it) } }
    }

    /** Sets how long an allowed device may come back without asking ([HostReadmit]); it applies at once. */
    fun setReadmit(minutes: Int) = bg.execute {
        val err = runCatching { Remohopcore.setHostReadmit(minutes.toLong()) }.exceptionOrNull()
        Diag.log(if (err != null) "host mode: reconnect setting not saved" else "host mode: reconnect without asking for ${if (minutes == HostReadmit.ALWAYS) "always" else "$minutes min"}")
        refresh()
    }

    fun regenerate() = bg.execute {
        runCatching { Remohopcore.regenerateHostPassword() }
        refresh()
    }

    /**
     * Sets the owner's own password, kept across starts ("" goes back to a
     * new temporary password at every start); it applies at once when host
     * mode is on. [done] gets the core's refusal (a weak password) on the
     * main thread, or null.
     */
    fun setOwnPassword(password: String, done: (String?) -> Unit) = bg.execute {
        val err = runCatching { Remohopcore.setHostFixedPassword(password) }.exceptionOrNull()
        Diag.log(when {
            err != null -> "host mode: password setting not saved"
            password.isEmpty() -> "host mode: temporary password chosen"
            else -> "host mode: own password chosen"
        })
        refresh()
        main.post { done(err?.let { it.message?.takeIf { m -> m.isNotBlank() } ?: it.javaClass.simpleName }) }
    }

    /** Ends session [id], or every session with 0. */
    fun disconnect(id: Int) = bg.execute {
        runCatching { Remohopcore.disconnectHostSession(id.toLong()) }
        Diag.log("host mode: disconnected ${if (id == 0) "every session" else "a session"} on the phone")
        refresh()
    }

    /**
     * The system ended the screen sharing by itself (the status bar's stop,
     * the phone locking, another app sharing its screen): every session
     * ends. Unattended, the allowed devices stay allowed and are asked until
     * the owner shares the screen again; otherwise they are forgotten, as
     * with [disconnect] of 0 (the core decides: HostSharingEnded).
     */
    fun sharingEnded() = bg.execute {
        runCatching { Remohopcore.hostSharingEnded() }
        Diag.log("host mode: the system ended the screen sharing; every session ends")
        refresh()
    }

    fun setControl(id: Int, control: Boolean) = bg.execute {
        runCatching { Remohopcore.setHostSessionControl(id.toLong(), control) }
        refresh()
    }

    /** Answers request [n]; [done] gets the error text on the main thread, or null. */
    fun decide(n: Int, allow: Boolean, control: Boolean, done: (String?) -> Unit = {}) {
        answered += n
        bg.execute {
            val err = runCatching { Remohopcore.decideHostRequest(n.toLong(), allow, control) }.exceptionOrNull()
            Diag.log("host mode: request ${if (allow) "allowed" else "denied"}${if (allow && control) " with control" else ""}" +
                if (err != null) ", but it was no longer waiting" else "")
            cancelRequestNotification(n)
            refresh()
            main.post { done(err?.message) }
        }
    }

    /**
     * The owner started to allow request [n] and Android's screen sharing
     * prompt follows: the core lets it wait a little longer.
     */
    fun hold(n: Int) = bg.execute {
        runCatching { Remohopcore.holdHostRequest(n.toLong()) }
        refresh()
    }

    /** How long request [n] still waits, in ms, asked of the core itself; 0 when it no longer does. */
    fun leftMillis(n: Int): Long = runCatching { Remohopcore.hostRequestLeftMillis(n.toLong()) }.getOrDefault(0L)

    /** Tells the core whether the screen is shared now ([ScreenCapture]). */
    fun screenShared(on: Boolean) {
        runCatching { Remohopcore.setHostScreenSharing(on) }
    }

    /** Request [n] as last known: listed in the state, or announced and not yet listed (main thread). */
    fun request(n: Int): HostRequest? = state.requests.firstOrNull { it.n == n } ?: known[n]?.takeIf { !gone(n) }

    /**
     * Whether request [n] no longer waits (main thread): a state that listed
     * it no longer does, or its deadline has passed.
     */
    fun gone(n: Int, now: Long = System.currentTimeMillis()): Boolean {
        state.requests.firstOrNull { it.n == n }?.let { return it.expired(now) }
        val r = known[n] ?: return true
        return n in listed || r.expired(now)
    }

    /** The owner answered request [n] here (the dialog, the notification's Deny). */
    fun answeredHere(n: Int): Boolean = n in answered

    // ---- HostListener (core threads) ----

    override fun hostChanged(json: String) {
        val s = HostState.parse(json)
        main.post {
            if (s.on != state.on) newHost()
            state = s
            for (r in s.requests) { known[r.n] = r; listed += r.n }
            // Requests that are no longer waiting lose their notification.
            for (n in known.keys.toList()) if (gone(n)) {
                known -= n; listed -= n
                if (announced.remove(n)) cancelRequestNotification(n)
            }
            for (l in listeners) l(s)
        }
    }

    /**
     * Host mode switched on or off: a new host numbers its requests from 1
     * again, so what was noted about the last one's requests goes. Before,
     * request 1 of the new host counted as answered when request 1 of the
     * old one was: its dialog closed without a word, a stale dialog was not
     * replaced by it, and it was not shown again when the app came back.
     * A dialog still open belonged to the old host: it closes.
     */
    private fun newHost() {
        answered.clear()
        for (n in announced.toList()) cancelRequestNotification(n)
        announced.clear(); known.clear(); listed.clear()
        ApprovalActivity.current?.get()?.takeIf { !it.isFinishing && !it.isDestroyed }?.finish()
    }

    override fun hostRequest(json: String) {
        val r = HostRequest.parse(json) ?: return
        main.post {
            if (r.n !in listed) known[r.n] = r
            announce(r)
        }
    }

    private fun announce(r: HostRequest) {
        if (!announced.add(r.n)) return
        Diag.log("host mode: a ${if (r.isAccess) "request for control" else "connection request"} arrived" +
            when { r.returning -> " from a device allowed earlier"; r.firstSeen -> " from a new device"; else -> "" })
        // The dialog at once when the app is in front; a notification in any
        // case (Android does not let an app open a window from the
        // background, and the notification is how the owner gets to it),
        // quietly when the dialog is up.
        val shown = visible > 0 && showDialog(r.n)
        notifyRequest(r, quiet = shown)
    }

    /**
     * Opens request [n]'s dialog over the app in front: from its activity
     * when one is resumed (always allowed), else from the application.
     * False when it could not, or another request's dialog is up (that one
     * opens the next request when answered); a dialog that only says its
     * request expired shows this one instead.
     */
    private fun showDialog(n: Int): Boolean {
        ApprovalActivity.current?.get()?.let {
            if (!it.isFinishing && !it.isDestroyed) {
                // A dialog left saying its request expired gives way to the new one.
                if (it.showing != n && it.stale) { it.replaceWith(n); return it.showing == n }
                return it.showing == n
            }
        }
        val a = resumed?.get()?.takeIf { !it.isFinishing && !it.isDestroyed }
        return try {
            if (a != null) a.startActivity(ApprovalActivity.intent(a, n))
            else app.startActivity(ApprovalActivity.intent(app, n).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK))
            Diag.log("host mode: approval dialog opened")
            true
        } catch (e: Exception) {
            Diag.log("host mode: the approval dialog could not open: ${e.javaClass.simpleName}")
            false
        }
    }

    /** [a] came to the front: the dialog of a request that still waits, unless one is up. */
    private fun showWaiting(a: Activity) {
        if (a.isFinishing || resumed?.get() !== a) return
        val now = System.currentTimeMillis()
        val r = (state.requests + known.values).firstOrNull { !gone(it.n, now) && !answeredHere(it.n) } ?: return
        showDialog(r.n)
    }

    // ---- notifications ----

    const val CHANNEL_REQUESTS = "host_requests"
    const val CHANNEL_HOST = "host"

    private fun str(id: Int, vararg args: Any): String = Lang.localized(app).getString(id, *args)

    private fun createChannels(context: Context) {
        val nm = context.getSystemService(NotificationManager::class.java) ?: return
        val c = Lang.localized(context)
        nm.createNotificationChannel(NotificationChannel(CHANNEL_REQUESTS, c.getString(R.string.hm_channel_requests), NotificationManager.IMPORTANCE_HIGH).apply {
            setShowBadge(true)
        })
        nm.createNotificationChannel(NotificationChannel(CHANNEL_HOST, c.getString(R.string.hm_channel_active), NotificationManager.IMPORTANCE_LOW).apply {
            setShowBadge(false)
        })
    }

    private fun canNotify(): Boolean = Build.VERSION.SDK_INT < 33 ||
        app.checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) == PackageManager.PERMISSION_GRANTED

    /**
     * The request's notification: heads-up (a high-importance channel),
     * with Deny, and Allow for a device the owner allowed earlier in this
     * sharing ([HostRequest.allowFromNotification]) or else Review, which
     * opens the dialog with who asks and the scam warning. Allow and Review
     * need the phone unlocked; Allow then goes through [ApprovalActivity]
     * (it starts the screen sharing, whose system prompt needs an activity).
     * On the lock screen the device's name is hidden, the buttons are not.
     * [quiet]: the dialog is up, so it only waits in the shade.
     *
     * No full-screen intent: since Android 14, Google Play keeps
     * USE_FULL_SCREEN_INTENT to calling and alarm apps, which RemoHop is not.
     */
    private fun notifyRequest(r: HostRequest, quiet: Boolean) {
        if (!canNotify()) return
        val left = r.deadline - System.currentTimeMillis()
        if (left <= 0) return
        val who = r.label.ifEmpty { str(R.string.hm_unknown_device) }
        val open = PendingIntent.getActivity(app, REQUEST_BASE + r.n, ApprovalActivity.intent(app, r.n).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val deny = PendingIntent.getService(app, REQUEST_BASE + r.n,
            Intent(app, HostService::class.java).setAction(HostService.ACTION_DENY).putExtra(HostService.EXTRA_REQUEST, r.n),
            PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val denyAction = NotificationCompat.Action.Builder(0, str(R.string.hm_deny), deny).build()
        val second = if (r.allowFromNotification) {
            val allow = PendingIntent.getActivity(app, ALLOW_BASE + r.n,
                ApprovalActivity.intent(app, r.n).putExtra(ApprovalActivity.EXTRA_ALLOW, true).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK),
                PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
            NotificationCompat.Action.Builder(0, str(R.string.hm_allow_btn), allow).setAuthenticationRequired(true).build()
        } else NotificationCompat.Action.Builder(0, str(R.string.hm_review), open).setAuthenticationRequired(true).build()
        fun base() = NotificationCompat.Builder(app, CHANNEL_REQUESTS)
            .setSmallIcon(R.drawable.ic_remohop_monochrome)
            .setContentText(str(R.string.hm_req_notification_text))
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setCategory(NotificationCompat.CATEGORY_CALL)
            .setContentIntent(open)
            .setAutoCancel(true)
            .setTimeoutAfter(left)
            .setSilent(quiet)
            .addAction(denyAction)
            .addAction(second)
        val n = base()
            .setContentTitle(str(if (r.isAccess) R.string.hm_req_title_access else R.string.hm_req_title, who))
            .setVisibility(NotificationCompat.VISIBILITY_PRIVATE)
            .setPublicVersion(base().setContentTitle(str(R.string.hm_req_public_title)).build())
            .build()
        app.getSystemService(NotificationManager::class.java)?.notify(REQUEST_BASE + r.n, n)
    }

    private fun cancelRequestNotification(n: Int) {
        app.getSystemService(NotificationManager::class.java)?.cancel(REQUEST_BASE + n)
    }

    private const val REQUEST_BASE = 1000
    private const val ALLOW_BASE = 100_000
}
