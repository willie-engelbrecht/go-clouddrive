package dev.goclouddrive.clouddrive.core

import android.content.Context

/** Settings that are not secret, in SharedPreferences. */
class Settings(ctx: Context) {
    private val p = ctx.getSharedPreferences("settings", Context.MODE_PRIVATE)

    var serverUrl: String
        get() = p.getString("server_url", "")!!
        set(v) = p.edit().putString("server_url", v).apply()
    var username: String
        get() = p.getString("username", "")!!
        set(v) = p.edit().putString("username", v).apply()
    /** Hex SHA-256 of a trusted self-signed server certificate; "" = the system decides. */
    var pin: String
        get() = p.getString("pin", "")!!
        set(v) = p.edit().putString("pin", v).apply()
    var readOnly: Boolean
        get() = p.getBoolean("read_only", false)
        set(v) = p.edit().putBoolean("read_only", v).apply()

    /** Previews are made only on unmetered networks (Wi-Fi). */
    var previewsWifiOnly: Boolean
        get() = p.getBoolean("previews_wifi_only", true)
        set(v) = p.edit().putBoolean("previews_wifi_only", v).apply()
    /** Offline files are refreshed in the background only on unmetered networks. */
    var offlineWifiOnly: Boolean
        get() = p.getBoolean("offline_wifi_only", true)
        set(v) = p.edit().putBoolean("offline_wifi_only", v).apply()
    var refreshHours: Int
        get() = p.getInt("refresh_hours", 6)
        set(v) = p.edit().putInt("refresh_hours", v).apply()
    /** Vaults lock this long after the app went to the background; 0 = when the app closes. */
    var vaultLockMinutes: Int
        get() = p.getInt("vault_lock_minutes", 5)
        set(v) = p.edit().putInt("vault_lock_minutes", v).apply()

    /** Opening the app needs a fingerprint, face or the screen lock. */
    var appLock: Boolean
        get() = p.getBoolean("app_lock", false)
        set(v) = p.edit().putBoolean("app_lock", v).apply()

    fun clearAccount() = p.edit().remove("username").remove("read_only").apply()

    fun toMap() = mapOf(
        "serverUrl" to serverUrl, "username" to username, "pin" to pin,
        "previewsWifiOnly" to previewsWifiOnly, "offlineWifiOnly" to offlineWifiOnly,
        "refreshHours" to refreshHours, "vaultLockMinutes" to vaultLockMinutes, "appLock" to appLock,
    )
}
