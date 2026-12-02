package com.remohop.app

import org.json.JSONArray
import org.json.JSONObject

/**
 * Host mode's state as the core reports it (HostStateJSON in
 * internal/mobile/host.go), parsed for the "This device" screen, the
 * approval dialog and the notifications. Pure Kotlin: unit-tested.
 */
data class HostState(
    val on: Boolean,
    val phase: String,
    val error: String,
    val id: String,
    val password: String,
    val online: Boolean,
    val server: String,
    val addresses: List<String>,
    val device: String,
    val viewers: Int,
    val controlAvailable: Boolean,
    val controlUnavailable: String,
    val askTimeout: Int,
    val requests: List<HostRequest>,
    val sessions: List<HostSession>,
    /** Control is offered at all (the core has an input injector). */
    val controlOffered: Boolean = true,
    /**
     * [PASSWORD_TEMPORARY] (new at every start) or [PASSWORD_FIXED] (the
     * owner's own, kept across starts); known while host mode is off too.
     * [password] is the one in force, the owner's own as typed when fixed.
     */
    val passwordMode: String = PASSWORD_TEMPORARY,
    /**
     * How long a device the owner allowed may come back without being asked
     * after it dropped out: minutes, or [HostReadmit.ALWAYS] for as long as
     * host mode runs; known while host mode is off too.
     */
    val readmitMinutes: Int = HostReadmit.DEFAULT,
    /** The devices that may come back without asking right now (the core's "allowed"). */
    val allowed: List<HostAllowed> = emptyList(),
    /**
     * Unattended access is on: "Reconnect without asking" is always and some
     * device is allowed, so the screen sharing is held, paused, while
     * nobody is connected ([HostSharing]).
     */
    val unattended: Boolean = false,
    /** The core counts the screen as not shared right now ([HostMode]'s sharing ended), so allowed devices are asked. */
    val screenOff: Boolean = false,
) {
    /** Who gets in without being asked while host mode is ready, for the status line. */
    enum class Admission {
        /** Every connection asks the owner. */
        ASKS,
        /** Devices the owner allowed come back without asking; new ones ask. */
        READMITS,
        /** Devices the owner allowed are kept, but the screen sharing ended: they are asked until it is shared again. */
        SHARING_ENDED,
    }

    val admission: Admission
        get() = when {
            allowed.isEmpty() -> Admission.ASKS
            screenOff -> Admission.SHARING_ENDED
            else -> Admission.READMITS
        }

    /** What the status line says, as one of a few kinds (the screen picks the words). */
    enum class Status { OFF, STARTING, READY, OFFLINE, NO_SERVER, ERROR }

    val status: Status
        get() = when {
            phase == PHASE_ERROR -> Status.ERROR
            !on -> Status.OFF
            phase == PHASE_READY && online -> Status.READY
            phase == PHASE_READY -> Status.OFFLINE
            phase == PHASE_NO_SERVER -> Status.NO_SERVER
            else -> Status.STARTING
        }

    /** Someone is connected. */
    val connected: Boolean get() = sessions.isNotEmpty()

    /** Some connected session may control the phone. */
    val controlled: Boolean get() = sessions.any { it.control }

    /** The owner's own password is in force (masked on screen, no "New password"). */
    val fixedPassword: Boolean get() = passwordMode == PASSWORD_FIXED

    /** The ID, or else the first address, to tell the other side; "" when neither is known yet. */
    val reachableAs: String get() = id.ifEmpty { addresses.firstOrNull().orEmpty() }

    companion object {
        const val PHASE_OFF = "off"
        const val PHASE_STARTING = "starting"
        const val PHASE_READY = "ready"
        const val PHASE_NO_SERVER = "no_server"
        const val PHASE_ERROR = "error"
        const val PASSWORD_TEMPORARY = "temporary"
        const val PASSWORD_FIXED = "fixed"

        val OFF = HostState(false, PHASE_OFF, "", "", "", false, "", emptyList(), "", 0, false, "", 60, emptyList(), emptyList())

        /**
         * Parses the core's document; [now] (Unix ms) dates what it gives in
         * seconds only (an older core): a request's deadline and a session's
         * start.
         */
        fun parse(json: String?, now: Long = System.currentTimeMillis()): HostState {
            if (json.isNullOrBlank()) return OFF
            return try {
                val o = JSONObject(json)
                HostState(
                    on = o.optBoolean("on"),
                    phase = o.optString("phase", PHASE_OFF),
                    error = o.optString("error"),
                    id = o.optString("id"),
                    password = o.optString("password"),
                    online = o.optBoolean("online"),
                    server = o.optString("server"),
                    addresses = strings(o.optJSONArray("addresses")),
                    device = o.optString("device"),
                    viewers = o.optInt("viewers"),
                    controlAvailable = o.optBoolean("control_available"),
                    controlUnavailable = o.optString("control_unavailable"),
                    askTimeout = o.optInt("ask_timeout", 60),
                    requests = objects(o.optJSONArray("requests")).map { HostRequest.of(it, now) },
                    sessions = objects(o.optJSONArray("sessions")).map { HostSession.of(it, now) },
                    controlOffered = o.optBoolean("control_offered", true),
                    // Anything unknown is the temporary password, as before the setting existed.
                    passwordMode = if (o.optString("password_mode") == PASSWORD_FIXED) PASSWORD_FIXED else PASSWORD_TEMPORARY,
                    readmitMinutes = o.optInt("readmit_minutes", HostReadmit.DEFAULT),
                    allowed = objects(o.optJSONArray("allowed")).map { HostAllowed.of(it) },
                    unattended = o.optBoolean("unattended"),
                    screenOff = o.optBoolean("screen_off"),
                )
            } catch (e: Exception) {
                OFF
            }
        }

        private fun strings(a: JSONArray?): List<String> =
            if (a == null) emptyList() else (0 until a.length()).map { a.optString(it) }.filter { it.isNotEmpty() }

        private fun objects(a: JSONArray?): List<JSONObject> =
            if (a == null) emptyList() else (0 until a.length()).mapNotNull { a.optJSONObject(it) }
    }
}

/**
 * A connection (or access) request waiting for the phone's owner. Its
 * countdown follows [deadline], the core's own (Unix ms), so that what the
 * owner reads agrees with when the core refuses it.
 */
data class HostRequest(
    val n: Int,
    val name: String,
    val device: String,
    val identity: String,
    val from: String,
    val left: Int,
    val firstSeen: Boolean,
    /** Set when a connected session asks for more ("input"). */
    val access: List<String>,
    val session: Int,
    /** When the core refuses it unanswered, in Unix milliseconds. */
    val deadline: Long = 0L,
    /**
     * The owner allowed this device earlier in this sharing; it asks again
     * because the screen is not shared any more.
     */
    val returning: Boolean = false,
    /** A [returning] device could control the phone then: the approval offers it ticked. */
    val control: Boolean = false,
) {
    /** The name to show: what the device calls itself, its pairing name, or "". */
    val label: String get() = device.ifEmpty { name }

    /** A connected session asks for more; otherwise it is a login. */
    val isAccess: Boolean get() = access.isNotEmpty()

    /** Whole seconds until the core refuses it, at [now] (Unix ms); 0 once its time is up. */
    fun secondsLeft(now: Long): Int = if (deadline <= now) 0 else ((deadline - now + 999) / 1000).toInt()

    /** Its time is up at [now]: nothing it leads to (screen sharing above all) may start. */
    fun expired(now: Long): Boolean = deadline <= now

    /**
     * Allow may be offered on the notification itself, without the dialog:
     * only for a device the owner allowed earlier in this sharing. For any
     * other the owner should see who asks, and the scam warning, first.
     */
    val allowFromNotification: Boolean get() = returning && !isAccess

    companion object {
        fun of(o: JSONObject, now: Long = System.currentTimeMillis()) = HostRequest(
            n = o.optInt("n"),
            name = o.optString("name"),
            device = o.optString("device"),
            identity = o.optString("identity"),
            from = o.optString("from"),
            left = o.optInt("left"),
            firstSeen = o.optBoolean("first_seen"),
            access = o.optJSONArray("access")?.let { a -> (0 until a.length()).map { a.optString(it) } } ?: emptyList(),
            session = o.optInt("session"),
            // An older core gives only the seconds left.
            deadline = o.optLong("deadline").takeIf { it > 0 } ?: (now + o.optInt("left") * 1000L),
            returning = o.optBoolean("returning"),
            control = o.optBoolean("control"),
        )

        fun parse(json: String?, now: Long = System.currentTimeMillis()): HostRequest? = try {
            if (json.isNullOrBlank()) null else of(JSONObject(json), now).takeIf { it.n > 0 }
        } catch (e: Exception) {
            null
        }
    }
}

/** A device connected to the phone. */
data class HostSession(
    val id: Int,
    val label: String,
    val identity: String,
    val from: String,
    val path: String,
    val seconds: Int,
    val control: Boolean,
    /** When it connected, in Unix milliseconds: its duration counts on between two states. */
    val since: Long = 0L,
) {
    /** How long it has been connected at [now] (Unix ms), in seconds. */
    fun secondsAt(now: Long): Int = maxOf(0L, (now - since) / 1000).toInt()

    companion object {
        fun of(o: JSONObject, now: Long = System.currentTimeMillis()) = HostSession(
            id = o.optInt("id"),
            label = o.optString("label"),
            identity = o.optString("identity"),
            from = o.optString("from"),
            path = o.optString("path"),
            seconds = o.optInt("seconds"),
            control = o.optBoolean("control"),
            // An older core gives only the seconds so far.
            since = o.optLong("since").takeIf { it > 0 } ?: (now - o.optInt("seconds") * 1000L),
        )
    }
}

/** A device that may come back without asking (readmission), with its name for the owner. */
data class HostAllowed(
    val identity: String,
    val label: String,
    val control: Boolean,
    /** It has a session right now; otherwise it is away and may come back. */
    val connected: Boolean,
) {
    companion object {
        fun of(o: JSONObject) = HostAllowed(
            identity = o.optString("identity"),
            label = o.optString("label").ifEmpty { o.optString("identity") },
            control = o.optBoolean("control"),
            connected = o.optBoolean("connected"),
        )
    }
}

/**
 * When host mode holds the screen sharing (the MediaProjection,
 * [HostService]) and what its ongoing notification says. Pure Kotlin:
 * unit-tested.
 *
 * The sharing is held while someone is connected or a request waits, and
 * for [GRACE_MS] after (the device being admitted just after the consent).
 * With unattended access ([HostState.unattended]) it is held with nobody
 * connected too, paused ([ScreenCapture] stops the encoder and leaves the
 * virtual display without a surface), because Android 14 and later need
 * the owner's consent again for a new projection, and nobody is at the
 * phone to give it.
 */
object HostSharing {
    const val GRACE_MS = 8_000L

    /** What the ongoing notification shows. */
    enum class Notice {
        /** Host mode waits for requests; nothing is shared. */
        WAITING,
        /** Someone views or controls the phone. */
        CONNECTED,
        /** Unattended: the sharing is held, paused, for the allowed devices. */
        UNATTENDED,
        /** Unattended, but the sharing ended (the system stopped it): the owner's consent is needed again. */
        CONSENT_NEEDED,
    }

    /** Whether the sharing must be held now, grace period or not. */
    fun holds(s: HostState): Boolean = s.connected || s.requests.isNotEmpty() || s.unattended

    /** What the notification says; [projecting]: the app holds a MediaProjection. */
    fun notice(s: HostState, projecting: Boolean): Notice = when {
        s.connected -> Notice.CONNECTED
        s.unattended && projecting -> Notice.UNATTENDED
        s.unattended -> Notice.CONSENT_NEEDED
        else -> Notice.WAITING
    }

    /** Names on one line: the first [max], then "+n" for the rest. */
    fun names(labels: List<String>, max: Int = 3): String {
        val shown = labels.take(max).joinToString(", ")
        return if (labels.size > max) "$shown +${labels.size - max}" else shown
    }
}

/**
 * The choices of "Reconnect without asking" (Remohopcore.setHostReadmit):
 * minutes, and [ALWAYS] for as long as host mode runs (unattended). Pure
 * Kotlin: unit-tested.
 */
object HostReadmit {
    const val DEFAULT = 10
    const val ALWAYS = -1
    val CHOICES = listOf(10, 30, 60, 24 * 60, 7 * 24 * 60, 30 * 24 * 60, ALWAYS)

    /** The choice that shows [minutes]: itself, or the nearest shorter one (a value set elsewhere). */
    fun index(minutes: Int): Int = when {
        minutes == ALWAYS -> CHOICES.size - 1
        else -> CHOICES.indices.lastOrNull { CHOICES[it] != ALWAYS && CHOICES[it] <= minutes } ?: 0
    }

    /** Going from [from] to [to] turns unattended access on: the owner confirms it first. */
    fun needsConfirmation(from: Int, to: Int): Boolean = to == ALWAYS && from != ALWAYS
}
