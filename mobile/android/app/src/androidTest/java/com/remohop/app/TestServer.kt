package com.remohop.app

import androidx.test.platform.app.InstrumentationRegistry
import com.remohop.app.core.remohopcore.Remohopcore
import org.json.JSONObject

/** The rendezvous server choice for tests. */
object TestServer {
    fun mode(): String = JSONObject(Remohopcore.serverChoiceJSON()).optString("mode")

    /**
     * Makes sure a choice was made, so the first start's question does not
     * cover the page a test drives: "none" unless one is chosen already.
     */
    fun chosen() {
        Core.init(InstrumentationRegistry.getInstrumentation().targetContext)
        if (mode() == SettingsActivity.SERVER_UNSET) Remohopcore.setServerJSON(SettingsActivity.SERVER_NONE, "")
    }

    /** Nothing chosen yet: no server, and "none" not chosen either. */
    fun unset() {
        Core.init(InstrumentationRegistry.getInstrumentation().targetContext)
        Remohopcore.setServerJSON(SettingsActivity.SERVER_CUSTOM, "unset.example.net")
        Remohopcore.setSetting("signal", "")
    }
}
