package com.remohop.app

import android.content.ClipData
import android.content.ClipboardManager
import android.content.DialogInterface
import android.content.res.ColorStateList
import android.os.Build
import android.os.PersistableBundle
import android.text.InputType
import android.text.SpannableStringBuilder
import android.text.Spanned
import android.text.style.AbsoluteSizeSpan
import android.text.style.ForegroundColorSpan
import android.view.View
import android.view.ViewGroup
import android.view.inputmethod.EditorInfo
import android.widget.ImageButton
import android.widget.LinearLayout
import android.widget.RadioGroup
import android.widget.TextView
import androidx.appcompat.app.AppCompatActivity
import androidx.core.widget.NestedScrollView
import androidx.core.widget.TextViewCompat
import androidx.core.widget.doAfterTextChanged
import com.google.android.material.color.MaterialColors
import com.google.android.material.dialog.MaterialAlertDialogBuilder
import com.google.android.material.materialswitch.MaterialSwitch
import com.google.android.material.radiobutton.MaterialRadioButton
import com.google.android.material.textfield.TextInputEditText
import com.google.android.material.textfield.TextInputLayout
import com.google.android.material.R as M

/**
 * The "This device" page of Settings: first the card for control by
 * approved devices (the accessibility service: its state, the agreement,
 * and Turn on, which goes through the disclosure), then host mode's switch,
 * the ID (or the addresses, without a rendezvous server) and the password
 * to tell the other side (temporary, or the owner's own: dots until
 * tapped), the password settings, the status, and who is connected. Only
 * the essentials show; the explanations are behind the page's ⓘ (the
 * owner's UI rule).
 *
 * It follows [HostMode]'s state: values change in place, and the page is
 * built again ([rebuild]) only when what it lists changes. Each connected
 * device's row says whether it watches or controls, for how long (counted
 * here every second from when it connected, so it moves between two
 * states), and offers Allow control right there while it only watches.
 */
class HostPage(
    private val a: AppCompatActivity,
    private val ui: SettingsUi,
    private val showInfo: (String, List<Pair<String, String>>) -> Unit,
    private val snack: (String) -> Unit,
    private val rebuild: () -> Unit,
) {
    private var sw: MaterialSwitch? = null
    private var status: SettingsUi.Row? = null
    private var idRow: SettingsUi.Row? = null
    private var pwRow: SettingsUi.Row? = null
    private var eye: ImageButton? = null
    private var modeRow: SettingsUi.Row? = null
    private var readmitRow: SettingsUi.Row? = null
    /** The owner's own password is shown instead of dots (until the page is built again or left). */
    private var revealed = false
    private var axCard: SettingsUi.FeatureCard? = null
    private val sessionRows = HashMap<Int, SettingsUi.Row>()
    private val controlButtons = HashMap<Int, View>()
    private val clock = android.os.Handler(android.os.Looper.getMainLooper())
    private val second = object : Runnable {
        override fun run() {
            val now = System.currentTimeMillis()
            for (x in current.sessions) sessionRows[x.id]?.summary(sessionText(x, now))
            clock.postDelayed(this, 1000)
        }
    }
    private var shape: String? = null
    private var current: HostState = HostState.OFF
    private val listener: (HostState) -> Unit = { s -> update(s) }

    private fun str(id: Int, vararg args: Any) = a.getString(id, *args)

    /**
     * Android 13+: a connection request reaches the owner as a notification
     * (HostMode.notifyRequest) while RemoHop is in the background, and the
     * app may post none until the owner allows it. The controller side asks
     * when a session first needs it (MainActivity.askNotifications); host
     * mode asks here, when it is turned on, or the other side waits for an
     * approval that the phone never shows. Android itself stops asking
     * once the owner has refused twice.
     */
    private fun askNotifications() {
        if (Build.VERSION.SDK_INT < 33) return
        if (a.checkSelfPermission(android.Manifest.permission.POST_NOTIFICATIONS) == android.content.pm.PackageManager.PERMISSION_GRANTED) return
        a.requestPermissions(arrayOf(android.Manifest.permission.POST_NOTIFICATIONS), REQ_NOTIFICATIONS)
    }

    /** The page's explanations (its ⓘ). */
    fun info(): Pair<String, List<Pair<String, String>>> = str(R.string.hm_this_device) to listOf(
        str(R.string.hm_info_what_t) to str(R.string.hm_info_what),
        str(R.string.hm_info_access_t) to str(R.string.hm_info_access),
        str(R.string.hm_info_start_t) to str(R.string.hm_info_start),
        str(R.string.hm_info_password_t) to str(R.string.hm_info_password),
        str(R.string.hm_info_end_t) to str(R.string.hm_info_end),
        str(R.string.hm_info_control_t) to str(R.string.hm_info_control),
    )

    fun build(col: LinearLayout) {
        val s = HostMode.state
        current = s
        shape = shapeOf(s)
        revealed = false
        pwRow = null
        eye = null
        // Control by approved devices, at the top whether host mode is on or
        // not: Google Play's reviewers must find the accessibility service's
        // disclosure without knowing the app (rejected twice for "missing
        // prominent disclosure" while it was reachable only deep in host mode).
        axCard = ui.featureCard(col, R.drawable.ic_s_device, str(R.string.hm_ax_card_title), SettingsUi.Tone.SECONDARY).also {
            it.view.id = R.id.ax_card
        }
        updateAxCard()
        var c = ui.section(col, null, SettingsUi.Tone.PRIMARY)
        sw = ui.switchRow(c, str(R.string.hm_allow), s.on, R.drawable.ic_s_device) { on ->
            HostMode.setEnabled(a, on)
            if (on) askNotifications()
            // The first time: what control would mean, before any request comes in ("No thanks" keeps it view only).
            if (on && ControlConsent.introduceOnHostModeOn(a)) ControlDisclosure.show(a, ControlDisclosure.Reason.HOST_MODE_ON)
        }
        status = ui.row(c, str(R.string.hm_status), summary = statusText(s), icon = R.drawable.ic_s_network)
        if (s.on) {
            c = ui.section(col, str(R.string.hm_connect_with), SettingsUi.Tone.PRIMARY)
            val byId = s.id.isNotEmpty() || s.addresses.isEmpty()
            idRow = ui.row(c, str(if (byId) R.string.hm_id else R.string.hm_address), value = s.reachableAs.ifEmpty { "…" },
                icon = R.drawable.ic_s_host, trailing = iconButton(R.drawable.ic_copy, str(R.string.hm_copy)) { copy(current.reachableAs, false) })
            val copyPw = iconButton(R.drawable.ic_copy, str(R.string.hm_copy)) { copy(current.password, true) }
            if (s.fixedPassword) {
                // The owner's own password: dots until tapped (the row or its eye); copy takes the real one.
                val e = iconButton(R.drawable.ic_eye, str(R.string.savedpw_show)) { reveal(!revealed) }
                eye = e
                val both = LinearLayout(a).apply { orientation = LinearLayout.HORIZONTAL; addView(e); addView(copyPw) }
                pwRow = ui.row(c, str(R.string.hm_password_fixed), value = passwordText(s), icon = R.drawable.ic_s_key, trailing = both) { reveal(!revealed) }
                reveal(false)
            } else {
                pwRow = ui.row(c, str(R.string.hm_password), value = passwordText(s), icon = R.drawable.ic_s_key, trailing = copyPw)
                ui.row(c, str(R.string.hm_new_password), icon = R.drawable.ic_refresh) { HostMode.regenerate() }
            }
        }
        // The password settings: with the password while host mode is on,
        // under the status while it is off (the setting is kept either way).
        modeRow = ui.row(c, str(R.string.hm_pw_settings), value = modeText(s), icon = R.drawable.ic_s_privacy, chevron = true) { passwordDialog() }
        // Its note says when a device is asked anyway: with a time limit once
        // the screen sharing ended (Android needs the owner's consent to share
        // the screen again; internal/mobile onApproval), and unattended once
        // the system ended the sharing (HostService). It is behind ⓘ, as the
        // control row's: under the row it pushed the rest of the page down by
        // a screen (owner's request).
        readmitRow = ui.row(c, str(R.string.hm_readmit), value = readmitText(s.readmitMinutes), icon = R.drawable.ic_refresh, chevron = true,
            trailing = iconButton(R.drawable.ic_info, str(R.string.info_about_screen)) {
                showInfo(str(R.string.hm_readmit), listOf("" to str(R.string.hm_readmit_note)))
            }) { readmitDialog() }
        if (s.sessions.isNotEmpty()) {
            c = ui.section(col, str(R.string.hm_connected), SettingsUi.Tone.TERTIARY)
            val now = System.currentTimeMillis()
            for (x in s.sessions) {
                // Watching: Allow control at hand (the row's menu has the rest).
                val give = ui.button(str(R.string.hm_give_control), SettingsUi.ButtonStyle.TONAL).apply {
                    setOnClickListener { giveControl(x.id) }
                    shown(!x.control && s.controlOffered)
                }
                controlButtons[x.id] = give
                sessionRows[x.id] = ui.row(c, x.label, summary = sessionText(x, now), leading = ui.avatar(x.label, SettingsUi.Tone.TERTIARY),
                    trailing = give, chevron = true) { sessionActions(x.id) }
            }
            clock.removeCallbacks(second)
            clock.postDelayed(second, 1000)
            ui.row(c, str(R.string.hm_disconnect_all), icon = R.drawable.ic_delete, danger = true) { HostService.stopSharing(a) }
        }
        if (s.on && s.unattended) {
            // Unattended: who may come back with nobody at the phone, and the way to end it.
            c = ui.section(col, str(R.string.hm_allowed), SettingsUi.Tone.TERTIARY)
            for (x in s.allowed) {
                ui.row(c, x.label, summary = allowedText(x), leading = ui.avatar(x.label, SettingsUi.Tone.TERTIARY))
            }
            ui.row(c, str(R.string.hm_unattended_stop), icon = R.drawable.ic_delete, danger = true) { HostService.stopSharing(a) }
        }
        HostMode.listen(listener)
        // The password mode is known while host mode is off too: ask for it.
        HostMode.refresh()
    }

    /** Stops following the state (the page is left or built again). */
    fun dispose() {
        HostMode.unlisten(listener)
        clock.removeCallbacks(second)
        clock.removeCallbacks(axRecheck)
    }

    /** Masks the owner's own password again (the screen is left). */
    fun mask() { if (revealed) reveal(false) }

    /**
     * The control card again (the screen is back): the accessibility service
     * is switched on in the system settings, outside this page, and binds a
     * moment later, so "Starting" shows until it has.
     */
    fun refreshControl() = updateAxCard()

    /**
     * The control card's state, agreement and buttons. Turning on always
     * goes through the disclosure; withdrawing clears the agreement and
     * switches the service off (or opens the settings to).
     */
    // "Starting": the card looks again every second for a while, so it
    // never depends on a single notice that the service has connected.
    private var axStartingSince = 0L
    private val axRecheck = Runnable { updateAxCard() }

    private fun updateAxCard() {
        val card = axCard ?: return
        val state = ControlConsent.state(a)
        val at = ControlConsent.agreedAt(a)
        clock.removeCallbacks(axRecheck)
        if (state == ControlPolicy.State.STARTING) {
            val now = android.os.SystemClock.uptimeMillis()
            if (axStartingSince == 0L) {
                axStartingSince = now
                Diag.log("control: card shows Starting (agreed, switched on in the settings, service not connected in this process)")
            }
            if (now - axStartingSince < 15_000) clock.postDelayed(axRecheck, 1000)
            else if (now - axStartingSince < 16_000) Diag.log("control: still Starting after 15 s; the service has not connected")
        } else {
            axStartingSince = 0L
        }
        card.status.text = str(when (state) {
            ControlPolicy.State.OFF -> R.string.hm_ax_state_off
            ControlPolicy.State.STARTING -> R.string.hm_ax_state_starting
            ControlPolicy.State.ON -> R.string.hm_ax_state_on
            ControlPolicy.State.ON_WITHOUT_AGREEMENT -> R.string.hm_ax_state_unagreed
        })
        card.detail(if (at > 0) ControlConsent.agreedText(a, at) else "")
        val shape = "$state/${at > 0}"
        if (card.actions.tag == shape) return
        card.actions.tag = shape
        card.actions.removeAllViews()
        fun add(label: Int, style: SettingsUi.ButtonStyle, id: Int = View.NO_ID, onClick: () -> Unit) {
            val b = ui.button(str(label), style).apply {
                if (id != View.NO_ID) this.id = id
                setOnClickListener { onClick() }
            }
            val lp = LinearLayout.LayoutParams(ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT)
            if (card.actions.childCount > 0) lp.topMargin = ui.dp(4)
            card.actions.addView(b, lp)
        }
        val turnOn = { ControlDisclosure.show(a, ControlDisclosure.Reason.CARD) }
        val withdraw = { ControlConsent.withdraw(a); updateAxCard() }
        when (state) {
            ControlPolicy.State.OFF -> {
                add(R.string.hm_ax_turn_on, SettingsUi.ButtonStyle.FILLED, R.id.ax_card_action, turnOn)
                if (at > 0) add(R.string.hm_ax_withdraw, SettingsUi.ButtonStyle.OUTLINED, onClick = withdraw)
            }
            ControlPolicy.State.STARTING, ControlPolicy.State.ON ->
                add(R.string.hm_ax_turn_off_withdraw, SettingsUi.ButtonStyle.OUTLINED, R.id.ax_card_action, withdraw)
            ControlPolicy.State.ON_WITHOUT_AGREEMENT -> {
                add(R.string.hm_ax_review, SettingsUi.ButtonStyle.FILLED, R.id.ax_card_action, turnOn)
                add(R.string.hm_ax_turn_off, SettingsUi.ButtonStyle.OUTLINED) { ControlConsent.openSettingsToTurnOff(a) }
            }
        }
    }

    /** What the page lists: when this changes the page is built again. */
    private fun shapeOf(s: HostState) = listOf(s.on, s.id.isNotEmpty() || s.addresses.isEmpty(), s.fixedPassword, s.sessions.map { it.id },
        s.unattended, s.allowed.map { listOf(it.identity, it.label, it.connected, it.control) }).toString()

    /** An allowed device's line: connected now, or away and free to come back; with control or not. */
    private fun allowedText(x: HostAllowed): String {
        val where = str(if (x.connected) R.string.hm_allowed_here else R.string.hm_allowed_away)
        return if (x.control) str(R.string.hm_allowed_control, where) else where
    }

    private fun update(s: HostState) {
        current = s
        if (shapeOf(s) != shape) { rebuild(); return }
        sw?.let { if (it.isChecked != s.on) SettingsUi.setQuietly(it, s.on) }
        status?.summary(statusText(s))
        idRow?.value(s.reachableAs.ifEmpty { "…" })
        pwRow?.value(passwordText(s))
        modeRow?.value(modeText(s))
        readmitRow?.value(readmitText(s.readmitMinutes))
        updateAxCard()
        val now = System.currentTimeMillis()
        for (x in s.sessions) {
            sessionRows[x.id]?.summary(sessionText(x, now))
            controlButtons[x.id]?.shown(!x.control && s.controlOffered)
        }
    }

    /** The password as the row shows it: the owner's own as dots unless revealed. */
    private fun passwordText(s: HostState) = if (s.fixedPassword && !revealed && s.password.isNotEmpty()) MASKED_PASSWORD else s.password

    private fun modeText(s: HostState) = str(if (s.fixedPassword) R.string.hm_pw_mode_fixed else R.string.hm_pw_mode_temporary)

    private fun readmitText(minutes: Int) = readmitLabels()[HostReadmit.index(minutes)]

    private fun readmitLabels() = arrayOf(
        str(R.string.hm_readmit_10m), str(R.string.hm_readmit_30m), str(R.string.hm_readmit_1h), str(R.string.hm_readmit_1d),
        str(R.string.hm_readmit_7d), str(R.string.hm_readmit_30d), str(R.string.hm_readmit_always),
    )

    /** "Reconnect without asking": how long an allowed device that dropped out may come back without being asked. */
    private fun readmitDialog() {
        val labels = readmitLabels()
        check(labels.size == HostReadmit.CHOICES.size)
        MaterialAlertDialogBuilder(a)
            .setTitle(R.string.hm_readmit)
            .setSingleChoiceItems(labels, HostReadmit.index(current.readmitMinutes)) { d, i ->
                d.dismiss()
                val minutes = HostReadmit.CHOICES[i]
                if (HostReadmit.needsConfirmation(current.readmitMinutes, minutes)) confirmUnattended { HostMode.setReadmit(minutes) }
                else HostMode.setReadmit(minutes)
            }
            .setNegativeButton(R.string.cancel, null)
            .show()
    }

    /**
     * Always (unattended) is screen sharing with nobody at the phone: the
     * owner confirms it knowing what it means and with the scam warning,
     * like the accessibility disclosure. Cancel leaves the setting as it was.
     */
    private fun confirmUnattended(then: () -> Unit) {
        Diag.log("host mode: unattended confirmation shown")
        MaterialAlertDialogBuilder(a)
            .setTitle(R.string.hm_unattended_title)
            .setMessage(R.string.hm_unattended_body)
            .setPositiveButton(R.string.hm_unattended_on) { _, _ ->
                Diag.log("host mode: unattended access confirmed")
                then()
            }
            .setNegativeButton(R.string.cancel, null)
            .show()
    }

    /** Shows the owner's own password, or dots. */
    private fun reveal(on: Boolean) {
        revealed = on
        val row = pwRow ?: return
        row.value(passwordText(current))
        // Dots read as "hidden", not as a row of bullets.
        row.value.contentDescription = if (on) null else str(R.string.hm_password_masked)
        eye?.setImageResource(if (on) R.drawable.ic_eye_off else R.drawable.ic_eye)
        eye?.contentDescription = str(if (on) R.string.savedpw_hide else R.string.savedpw_show)
    }

    private fun statusText(s: HostState) = when (s.status) {
        HostState.Status.OFF -> str(R.string.hm_status_off)
        HostState.Status.STARTING -> str(R.string.hm_status_starting)
        HostState.Status.READY -> str(when (s.admission) {
            HostState.Admission.ASKS -> R.string.hm_status_ready
            HostState.Admission.READMITS -> R.string.hm_status_ready_readmit
            HostState.Admission.SHARING_ENDED -> R.string.hm_status_ready_ended
        })
        HostState.Status.OFFLINE -> str(R.string.hm_status_offline)
        HostState.Status.NO_SERVER -> str(R.string.hm_status_no_server)
        HostState.Status.ERROR -> str(R.string.hm_status_error, s.error.take(200))
    }

    private fun sessionText(x: HostSession, now: Long): String {
        val t = HostTime.duration(x.secondsAt(now))
        return str(if (x.control) R.string.hm_controlling else R.string.hm_viewing, t)
    }

    /** Allow control for session [id]; without the accessibility service (or the owner's agreement), its disclosure first. */
    private fun giveControl(id: Int) {
        if (!ControlConsent.ready(a)) ControlDisclosure.show(a, ControlDisclosure.Reason.ALLOW_CONTROL, id)
        else HostMode.setControl(id, true)
    }

    private fun sessionActions(id: Int) {
        val x = current.sessions.firstOrNull { it.id == id } ?: return
        val items = arrayOf(str(if (x.control) R.string.hm_take_control else R.string.hm_give_control), str(R.string.hm_disconnect))
        MaterialAlertDialogBuilder(a)
            .setTitle(x.label)
            .setItems(items) { _, i ->
                when (i) {
                    0 -> if (x.control) HostMode.setControl(id, false) else giveControl(id)
                    1 -> HostMode.disconnect(id)
                }
            }
            .show()
    }

    /**
     * The password settings: a new random password at every start, or the
     * owner's own (typed twice), as in the desktop app. A mismatch, an empty
     * password and the core's refusal show in the dialog, which stays open.
     */
    private fun passwordDialog() {
        val wasOwn = current.fixedPassword
        val box = LinearLayout(a).apply {
            orientation = LinearLayout.VERTICAL
            setPadding(ui.dp(24), ui.dp(8), ui.dp(24), 0)
        }
        val group = RadioGroup(a)
        val temp = option(str(R.string.hm_pwm_temp), str(R.string.hm_pwm_temp_sub))
        val own = option(str(R.string.hm_pwm_fixed), str(R.string.hm_pwm_fixed_sub))
        group.addView(temp, RadioGroup.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        group.addView(own, RadioGroup.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(4) })
        box.addView(group, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        val first = passwordField(str(R.string.hm_pwm_password), EditorInfo.IME_ACTION_NEXT)
        val second = passwordField(str(R.string.hm_pwm_repeat), EditorInfo.IME_ACTION_DONE)
        if (wasOwn) first.helperText = str(R.string.hm_pwm_keep)
        val fields = LinearLayout(a).apply { orientation = LinearLayout.VERTICAL }
        fields.addView(first, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(8) })
        fields.addView(second, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(8) })
        box.addView(fields, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        box.addView(TextView(a).apply {
            text = str(R.string.hm_pwm_note)
            TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceBodyMedium))
            setTextColor(ui.color(M.attr.colorOnSurfaceVariant))
        }, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(16) })
        // The core's refusal when going back to a random password (the fields are hidden then).
        val failure = TextView(a).apply {
            TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceBodyMedium))
            setTextColor(ui.color(M.attr.colorError))
            visibility = View.GONE
        }
        box.addView(failure, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT).apply { topMargin = ui.dp(8) })
        val scroll = NestedScrollView(a).apply { addView(box) }

        val clearErrors = { first.error = null; second.error = null; failure.shown(false) }
        group.check(if (wasOwn) own.id else temp.id)
        fields.shown(wasOwn)
        group.setOnCheckedChangeListener { _, id ->
            clearErrors()
            fields.shown(id == own.id)
            if (id == own.id && !wasOwn) first.editText?.requestFocus()
        }
        first.editText?.doAfterTextChanged { first.error = null }
        second.editText?.doAfterTextChanged { second.error = null }

        val d = MaterialAlertDialogBuilder(a)
            .setTitle(R.string.hm_pwm_title)
            .setView(scroll)
            .setNegativeButton(R.string.cancel, null)
            // Its click is set below, so that an error keeps the dialog open.
            .setPositiveButton(R.string.save, null)
            .show()
        val save = d.getButton(DialogInterface.BUTTON_POSITIVE) ?: return
        second.editText?.setOnEditorActionListener { _, action, _ ->
            if (action == EditorInfo.IME_ACTION_DONE) { save.performClick(); true } else false
        }
        save.setOnClickListener {
            clearErrors()
            val ownChosen = group.checkedRadioButtonId == own.id
            val p1 = first.editText?.text?.toString().orEmpty()
            val p2 = second.editText?.text?.toString().orEmpty()
            when (val o = HostPasswordForm.check(ownChosen, p1, p2, wasOwn)) {
                HostPasswordForm.Outcome.Unchanged -> d.dismiss()
                HostPasswordForm.Outcome.Mismatch -> second.error = str(R.string.hm_pwm_mismatch)
                HostPasswordForm.Outcome.Empty -> first.error = str(R.string.hm_pwm_rule)
                is HostPasswordForm.Outcome.Save -> {
                    save.isEnabled = false
                    HostMode.setOwnPassword(o.password) { err ->
                        if (!d.isShowing || a.isDestroyed) return@setOwnPassword
                        save.isEnabled = true
                        when {
                            err == null -> { d.dismiss(); snack(str(R.string.hm_pwm_saved)) }
                            ownChosen -> first.error = if (HostPasswordForm.isRuleMessage(err)) str(R.string.hm_pwm_rule) else str(R.string.hm_pwm_failed, err.take(200))
                            else -> { failure.text = str(R.string.hm_pwm_failed, err.take(200)); failure.shown(true) }
                        }
                    }
                }
            }
        }
    }

    /** A choice of the password dialog: its name, and a short description under it. */
    private fun option(title: String, sub: String): MaterialRadioButton = MaterialRadioButton(a).apply {
        id = View.generateViewId()
        TextViewCompat.setTextAppearance(this, ui.textAppearance(M.attr.textAppearanceBodyLarge))
        setTextColor(ui.color(M.attr.colorOnSurface))
        val t = SpannableStringBuilder(title).append('\n')
        val start = t.length
        t.append(sub)
        t.setSpan(AbsoluteSizeSpan(14, true), start, t.length, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
        t.setSpan(ForegroundColorSpan(ui.color(M.attr.colorOnSurfaceVariant)), start, t.length, Spanned.SPAN_EXCLUSIVE_EXCLUSIVE)
        text = t
        setPadding(ui.dp(12), ui.dp(8), 0, ui.dp(8))
    }

    /** An outlined password field with the eye toggle: never autofilled, never kept in the saved state. */
    private fun passwordField(label: String, ime: Int): TextInputLayout {
        val l = TextInputLayout(a).apply {
            hint = label
            endIconMode = TextInputLayout.END_ICON_PASSWORD_TOGGLE
        }
        val e = TextInputEditText(l.context).apply {
            inputType = InputType.TYPE_CLASS_TEXT or InputType.TYPE_TEXT_VARIATION_PASSWORD
            // A password field keeps the app's font (the variation sets monospace).
            typeface = android.graphics.Typeface.DEFAULT
            imeOptions = ime
            maxLines = 1
            importantForAutofill = View.IMPORTANT_FOR_AUTOFILL_NO
            isSaveEnabled = false
        }
        // TextInputLayout moves the field into its inner LinearLayout and casts the params.
        l.addView(e, LinearLayout.LayoutParams(ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT))
        return l
    }

    private fun iconButton(icon: Int, label: String, onClick: () -> Unit): ImageButton = ImageButton(a).apply {
        setImageResource(icon)
        imageTintList = ColorStateList.valueOf(MaterialColors.getColor(a, M.attr.colorOnSurfaceVariant, ""))
        contentDescription = label
        val tv = android.util.TypedValue()
        a.theme.resolveAttribute(android.R.attr.selectableItemBackgroundBorderless, tv, true)
        setBackgroundResource(tv.resourceId)
        minimumWidth = ui.dp(48)
        minimumHeight = ui.dp(48)
        setOnClickListener { onClick() }
    }

    private fun copy(text: String, sensitive: Boolean) {
        if (text.isEmpty()) return
        val cm = a.getSystemService(ClipboardManager::class.java) ?: return
        val clip = ClipData.newPlainText("RemoHop", text)
        if (sensitive) clip.description.extras = PersistableBundle().apply { putBoolean(EXTRA_IS_SENSITIVE, true) }
        cm.setPrimaryClip(clip)
        // Android 13+ confirms a copy itself.
        if (Build.VERSION.SDK_INT < 33) snack(str(R.string.hm_copied))
    }

    private companion object {
        const val EXTRA_IS_SENSITIVE = "android.content.extra.IS_SENSITIVE"
        const val MASKED_PASSWORD = "••••••••"
        /** The notification permission's request; its answer needs no handling (HostMode checks each time). */
        const val REQ_NOTIFICATIONS = 41
    }
}

/**
 * The password dialog's own checks, before the core's rule
 * (Remohopcore.setHostFixedPassword). Pure Kotlin: unit-tested.
 */
object HostPasswordForm {
    sealed class Outcome {
        /** Nothing to change: the dialog closes. */
        object Unchanged : Outcome()
        /** The two fields differ. */
        object Mismatch : Outcome()
        /** "My own password" with nothing typed (the core would take it for a random one). */
        object Empty : Outcome()
        /** Hand this to the core ("" = a random password again). */
        data class Save(val password: String) : Outcome()
    }

    /**
     * [own]: "my own password" is chosen, typed as [first] and [second];
     * [wasOwn]: it is in force already (empty fields keep it then).
     */
    fun check(own: Boolean, first: String, second: String, wasOwn: Boolean): Outcome = when {
        !own -> if (wasOwn) Outcome.Save("") else Outcome.Unchanged
        first != second -> Outcome.Mismatch
        // The core drops spaces and dashes: nothing left is no password.
        normalized(first).isEmpty() -> if (wasOwn) Outcome.Unchanged else Outcome.Empty
        else -> Outcome.Save(first)
    }

    /** The core refused the password by its rule (shown in the app's own words then). */
    fun isRuleMessage(msg: String): Boolean = msg.startsWith("weak_password")

    private fun normalized(s: String) = s.filterNot { it == '-' || it.isWhitespace() }
}

/** Durations for the session list. Pure Kotlin: unit-tested. */
object HostTime {
    /** "45 s", "3 min", "1 h 05 min". */
    fun duration(seconds: Int): String = when {
        seconds < 60 -> "${maxOf(seconds, 0)} s"
        seconds < 3600 -> "${seconds / 60} min"
        else -> String.format(java.util.Locale.ROOT, "%d h %02d min", seconds / 3600, seconds % 3600 / 60)
    }
}

/** View helpers for [View] visibility. */
internal fun View.shown(on: Boolean) { visibility = if (on) View.VISIBLE else View.GONE }
