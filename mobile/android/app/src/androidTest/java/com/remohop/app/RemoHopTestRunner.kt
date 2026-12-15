package com.remohop.app

import android.os.Bundle
import androidx.test.runner.AndroidJUnitRunner

/**
 * The instrumented tests' runner. On a fresh install the accessibility
 * service disclosure opens by itself over the main screen the first time
 * the app is opened (ControlConsent.introduceOnFirstOpen); tests that open
 * MainActivity for something else would find it in front. It is off for
 * them, and ControlDisclosureTest switches it on where it tests it.
 */
class RemoHopTestRunner : AndroidJUnitRunner() {
    override fun onCreate(arguments: Bundle?) {
        ControlConsent.introduceOnFirstOpen = false
        super.onCreate(arguments)
    }
}
