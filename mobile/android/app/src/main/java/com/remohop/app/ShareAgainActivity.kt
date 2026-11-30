package com.remohop.app

import android.content.Context
import android.content.Intent
import android.media.projection.MediaProjectionConfig
import android.media.projection.MediaProjectionManager
import android.os.Build
import android.os.Bundle
import androidx.activity.result.contract.ActivityResultContracts
import androidx.appcompat.app.AppCompatActivity

/**
 * Unattended access lost its screen sharing (the system ended the
 * projection: the status bar chip's stop, or the phone locking on Android
 * 15 QPR1 and later): the ongoing notification's "Share again" opens this,
 * an invisible window that shows only Android's screen sharing prompt. If
 * the owner allows it, [HostService] holds the new projection, paused,
 * and the allowed devices come back without asking again; otherwise
 * nothing changes and they are still asked.
 *
 * Android 14 and later need this consent for every new projection; there
 * is no way to renew it without the owner.
 */
class ShareAgainActivity : AppCompatActivity() {
    private val consent = registerForActivityResult(ActivityResultContracts.StartActivityForResult()) { r ->
        val data = r.data
        if (r.resultCode == RESULT_OK && data != null && HostMode.state.on && !ScreenCapture.active) {
            Diag.log("screen: the owner allowed screen capture again; unattended access resumes")
            HostService.project(this, r.resultCode, data)
        } else {
            Diag.log("screen: screen capture was not allowed again; allowed devices are still asked")
        }
        finish()
    }

    override fun attachBaseContext(newBase: Context) {
        super.attachBaseContext(Lang.wrap(newBase))
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        Core.init(this)
        // Recreated while the prompt is up: its result comes to [consent].
        if (savedInstanceState != null) return
        val mpm = getSystemService(MediaProjectionManager::class.java)
        if (!HostMode.state.on || ScreenCapture.active || mpm == null) {
            finish()
            return
        }
        Diag.log("screen: asking to share the screen again for unattended access")
        consent.launch(screenCaptureIntent(mpm))
    }

    companion object {
        fun intent(context: Context): Intent = Intent(context, ShareAgainActivity::class.java)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
    }
}

/** Android's screen sharing prompt for the whole screen (Android 14 otherwise offers a single app). */
internal fun screenCaptureIntent(mpm: MediaProjectionManager): Intent =
    if (Build.VERSION.SDK_INT >= 34) mpm.createScreenCaptureIntent(MediaProjectionConfig.createConfigForDefaultDisplay())
    else mpm.createScreenCaptureIntent()
