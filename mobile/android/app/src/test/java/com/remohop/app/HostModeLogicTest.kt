package com.remohop.app

import android.accessibilityservice.AccessibilityService
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

/** Host mode's pure logic: coordinates, gestures, keys and the core's state. */
class HostModeLogicTest {
    private fun near(want: Float, got: Float) = assertEquals(want, got, 0.51f)

    @Test fun coordinatesSameOrientation() {
        // An 864x1920 picture of a 1080x2400 portrait screen.
        val (x, y) = CoordMap.map(0.5, 0.5, 864, 1920, 1080, 2400)
        near(540f, x); near(1200f, y)
        val (x0, y0) = CoordMap.map(0.0, 0.0, 864, 1920, 1080, 2400)
        near(0f, x0); near(0f, y0)
        val (x1, y1) = CoordMap.map(1.0, 1.0, 864, 1920, 1080, 2400)
        near(1079f, x1); near(2399f, y1)
        // Out of range and NaN are clamped.
        val (xn, yn) = CoordMap.map(Double.NaN, 7.0, 864, 1920, 1080, 2400)
        near(0f, xn); near(2399f, yn)
    }

    @Test fun coordinatesRotatedBeforeTheEncoderFollows() {
        // The phone turned to landscape (2400x1080) while the picture is
        // still the portrait one: the mirror letterboxes the screen into
        // it (scale 864/2400 = 0.36, 388.8 px high, centred at y 765.6).
        val (cx, cy) = CoordMap.map(0.5, 0.5, 864, 1920, 2400, 1080)
        near(1200f, cx); near(540f, cy)
        val (lx, ly) = CoordMap.map(0.0, 765.6 / 1920, 864, 1920, 2400, 1080)
        near(0f, lx); near(0f, ly)
        // A point in the letterbox bar goes to the screen's nearest edge.
        val (bx, by) = CoordMap.map(0.25, 0.05, 864, 1920, 2400, 1080)
        near(600f, bx); near(0f, by)
        // And the encoder restarted at the new orientation: direct again.
        val (rx, ry) = CoordMap.map(0.25, 0.75, 1920, 864, 2400, 1080)
        near(600f, rx); near(810f, ry)
    }

    @Test fun coordinatesWithoutAPicture() {
        val (x, y) = CoordMap.map(0.5, 0.25, 0, 0, 1080, 2400)
        near(540f, x); near(600f, y)
        assertEquals(0f to 0f, CoordMap.map(0.5, 0.5, 100, 100, 0, 0))
    }

    @Test fun pictureSize() {
        assertEquals(864 to 1920, CoordMap.pictureSize(1080, 2400, 1920))
        assertEquals(1920 to 864, CoordMap.pictureSize(2400, 1080, 1920))
        assertEquals(720 to 1280, CoordMap.pictureSize(720, 1280, 1920)) // smaller than the cap: as is
        assertEquals(1072 to 2400, CoordMap.pictureSize(1080, 2400, 0)) // no cap: aligned to 16
        assertEquals(0 to 0, CoordMap.pictureSize(0, 0, 1920))
    }

    @Test fun strokes() {
        val s = StrokeTracker()
        assertNull(s.up(1f, 1f, 0, 8f))
        s.down(100f, 200f, 1000)
        s.move(102f, 201f, 1050)
        assertEquals(StrokeTracker.Gesture.Tap(100f, 200f), s.up(102f, 201f, 1080, 8f))
        assertFalse(s.active)
        s.down(100f, 200f, 0)
        val lp = s.up(101f, 200f, 800, 8f)
        assertTrue(lp is StrokeTracker.Gesture.LongPress && lp.durationMs == 800L)
        s.down(100f, 200f, 0)
        s.move(100f, 400f, 100)
        s.move(100f, 900f, 200)
        val sw = s.up(100f, 1000f, 300, 8f) as StrokeTracker.Gesture.Swipe
        assertEquals(4, sw.points.size)
        assertEquals(300L, sw.durationMs)
        assertEquals(1000f, sw.points.last().y)
        // A very long drag is bounded; points stay bounded too.
        s.down(0f, 0f, 0)
        for (i in 1..1000) s.move(i.toFloat(), 0f, i * 100L)
        val long = s.up(1001f, 0f, 100_100, 8f) as StrokeTracker.Gesture.Swipe
        assertEquals(StrokeTracker.MAX_DURATION_MS, long.durationMs)
        assertTrue(long.points.size <= StrokeTracker.MAX_POINTS + 1)
        assertEquals(0f, long.points.first().x)
        assertEquals(1001f, long.points.last().x)
    }

    @Test fun scroll() {
        // Wheel down: content moves up, the finger goes up a tenth of the screen.
        val (a, b) = StrokeTracker.scroll(540f, 1200f, 0.0, 1.0, 1080, 2400)!!
        assertEquals(1200f, a.y)
        assertEquals(960f, b.y)
        val (_, c) = StrokeTracker.scroll(540f, 100f, 0.0, -20.0, 1080, 2400)!!
        assertEquals(1300f, c.y) // at most half the screen
        assertNull(StrokeTracker.scroll(1f, 1f, 0.0, 0.0, 1080, 2400))
    }

    @Test fun keys() {
        assertEquals(AccessibilityService.GLOBAL_ACTION_BACK, Keys.action("Escape"))
        assertEquals(AccessibilityService.GLOBAL_ACTION_HOME, Keys.action("Home"))
        assertEquals(AccessibilityService.GLOBAL_ACTION_RECENTS, Keys.action("ContextMenu"))
        assertEquals(AccessibilityService.GLOBAL_ACTION_NOTIFICATIONS, Keys.action("F1"))
        assertNull(Keys.action("KeyA"))
        assertEquals("a", Keys.char("KeyA", false))
        assertEquals("A", Keys.char("KeyA", true))
        assertEquals("1", Keys.char("Digit1", false))
        assertEquals("!", Keys.char("Digit1", true))
        assertEquals(" ", Keys.char("Space", false))
        assertEquals("?", Keys.char("Slash", true))
        assertEquals("7", Keys.char("Numpad7", false))
        assertNull(Keys.char("ArrowLeft", false))
        assertNull(Keys.char("Key", false))
    }

    @Test fun state() {
        val s = HostState.parse("""{"on":true,"phase":"ready","id":"123 456 789","password":"ab12-cd34","online":true,
            "server":"signal.remohop.com","device":"Pixel 8","viewers":1,"control_available":false,
            "control_unavailable":"the accessibility service is off","ask_timeout":60,
            "requests":[{"n":3,"device":"Office PC","identity":"SHA256:ab:cd:ef","from":"192.0.2.7","auth":"password","left":42,"first_seen":true}],
            "sessions":[{"id":1,"label":"Laptop","identity":"SHA256:12","from":"192.0.2.8","path":"punched","seconds":75,"control":true}]}""")
        assertEquals(HostState.Status.READY, s.status)
        assertEquals("123 456 789", s.reachableAs)
        assertTrue(s.connected && s.controlled)
        assertFalse(s.controlAvailable)
        assertEquals(1, s.requests.size)
        val r = s.requests[0]
        assertEquals(3, r.n); assertEquals("Office PC", r.label); assertTrue(r.firstSeen); assertFalse(r.isAccess); assertEquals(42, r.left)
        assertEquals("Laptop", s.sessions[0].label)

        assertEquals(HostState.Status.OFFLINE, s.copy(online = false).status)
        assertEquals(HostState.Status.STARTING, s.copy(phase = "starting").status)
        assertEquals(HostState.Status.OFF, HostState.parse("""{"on":false,"phase":"off"}""").status)
        val err = HostState.parse("""{"on":false,"phase":"error","error":"bind: address in use"}""")
        assertEquals(HostState.Status.ERROR, err.status)
        assertEquals("bind: address in use", err.error)
        val lan = HostState.parse("""{"on":true,"phase":"no_server","password":"x","addresses":["192.168.1.5:40000","10.0.0.2:40000"]}""")
        assertEquals(HostState.Status.NO_SERVER, lan.status)
        assertEquals("192.168.1.5:40000", lan.reachableAs)
        assertFalse(lan.connected)
        // Garbage is "off", not a crash.
        assertEquals(HostState.OFF, HostState.parse("not json"))
        assertEquals(HostState.OFF, HostState.parse(null))
    }

    @Test fun passwordMode() {
        val own = HostState.parse("""{"on":true,"phase":"ready","id":"1","password":"Garden-42-Ok","password_mode":"fixed"}""")
        assertTrue(own.fixedPassword)
        assertEquals("Garden-42-Ok", own.password)
        // Reported while host mode is off too (no password then).
        val off = HostState.parse("""{"on":false,"phase":"off","password_mode":"fixed"}""")
        assertTrue(off.fixedPassword)
        assertEquals("", off.password)
        assertEquals(HostState.Status.OFF, off.status)
        // Temporary, missing (an older core) or unknown: the temporary password.
        assertFalse(HostState.parse("""{"on":true,"phase":"ready","password":"ab12-cd34","password_mode":"temporary"}""").fixedPassword)
        assertFalse(HostState.parse("""{"on":true,"phase":"ready","password":"ab12-cd34"}""").fixedPassword)
        assertEquals(HostState.PASSWORD_TEMPORARY, HostState.parse("""{"password_mode":"other"}""").passwordMode)
        assertFalse(HostState.OFF.fixedPassword)
    }

    @Test fun passwordForm() {
        val f = HostPasswordForm
        // Random: saved only when it changes something.
        assertEquals(HostPasswordForm.Outcome.Unchanged, f.check(false, "", "", wasOwn = false))
        assertEquals(HostPasswordForm.Outcome.Save(""), f.check(false, "typed", "", wasOwn = true))
        // Own: typed twice.
        assertEquals(HostPasswordForm.Outcome.Save("Garden-42-Ok"), f.check(true, "Garden-42-Ok", "Garden-42-Ok", wasOwn = false))
        assertEquals(HostPasswordForm.Outcome.Mismatch, f.check(true, "Garden-42-Ok", "Garden-42-ok", wasOwn = false))
        assertEquals(HostPasswordForm.Outcome.Mismatch, f.check(true, "", "x", wasOwn = true))
        // Nothing typed: keeps the own password in force, else it is missing.
        assertEquals(HostPasswordForm.Outcome.Unchanged, f.check(true, "", "", wasOwn = true))
        assertEquals(HostPasswordForm.Outcome.Empty, f.check(true, "", "", wasOwn = false))
        // Spaces and dashes alone are no password (the core drops them).
        assertEquals(HostPasswordForm.Outcome.Empty, f.check(true, " - ", " - ", wasOwn = false))
        // The core's rule is told in the app's words; anything else as it is.
        assertTrue(f.isRuleMessage("weak_password: use at least two of: letters, digits, other characters"))
        assertTrue(f.isRuleMessage("weak_password: password too short: need at least 8 characters (not counting spaces and dashes)"))
        assertFalse(f.isRuleMessage("password too short"))
        assertFalse(f.isRuleMessage("open /data/host-password: permission denied"))
    }

    @Test fun request() {
        val r = HostRequest.parse("""{"n":5,"name":"pairing name","identity":"SHA256:x","access":["input"],"session":2,"left":10}""")!!
        assertTrue(r.isAccess)
        assertEquals("pairing name", r.label)
        assertEquals(2, r.session)
        assertNull(HostRequest.parse("""{"n":0}"""))
        assertNull(HostRequest.parse("{"))
    }

    @Test fun requestDeadline() {
        val now = 1_800_000_000_000L
        // The core's deadline is what the countdown follows, whenever the state was parsed.
        val r = HostRequest.parse("""{"n":3,"identity":"SHA256:x","left":60,"deadline":${now + 7_500}}""", now - 30_000)!!
        assertEquals(now + 7_500, r.deadline)
        assertEquals(8, r.secondsLeft(now))
        assertEquals(1, r.secondsLeft(now + 7_000))
        assertFalse(r.expired(now + 7_499))
        assertTrue(r.expired(now + 7_500))
        assertEquals(0, r.secondsLeft(now + 60_000))
        // An older core gives only the seconds left: counted from when it was parsed.
        val old = HostRequest.parse("""{"n":4,"identity":"SHA256:x","left":12}""", now)!!
        assertEquals(now + 12_000, old.deadline)
        assertEquals(12, old.secondsLeft(now))
        // A state's requests are parsed the same way.
        val s = HostState.parse("""{"on":true,"phase":"ready","requests":[{"n":5,"left":60,"deadline":${now + 1000}}]}""", now)
        assertEquals(now + 1000, s.requests.single().deadline)
    }

    @Test fun returningRequest() {
        val back = HostRequest.parse("""{"n":6,"identity":"SHA256:x","left":60,"returning":true,"control":true}""")!!
        assertTrue(back.returning)
        assertTrue(back.control)
        // Allow on the notification only for a device allowed earlier in this sharing.
        assertTrue(back.allowFromNotification)
        val fresh = HostRequest.parse("""{"n":7,"identity":"SHA256:x","left":60,"first_seen":true}""")!!
        assertFalse(fresh.returning || fresh.control || fresh.allowFromNotification)
        // A connected session asking for control: always through the dialog.
        val access = HostRequest.parse("""{"n":8,"identity":"SHA256:x","left":60,"access":["input"],"session":2,"returning":true}""")!!
        assertFalse(access.allowFromNotification)
    }

    @Test fun sessionDuration() {
        val now = 1_800_000_000_000L
        // Counted from when it connected, so it moves between two states.
        val s = HostState.parse("""{"on":true,"phase":"ready","sessions":[{"id":1,"label":"iPhone","seconds":39,"since":${now - 39_000},"control":false}]}""", now)
        val x = s.sessions.single()
        assertEquals(39, x.secondsAt(now))
        assertEquals(59, x.secondsAt(now + 20_000))
        assertEquals("1 min", HostTime.duration(x.secondsAt(now + 21_000)))
        // An older core: from the seconds it gave, at parsing.
        val old = HostState.parse("""{"on":true,"phase":"ready","sessions":[{"id":2,"label":"x","seconds":10}]}""", now).sessions.single()
        assertEquals(15, old.secondsAt(now + 5_000))
        assertEquals(0, old.secondsAt(now - 60_000))
    }

    @Test fun durations() {
        assertEquals("45 s", HostTime.duration(45))
        assertEquals("3 min", HostTime.duration(200))
        assertEquals("1 h 05 min", HostTime.duration(3900))
        assertEquals("0 s", HostTime.duration(-3))
    }

    @Test fun readmit() {
        assertEquals(HostReadmit.DEFAULT, HostState.parse("""{"on":false,"phase":"off"}""").readmitMinutes)
        assertEquals(HostReadmit.ALWAYS, HostState.parse("""{"on":false,"phase":"off","readmit_minutes":-1}""").readmitMinutes)
        assertEquals(1440, HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":1440}""").readmitMinutes)
        assertEquals(0, HostReadmit.index(10))
        assertEquals(3, HostReadmit.index(1440))
        assertEquals(HostReadmit.CHOICES.size - 1, HostReadmit.index(HostReadmit.ALWAYS))
        assertEquals(1, HostReadmit.index(45)) // set elsewhere: the nearest shorter choice
        assertEquals(0, HostReadmit.index(5))
        assertEquals(5, HostReadmit.index(500000))
        // Only turning always (unattended) on asks for confirmation.
        assertTrue(HostReadmit.needsConfirmation(10, HostReadmit.ALWAYS))
        assertTrue(HostReadmit.needsConfirmation(30 * 24 * 60, HostReadmit.ALWAYS))
        assertFalse(HostReadmit.needsConfirmation(HostReadmit.ALWAYS, HostReadmit.ALWAYS))
        assertFalse(HostReadmit.needsConfirmation(HostReadmit.ALWAYS, 10))
        assertFalse(HostReadmit.needsConfirmation(10, 60))
    }

    @Test fun allowedDevices() {
        val s = HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":-1,"unattended":true,
            "allowed":[{"identity":"SHA256:aa","label":"Laptop","control":true,"connected":false},
                       {"identity":"SHA256:bb","label":"","control":false,"connected":true}]}""")
        assertTrue(s.unattended)
        assertEquals(2, s.allowed.size)
        assertEquals(HostAllowed("SHA256:aa", "Laptop", control = true, connected = false), s.allowed[0])
        // No name: its key, as the core does.
        assertEquals("SHA256:bb", s.allowed[1].label)
        assertTrue(s.allowed[1].connected)
        // An older core: nobody listed, not unattended.
        val old = HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":-1}""")
        assertFalse(old.unattended)
        assertTrue(old.allowed.isEmpty())
        assertFalse(HostState.OFF.unattended)
    }

    @Test fun admission() {
        val viewer = """{"id":1,"label":"Laptop","identity":"SHA256:aa","seconds":5,"control":false}"""
        val allowed = """"allowed":[{"identity":"SHA256:aa","label":"Laptop","connected":true}]"""
        // Nobody allowed: every connection asks, also while someone views.
        assertEquals(HostState.Admission.ASKS, HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":-1}""").admission)
        assertEquals(HostState.Admission.ASKS, HostState.parse("""{"on":true,"phase":"ready","sessions":[$viewer]}""").admission)
        // Someone allowed while the screen is shared (a time limit or unattended): they come back without asking.
        assertEquals(HostState.Admission.READMITS,
            HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":10,$allowed,"sessions":[$viewer]}""").admission)
        assertEquals(HostState.Admission.READMITS,
            HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":-1,"unattended":true,$allowed}""").admission)
        // Unattended, but the system ended the sharing: they are asked until it is shared again.
        val ended = HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":-1,"unattended":true,"screen_off":true,
            "allowed":[{"identity":"SHA256:aa","label":"Laptop"}]}""")
        assertTrue(ended.screenOff)
        assertEquals(HostState.Admission.SHARING_ENDED, ended.admission)
        assertFalse(HostState.OFF.screenOff)
    }

    @Test fun sharingHeld() {
        val idle = HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":10}""")
        val viewer = """{"id":1,"label":"Laptop","identity":"SHA256:aa","seconds":5,"control":false}"""
        val connected = HostState.parse("""{"on":true,"phase":"ready","sessions":[$viewer]}""")
        val waiting = HostState.parse("""{"on":true,"phase":"ready","requests":[{"n":1,"identity":"SHA256:x","left":60}]}""")
        val unattended = HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":-1,"unattended":true,
            "allowed":[{"identity":"SHA256:aa","label":"Laptop"}]}""")
        val unattendedConnected = HostState.parse("""{"on":true,"phase":"ready","readmit_minutes":-1,"unattended":true,
            "allowed":[{"identity":"SHA256:aa","label":"Laptop","connected":true}],"sessions":[$viewer]}""")
        // Idle with a time limit: the grace period alone holds the sharing.
        assertFalse(HostSharing.holds(idle))
        assertTrue(HostSharing.holds(connected))
        assertTrue(HostSharing.holds(waiting))
        // Unattended: held with nobody connected.
        assertTrue(HostSharing.holds(unattended))
        // Host mode off (the core reports nobody, not unattended): released.
        assertFalse(HostSharing.holds(HostState.parse("""{"on":false,"phase":"off","readmit_minutes":-1}""")))

        assertEquals(HostSharing.Notice.WAITING, HostSharing.notice(idle, projecting = false))
        assertEquals(HostSharing.Notice.WAITING, HostSharing.notice(idle, projecting = true)) // within the grace period
        assertEquals(HostSharing.Notice.CONNECTED, HostSharing.notice(connected, projecting = true))
        assertEquals(HostSharing.Notice.CONNECTED, HostSharing.notice(unattendedConnected, projecting = true))
        assertEquals(HostSharing.Notice.UNATTENDED, HostSharing.notice(unattended, projecting = true))
        // The system ended the sharing: the owner's consent is needed again.
        assertEquals(HostSharing.Notice.CONSENT_NEEDED, HostSharing.notice(unattended, projecting = false))
    }

    @Test fun names() {
        assertEquals("", HostSharing.names(emptyList()))
        assertEquals("Laptop", HostSharing.names(listOf("Laptop")))
        assertEquals("A, B, C", HostSharing.names(listOf("A", "B", "C")))
        assertEquals("A, B, C +2", HostSharing.names(listOf("A", "B", "C", "D", "E")))
    }

    @Test fun textEditsAtTheCursor() {
        // Backspace at the end, in the middle, and with nothing before the cursor.
        assertEquals(TextEdit.Result("abc", 3), TextEdit.backspace("abcd", 4, 4))
        assertEquals(TextEdit.Result("studoffice", 4), TextEdit.backspace("studiooffice", 6, 6)?.let { TextEdit.backspace(it.text, it.cursor, it.cursor) })
        assertNull(TextEdit.backspace("abc", 0, 0))
        assertNull(TextEdit.backspace("", -1, -1))
        // A selection is deleted whole, whichever way it was made.
        assertEquals(TextEdit.Result("ad", 1), TextEdit.backspace("abcd", 3, 1))
        // An emoji (a surrogate pair) goes in one Backspace.
        assertEquals(TextEdit.Result("a", 1), TextEdit.backspace("a\uD83D\uDE00", 3, 3))
        // A field that reports no cursor edits at the end, as before.
        assertEquals(TextEdit.Result("abc", 3), TextEdit.backspace("abcd", -1, -1))
        assertEquals(TextEdit.Result("abcx", 4), TextEdit.insert("abc", -1, -1, "x"))
        assertEquals(TextEdit.Result("abcx", 4), TextEdit.insert("abc", 9, 9, "x"))
        // Typing goes in at the cursor, or replaces the selection.
        assertEquals(TextEdit.Result("axbc", 2), TextEdit.insert("abc", 1, 1, "x"))
        assertEquals(TextEdit.Result("axyd", 3), TextEdit.insert("abcd", 1, 3, "xy"))
        // Held Backspace: each press works on what the last one left.
        var r = TextEdit.Result("studio-office-laptop", 7)
        repeat(7) { r = TextEdit.backspace(r.text, r.cursor, r.cursor)!! }
        assertEquals(TextEdit.Result("office-laptop", 0), r)
    }

    @Test fun editKeys() {
        assertEquals(android.view.KeyEvent.KEYCODE_DEL, Keys.editKey("Backspace"))
        assertEquals(android.view.KeyEvent.KEYCODE_FORWARD_DEL, Keys.editKey("Delete"))
        assertEquals(android.view.KeyEvent.KEYCODE_ENTER, Keys.editKey("NumpadEnter"))
        assertEquals(android.view.KeyEvent.KEYCODE_DPAD_LEFT, Keys.editKey("ArrowLeft"))
        assertNull(Keys.editKey("KeyA"))
        assertNull(Keys.editKey("Escape"))
    }
}
