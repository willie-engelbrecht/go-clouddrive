package dev.goclouddrive.clouddrive.core

import okhttp3.MediaType.Companion.toMediaType
import okhttp3.OkHttpClient
import okhttp3.Request
import okhttp3.RequestBody
import okhttp3.RequestBody.Companion.toRequestBody
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import okio.BufferedSink
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.io.InputStream
import java.io.RandomAccessFile
import java.net.ConnectException
import java.net.NoRouteToHostException
import java.net.SocketTimeoutException
import java.net.URLEncoder
import java.net.UnknownHostException
import java.security.MessageDigest
import java.security.cert.X509Certificate
import java.util.Base64
import java.util.concurrent.TimeUnit
import javax.net.ssl.SSLContext
import javax.net.ssl.SSLPeerUnverifiedException
import javax.net.ssl.TrustManagerFactory
import javax.net.ssl.X509TrustManager

/** An error answer of the server. */
class ApiException(val status: Int, message: String) : IOException(message)

/** The server's certificate is not trusted; fingerprint is what it presented. */
class UntrustedCertException(val fingerprint: String) : IOException("the server's certificate is not trusted")

/** A file of a space, as the server describes it (proto.FileEntry). */
data class Entry(
    val id: Long, val path: String, val isDir: Boolean, val size: Long, val mtime: Long, val version: Long,
    val deleted: Boolean, val seq: Long, val mac: String, val sha: String, val keyVersion: Long,
) {
    companion object {
        fun of(j: JSONObject) = Entry(
            j.optLong("id"), j.getString("path"), j.optBoolean("is_dir"), j.optLong("size"), j.optLong("mtime"),
            j.optLong("version"), j.optBoolean("deleted"), j.optLong("seq"), j.optString("content_mac"),
            j.optString("cipher_sha256"), j.optLong("key_version"),
        )
    }
}

/** What an upload declares in its headers. */
class UploadInfo(
    val path: String, val baseVersion: Long, val plainSize: Long, val cipherSize: Long, val mtime: Long,
    val mac: String, val sha: String, val keyVersion: Long,
    val compression: String = "", // "zstd" or "none": the content was checked; empty: an upload from before compression
)

/** The Go-CloudDrive HTTP API (internal/server/api), as the desktop client's apiclient uses it. */
class Api(base: String, pin: String, private val version: String) {
    val base = base.trimEnd('/')
    @Volatile var session = ""
    private val http: OkHttpClient = client(pin).build()

    companion object {
        const val PREFIX = "/api/v1"

        /**
         * Lets the server know this phone when it signs in again, also after a
         * reinstall (see the Go proto.LoginRequest): a hash of Android's ID for
         * this app on this phone, and the user. "" without an ID.
         */
        fun deviceKey(androidId: String, username: String): String {
            if (androidId.isEmpty()) return ""
            val h = MessageDigest.getInstance("SHA-256").digest("gocd-device-v1\u0000$androidId\u0000android\u0000$username".toByteArray())
            return h.joinToString("") { "%02x".format(it) }
        }
        const val RESUMABLE_THRESHOLD = 8L shl 20
        const val CHUNK = 4L shl 20
        private val JSON = "application/json".toMediaType()
        private val OCTET = "application/octet-stream".toMediaType()

        fun fingerprint(c: X509Certificate) = Crypto.hex(MessageDigest.getInstance("SHA-256").digest(c.encoded))

        private fun systemTrust(): X509TrustManager {
            val f = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm())
            f.init(null as java.security.KeyStore?)
            return f.trustManagers.filterIsInstance<X509TrustManager>().first()
        }

        /**
         * With a pin only the certificate whose SHA-256 it is is accepted
         * (the host name is not checked, as in the desktop client);
         * without, the system's trust decides.
         */
        fun client(pin: String): OkHttpClient.Builder {
            val b = OkHttpClient.Builder().connectTimeout(20, TimeUnit.SECONDS).readTimeout(60, TimeUnit.SECONDS)
                .writeTimeout(60, TimeUnit.SECONDS)
            if (pin.isEmpty()) return b
            val tm = object : X509TrustManager {
                override fun checkClientTrusted(chain: Array<X509Certificate>, authType: String) = throw SSLPeerUnverifiedException("no")
                override fun checkServerTrusted(chain: Array<X509Certificate>, authType: String) {
                    if (chain.isEmpty() || !fingerprint(chain[0]).equals(pin, true)) throw UntrustedCertException(chain.firstOrNull()?.let { fingerprint(it) } ?: "")
                }
                override fun getAcceptedIssuers() = arrayOf<X509Certificate>()
            }
            val ctx = SSLContext.getInstance("TLS").apply { init(null, arrayOf(tm), null) }
            return b.sslSocketFactory(ctx.socketFactory, tm).hostnameVerifier { _, _ -> true }
        }

        /** The certificate a server presents, without trusting it; null if the system trusts it already. */
        fun fetchFingerprint(url: String): String? {
            var seen = ""
            val tm = object : X509TrustManager {
                override fun checkClientTrusted(chain: Array<X509Certificate>, authType: String) {}
                override fun checkServerTrusted(chain: Array<X509Certificate>, authType: String) {
                    seen = fingerprint(chain[0])
                    try {
                        systemTrust().checkServerTrusted(chain, authType)
                        seen = ""
                    } catch (e: Exception) {
                    }
                }
                override fun getAcceptedIssuers() = arrayOf<X509Certificate>()
            }
            val ctx = SSLContext.getInstance("TLS").apply { init(null, arrayOf(tm), null) }
            val c = OkHttpClient.Builder().sslSocketFactory(ctx.socketFactory, tm).hostnameVerifier { _, _ -> true }
                .connectTimeout(15, TimeUnit.SECONDS).build()
            val r = Request.Builder().url(url.trimEnd('/') + "$PREFIX/ping").build()
            try {
                c.newCall(r).execute().close()
            } catch (e: IOException) {
                throw unreachable(r, e) ?: e
            }
            return seen.ifEmpty { null }
        }

        /** A clear message when the phone cannot connect to the server at all; null for other errors. */
        fun unreachable(r: Request, e: IOException): IOException? {
            val cannotConnect = e is ConnectException || e is NoRouteToHostException || e is UnknownHostException ||
                (e is SocketTimeoutException && e.message?.startsWith("failed to connect", true) == true)
            if (!cannotConnect) return null
            return IOException("Can't reach the server at ${r.url.host}. " +
                "Check that this phone is on the same network or VPN as the server.", e)
        }

        fun b64(b: ByteArray): String = Base64.getEncoder().encodeToString(b)
        fun unb64(s: String): ByteArray = Base64.getDecoder().decode(s)
        fun q(s: String): String = URLEncoder.encode(s, "UTF-8").replace("+", "%20")
    }

    private fun req(path: String): Request.Builder {
        val b = Request.Builder().url(base + PREFIX + path).header("X-Gocd-Version", version)
        if (session.isNotEmpty()) b.header("Authorization", "Bearer $session")
        return b
    }

    private fun send(r: Request): Response {
        val resp = try {
            http.newCall(r).execute()
        } catch (e: IOException) {
            var c: Throwable? = e
            while (c != null) {
                if (c is UntrustedCertException) throw c
                c = c.cause
            }
            throw unreachable(r, e) ?: e
        }
        if (!resp.isSuccessful) {
            val body = resp.body?.string() ?: ""
            resp.close()
            val msg = try {
                JSONObject(body).getString("error")
            } catch (e: Exception) {
                body.ifBlank { "HTTP ${resp.code}" }
            }
            throw ApiException(resp.code, msg)
        }
        return resp
    }

    private fun json(method: String, path: String, body: JSONObject? = null): String {
        val rb = body?.toString()?.toRequestBody(JSON) ?: if (method == "GET" || method == "DELETE") null else ByteArray(0).toRequestBody(JSON)
        send(req(path).method(method, rb).build()).use { return it.body?.string() ?: "" }
    }

    fun login(username: String, token: String, pairingCode: String, device: String, deviceKey: String): JSONObject {
        val b = JSONObject().put("username", username).put("device_name", device).put("os", "android")
        if (deviceKey.isNotEmpty()) b.put("device_key", deviceKey)
        if (pairingCode.isNotEmpty()) b.put("pairing_code", pairingCode) else b.put("token", token)
        return JSONObject(json("POST", "/login", b))
    }

    fun logout() = json("POST", "/logout")
    fun spaces() = JSONArray(json("GET", "/spaces"))
    fun keys() = JSONObject(json("GET", "/keys"))

    fun changes(space: Long, since: Long): JSONObject = JSONObject(json("GET", "/spaces/$space/changes?since=$since&limit=1000"))

    fun download(space: Long, id: Long, version: Long): InputStream =
        send(req("/spaces/$space/files/$id/content?version=$version").build()).body!!.byteStream()

    fun mkdir(space: Long, path: String) = json("POST", "/spaces/$space/mkdir", JSONObject().put("path", path))

    fun move(space: Long, from: String, to: String, base: Long): JSONObject =
        JSONObject(json("POST", "/spaces/$space/move", JSONObject().put("from", from).put("to", to).put("base_version", base)))

    fun delete(space: Long, path: String, base: Long) = json("DELETE", "/spaces/$space/files?path=${q(path)}&base_version=$base")

    private fun Request.Builder.uploadHeaders(i: UploadInfo) = header("X-Gocd-Plain-Size", i.plainSize.toString())
        .header("X-Gocd-Mtime", i.mtime.toString()).header("X-Gocd-Content-Mac", i.mac)
        .header("X-Gocd-Cipher-Sha256", i.sha).header("X-Gocd-Key-Version", maxOf(i.keyVersion, 1).toString())
        .apply {
            if (i.compression != "") header("X-Gocd-Compression", i.compression).header("X-Gocd-Cipher-Size", i.cipherSize.toString())
        }

    private fun fileBody(f: File, offset: Long, n: Long) = object : RequestBody() {
        override fun contentType() = OCTET
        override fun contentLength() = n
        override fun writeTo(sink: BufferedSink) {
            RandomAccessFile(f, "r").use { raf ->
                raf.seek(offset)
                val buf = ByteArray(64 * 1024)
                var left = n
                while (left > 0) {
                    val r = raf.read(buf, 0, minOf(buf.size.toLong(), left).toInt())
                    if (r < 0) throw IOException("file shrank")
                    sink.write(buf, 0, r)
                    left -= r
                }
            }
        }
    }

    /** Uploads the encrypted file cipher; large files go in resumable chunks. */
    fun upload(space: Long, info: UploadInfo, cipher: File): Entry {
        val query = "?path=${q(info.path)}&base_version=${info.baseVersion}"
        if (info.cipherSize > RESUMABLE_THRESHOLD) {
            val st = JSONObject(send(req("/spaces/$space/uploads$query").uploadHeaders(info).post(ByteArray(0).toRequestBody(JSON)).build()).use { it.body!!.string() })
            val sess = "/spaces/$space/uploads/${st.getString("id")}"
            var offset = 0L
            var failures = 0
            while (offset < info.cipherSize) {
                val n = minOf(CHUNK, info.cipherSize - offset)
                try {
                    val r = send(req("$sess?offset=$offset").put(fileBody(cipher, offset, n)).build()).use { JSONObject(it.body!!.string()) }
                    offset = r.getLong("received")
                    failures = 0
                } catch (e: IOException) {
                    if (e is ApiException && e.status != 416 && e.status < 500) throw e
                    if (++failures > 8) throw e
                    Thread.sleep(minOf(1L shl failures, 30L) * 500)
                    try {
                        offset = JSONObject(json("GET", sess)).getLong("received")
                    } catch (e2: IOException) {
                    }
                }
            }
            return Entry.of(JSONObject(json("POST", "$sess/commit")))
        }
        send(req("/spaces/$space/files$query").uploadHeaders(info).put(fileBody(cipher, 0, info.cipherSize)).build())
            .use { return Entry.of(JSONObject(it.body!!.string())) }
    }

    /** Opens the change notification WebSocket. */
    fun events(listener: WebSocketListener): WebSocket {
        val u = base.replaceFirst("http", "ws") + PREFIX + "/ws"
        val r = Request.Builder().url(u).header("Authorization", "Bearer $session").header("X-Gocd-Version", version).build()
        return http.newBuilder().pingInterval(0, TimeUnit.SECONDS).build().newWebSocket(r, listener)
    }
}
