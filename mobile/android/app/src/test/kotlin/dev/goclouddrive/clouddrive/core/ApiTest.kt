package dev.goclouddrive.clouddrive.core

import okhttp3.Request
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Test
import java.io.IOException
import java.net.ConnectException
import java.net.SocketTimeoutException
import java.net.UnknownHostException

class ApiTest {
    private val r = Request.Builder().url("https://100.108.27.102:8443/api/v1/ping").build()

    @Test
    fun unreachableServerGetsAClearMessage() {
        val want = "Can't reach the server at 100.108.27.102. Check that this phone is on the same network or VPN as the server."
        for (e in listOf(ConnectException("Failed to connect to /100.108.27.102:8443"), UnknownHostException("cloud.example.com"),
            SocketTimeoutException("failed to connect to /100.108.27.102 (port 8443) after 15000ms"))) {
            assertEquals(want, Api.unreachable(r, e)?.message)
        }
        // Errors after connecting keep their own message.
        assertNull(Api.unreachable(r, SocketTimeoutException("timeout")))
        assertNull(Api.unreachable(r, IOException("unexpected end of stream")))
    }

    @Test
    fun deviceKeyIsStablePerPhoneAndUser() {
        val k = Api.deviceKey("a1b2c3", "alice")
        assertEquals(64, k.length)
        assertEquals(k, Api.deviceKey("a1b2c3", "alice"))
        assertNotEquals(k, Api.deviceKey("a1b2c3", "bob"))
        assertNotEquals(k, Api.deviceKey("ffff", "alice"))
        assertEquals("", Api.deviceKey("", "alice"))
    }
}
