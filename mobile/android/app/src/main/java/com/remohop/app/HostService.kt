package com.remohop.app

import android.app.Notification
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import androidx.core.app.NotificationCompat
import androidx.core.app.ServiceCompat

/**
 * Host mode's foreground service, running while host mode is on:
 *
 * - waiting for connections (type specialUse): Android freezes a cached
 *   app within seconds, and a frozen app cannot hear an incoming request;
 *   the ongoing notification says the phone accepts connection requests
 *   and has a Turn off button;
 * - while someone is connected and the owner allowed screen sharing (type
 *   mediaProjection, after the consent of that sharing, as Android 14
 *   requires): it holds the MediaProjection ([ScreenCapture]) and the
 *   notification says who views or controls the phone, with Stop.
 *
 * The sharing ends when the last device disconnects (a few seconds' grace
 * for the one being admitted just after the consent): the projection is
 * released, and the next connection asks for consent again.
 *
 * Unattended access ("Reconnect without asking" always, with a device
 * allowed: [HostState.unattended]) holds the projection with nobody
 * connected, paused ([ScreenCapture.stopScreen]: no encoder, the virtual
 * display without a surface), so that an allowed device can come back with
 * nobody at the phone: Android 14 and later need the owner's consent for
 * every new projection, so it must never be stopped and made again. The
 * notification then says that unattended access is on and who may connect,
 * with Stop (which forgets them all and ends the sharing) and Turn off.
 * If the system ends the projection (the status bar chip's stop; Android
 * 15 QPR1 and later when the phone locks), the core ends the sessions and
 * keeps the allowed devices, who are asked until the owner taps the
 * notification ("consent needed") and allows the sharing again
 * ([ShareAgainActivity]).
 *
 * No wake lock: idle, the paused projection costs nothing to keep, and
 * with a viewer the screen is on (the CPU awake) whenever there is
 * something to see; with the screen off there is no picture to keep
 * awake for, and a dropped session of an allowed device comes back by
 * itself.
 */
class HostService : Service() {
    private val main = Handler(Looper.getMainLooper())
    private var projecting = false
    private var emptySince = 0L
    private val tick = object : Runnable {
        override fun run() {
            checkSharing()
            if (running) main.postDelayed(this, 1000)
        }
    }

    override fun onBind(intent: Intent?): IBinder? = null

    private var shown: List<Any>? = null
    private val listener: (HostState) -> Unit = { s ->
        if (foreground) stopIfOff()
        val key = noticeKey(s)
        if (key != shown) {
            shown = key
            refreshNotification(s)
        }
    }

    /** What the notification shows of [s]: it is posted again when this changes. */
    private fun noticeKey(s: HostState): List<Any> = listOf(HostSharing.notice(s, projecting), s.controlled, s.unattended,
        s.sessions.map { it.label }, s.allowed.map { it.label }, s.reachableAs)

    override fun onCreate() {
        super.onCreate()
        running = true
        main.post(tick)
        HostMode.listen(listener)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        when (intent?.action) {
            ACTION_OFF -> {
                HostMode.setEnabled(this, false)
                return START_NOT_STICKY
            }
            ACTION_STOP -> {
                // Stop sharing: every device is disconnected and forgotten (unattended
                // access ends with it); host mode stays on.
                HostMode.disconnect(0)
                stopProjection(revoked = true)
                return START_NOT_STICKY
            }
            ACTION_DENY -> {
                val n = intent!!.getIntExtra(EXTRA_REQUEST, 0)
                if (n > 0) HostMode.decide(n, allow = false, control = false)
                if (!foreground) stopSelf()
                return START_NOT_STICKY
            }
            ACTION_PROJECT -> {
                val code = intent!!.getIntExtra(EXTRA_CODE, 0)
                @Suppress("DEPRECATION")
                val data: Intent? = if (Build.VERSION.SDK_INT >= 33) intent.getParcelableExtra(EXTRA_DATA, Intent::class.java) else intent.getParcelableExtra(EXTRA_DATA)
                // A start with startForegroundService must reach the
                // foreground whatever happens, or Android ends the app.
                val mp = if (data != null && enterForeground(true)) {
                    runCatching { getSystemService(MediaProjectionManager::class.java)?.getMediaProjection(code, data) }.getOrNull()
                } else null
                if (mp != null) {
                    projecting = true
                    emptySince = System.currentTimeMillis()
                    ScreenCapture.attach(this, mp) { main.post { onProjectionEnded() } }
                    // Unattended and shared again: "consent needed" gives way at once
                    // (the core's state does not change for it).
                    renotify()
                } else {
                    enterForeground(false)
                    stopIfOff()
                }
                return START_NOT_STICKY
            }
        }
        // Started with startForegroundService: into the foreground first in
        // any case (stopping before that makes Android end the app), then
        // stop if host mode went off meanwhile.
        if (!enterForeground(projecting)) {
            stopSelf()
            return START_NOT_STICKY
        }
        stopIfOff()
        return START_NOT_STICKY
    }

    /** Host mode is off and nothing is shared: the service is done. */
    private fun stopIfOff() {
        if (!projecting && !HostMode.state.on && !HostModeRunning.now()) stopSelf()
    }

    private var foreground = false

    /** Enters (or updates) the foreground with the type the current sharing needs. */
    private fun enterForeground(project: Boolean, s: HostState = HostMode.state): Boolean {
        var type = if (Build.VERSION.SDK_INT >= 34) ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE else 0
        if (project && Build.VERSION.SDK_INT >= 29) type = type or ServiceInfo.FOREGROUND_SERVICE_TYPE_MEDIA_PROJECTION
        return try {
            ServiceCompat.startForeground(this, NOTIFICATION_ID, notification(s), type)
            foreground = true
            true
        } catch (e: Exception) {
            Diag.log("host service could not enter the foreground: ${e.javaClass.simpleName}")
            false
        }
    }

    /**
     * Ends the sharing once nobody has been connected for a little while,
     * unless unattended access holds it ([HostSharing.holds]).
     */
    private fun checkSharing() {
        if (!projecting) return
        val s = HostMode.state
        val now = System.currentTimeMillis()
        if (HostSharing.holds(s)) {
            emptySince = now
        } else if (now - emptySince > HostSharing.GRACE_MS) {
            Diag.log("screen: nobody is connected; screen sharing ends")
            stopProjection()
        }
    }

    /**
     * Ends the sharing. [revoked]: the owner's Stop, which forgets the
     * allowed devices too; until the core's next state says so, the
     * notification already shows host mode waiting, not unattended access
     * that needs consent.
     */
    private fun stopProjection(revoked: Boolean = false) {
        if (!projecting) return
        projecting = false
        ScreenCapture.detach()
        val s = if (revoked) HostMode.state.copy(allowed = emptyList(), unattended = false) else HostMode.state
        if (s.on) enterForeground(false, s) else stopSelf()
        renotify(s)
    }

    /**
     * The system (or the owner, from its screen sharing chip, or by locking
     * the phone on Android 15 QPR1 and later) ended the projection: the
     * viewers are disconnected. Unattended, the allowed devices stay
     * allowed (asked until the owner shares again, which the notification
     * offers); otherwise they are forgotten, as before.
     */
    private fun onProjectionEnded() {
        if (!projecting) return
        projecting = false
        HostMode.sharingEnded()
        if (HostMode.state.on) enterForeground(false) else stopSelf()
        renotify()
    }

    override fun onDestroy() {
        running = false
        HostMode.unlisten(listener)
        main.removeCallbacks(tick)
        if (projecting) ScreenCapture.detach()
        projecting = false
        super.onDestroy()
    }

    private fun refreshNotification(s: HostState) {
        if (!foreground) return
        if (Build.VERSION.SDK_INT >= 33 &&
            checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) != android.content.pm.PackageManager.PERMISSION_GRANTED
        ) return
        getSystemService(NotificationManager::class.java)?.notify(NOTIFICATION_ID, notification(s))
    }

    /** Posts the notification for [s] and the current sharing (after [projecting] changed). */
    private fun renotify(s: HostState = HostMode.state) {
        shown = noticeKey(s)
        if (s.on) refreshNotification(s)
    }

    private fun str(id: Int, vararg args: Any): String = Lang.localized(this).getString(id, *args)

    private fun notification(s: HostState): Notification {
        val open = PendingIntent.getActivity(this, 0, thisDeviceIntent(this), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
        val b = NotificationCompat.Builder(this, HostMode.CHANNEL_HOST)
            .setSmallIcon(R.drawable.ic_remohop_monochrome)
            .setContentIntent(open)
            .setOngoing(true)
            .setOnlyAlertOnce(true)
            .setSilent(true)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setForegroundServiceBehavior(NotificationCompat.FOREGROUND_SERVICE_IMMEDIATE)
        when (HostSharing.notice(s, projecting)) {
            HostSharing.Notice.CONNECTED -> {
                val names = s.sessions.joinToString(", ") { it.label }
                b.setContentTitle(str(if (s.controlled) R.string.hm_notif_controlled else R.string.hm_notif_viewed, names))
                    .setContentText(str(if (s.unattended) R.string.hm_notif_stop_hint_unattended else R.string.hm_notif_stop_hint))
                    .addAction(0, str(R.string.hm_stop), service(ACTION_STOP, 2))
            }
            HostSharing.Notice.UNATTENDED -> {
                // Who may come back with nobody at the phone, and Stop, always in view.
                val text = str(R.string.hm_notif_unattended_text, HostSharing.names(s.allowed.map { it.label }))
                b.setContentTitle(str(R.string.hm_notif_unattended))
                    .setContentText(text)
                    .setStyle(NotificationCompat.BigTextStyle().bigText(text))
                    .addAction(0, str(R.string.hm_stop), service(ACTION_STOP, 2))
                    .addAction(0, str(R.string.hm_turn_off), service(ACTION_OFF, 3))
            }
            HostSharing.Notice.CONSENT_NEEDED -> {
                // Tapping it asks Android's screen sharing consent again (needs the phone unlocked).
                val again = PendingIntent.getActivity(this, 4, ShareAgainActivity.intent(this), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)
                val text = str(R.string.hm_notif_consent_text)
                b.setContentTitle(str(R.string.hm_notif_consent))
                    .setContentText(text)
                    .setStyle(NotificationCompat.BigTextStyle().bigText(text))
                    .setContentIntent(again)
                    .addAction(0, str(R.string.hm_share_again), again)
                    .addAction(0, str(R.string.hm_stop), service(ACTION_STOP, 2))
            }
            HostSharing.Notice.WAITING -> {
                b.setContentTitle(str(R.string.hm_notif_waiting))
                    .setContentText(if (s.reachableAs.isNotEmpty()) str(R.string.hm_notif_id, s.reachableAs) else str(R.string.hm_status_starting))
                    .addAction(0, str(R.string.hm_turn_off), service(ACTION_OFF, 3))
            }
        }
        return b.build()
    }

    private fun service(action: String, code: Int): PendingIntent =
        PendingIntent.getService(this, code, Intent(this, HostService::class.java).setAction(action), PendingIntent.FLAG_IMMUTABLE or PendingIntent.FLAG_UPDATE_CURRENT)

    companion object {
        private const val NOTIFICATION_ID = 2
        const val ACTION_OFF = "com.remohop.app.HOST_OFF"
        const val ACTION_STOP = "com.remohop.app.HOST_STOP"
        const val ACTION_DENY = "com.remohop.app.HOST_DENY"
        const val ACTION_PROJECT = "com.remohop.app.HOST_PROJECT"
        const val EXTRA_REQUEST = "request"
        const val EXTRA_CODE = "code"
        const val EXTRA_DATA = "data"

        @Volatile var running = false
            private set

        /** The "This device" page, from the notification. */
        fun thisDeviceIntent(context: Context): Intent =
            Intent(context, SettingsActivity::class.java).putExtra(SettingsActivity.EXTRA_PAGE, SettingsActivity.PAGE_THIS_DEVICE)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)

        /** Host mode was switched on (from the app, in front). */
        fun start(context: Context) {
            try {
                context.startForegroundService(Intent(context, HostService::class.java))
            } catch (e: Exception) {
                Diag.log("host service could not start: ${e.javaClass.simpleName}")
            }
        }

        /**
         * The owner's 全部断开 on the "This device" page: every device is
         * disconnected and the screen sharing (the cast indicator) ends at
         * once, as the notification's Stop does. Before, only the sessions
         * ended and the sharing ran on until nobody had been connected for
         * the grace period (the round-2 test saw the cast chip ~30 s on).
         */
        fun stopSharing(context: Context) {
            if (!running) { HostMode.disconnect(0); return }
            try {
                context.startService(Intent(context, HostService::class.java).setAction(ACTION_STOP))
            } catch (e: Exception) {
                Diag.log("host service: stop sharing failed: ${e.javaClass.simpleName}")
                HostMode.disconnect(0)
            }
        }

        /** The owner allowed screen sharing ([code] and [data] from the consent). */
        fun project(context: Context, code: Int, data: Intent) {
            context.startForegroundService(Intent(context, HostService::class.java).setAction(ACTION_PROJECT)
                .putExtra(EXTRA_CODE, code).putExtra(EXTRA_DATA, data))
        }
    }
}

/** Whether the core's host runs right now (the state may lag behind it). */
private object HostModeRunning {
    fun now(): Boolean = runCatching { com.remohop.app.core.remohopcore.Remohopcore.hostRunning() }.getOrDefault(false)
}
