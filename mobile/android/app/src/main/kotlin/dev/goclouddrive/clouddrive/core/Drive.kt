package dev.goclouddrive.clouddrive.core

import android.content.Context
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.util.Log
import okhttp3.Response
import okhttp3.WebSocket
import okhttp3.WebSocketListener
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.io.IOException
import java.io.InputStream
import java.security.DigestOutputStream
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.Executors

/**
 * The phone's side of Go-CloudDrive: signing in, keys, the file lists,
 * transfers, offline copies and vaults. Used by the app's UI (through
 * MainActivity), the Files picker (DriveProvider) and background work
 * (Workers); all calls block, so run them off the main thread.
 */
class Drive private constructor(val ctx: Context) {
    val settings = Settings(ctx)
    val db = MetaDb(ctx)
    @Volatile var secrets: Secrets = Secrets.load(ctx)
        private set
    private val vaultKeys = ConcurrentHashMap<Long, ByteArray>()
    private val vaultNames = ConcurrentHashMap<Long, Crypto.Names>()
    private val syncLock = Any()
    private val main = Handler(Looper.getMainLooper())

    /** Events for the UI: "changed" (file lists), "account", "vaults", "uploads". */
    /** One per screen: sharing into the app opens a second MainActivity, and each must keep getting events. */
    private val listeners = java.util.concurrent.CopyOnWriteArraySet<(String) -> Unit>()

    fun addListener(l: (String) -> Unit) = listeners.add(l)
    fun removeListener(l: (String) -> Unit) = listeners.remove(l)

    companion object {
        private const val TAG = "CloudDrive"
        @Volatile private var instance: Drive? = null
        fun get(ctx: Context): Drive = instance ?: synchronized(this) {
            instance ?: Drive(ctx.applicationContext).also { instance = it }
        }

        fun join(dir: String, name: String) = if (dir.isEmpty()) name else "$dir/$name"
    }

    private val version: String by lazy {
        "android-" + try {
            ctx.packageManager.getPackageInfo(ctx.packageName, 0).versionName
        } catch (e: Exception) {
            "0"
        }
    }

    private val dirs = object {
        val offline get() = File(ctx.filesDir, "offline").apply { mkdirs() }
        val staging get() = File(ctx.filesDir, "staging").apply { mkdirs() }
        val thumbs get() = File(ctx.cacheDir, "thumbs").apply { mkdirs() }
        val open get() = File(ctx.cacheDir, "open").apply { mkdirs() }
        val tmp get() = File(ctx.cacheDir, "tmp").apply { mkdirs() }
    }

    init {
        // Decrypted copies never outlive the process that made them.
        dirs.open.deleteRecursively()
        dirs.tmp.deleteRecursively()
    }

    fun emit(event: String) {
        if (event != "uploads") DriveProvider.notifyChanged(this)
        main.post { for (l in listeners) l(event) }
    }

    @Volatile private var apiCache: Api? = null
    val api: Api
        get() {
            val a = apiCache
            if (a != null && a.base == settings.serverUrl.trimEnd('/')) return a
            return Api(settings.serverUrl, settings.pin, version).also { it.session = secrets.session; apiCache = it }
        }

    val signedIn get() = secrets.session.isNotEmpty() && settings.username.isNotEmpty()
    val unlocked get() = signedIn && secrets.master != null

    fun status() = mapOf(
        "signedIn" to signedIn, "unlocked" to unlocked, "username" to settings.username,
        "serverUrl" to settings.serverUrl, "readOnly" to settings.readOnly, "appLock" to settings.appLock,
        "version" to version.removePrefix("android-"),
        "uploads" to db.uploads().size,
    )

    // ---- account ----

    /** Signs in with a token or a pairing code from a QR code. */
    fun signIn(url: String, username: String, token: String, code: String, pin: String) {
        settings.serverUrl = url.trim().trimEnd('/')
        settings.pin = pin.lowercase()
        apiCache = null
        val a = api
        a.session = ""
        val device = (Build.MANUFACTURER.replaceFirstChar { it.uppercase() } + " " + Build.MODEL).take(100)
        val androidId = android.provider.Settings.Secure.getString(ctx.contentResolver, android.provider.Settings.Secure.ANDROID_ID).orEmpty()
        val r = a.login(username.trim(), token.trim(), code.trim(), device, Api.deviceKey(androidId, username.trim()))
        a.session = r.getString("session")
        secrets = Secrets(session = a.session).also { Secrets.save(ctx, it) }
        settings.username = username.trim()
        settings.readOnly = r.optBoolean("read_only")
        db.clearAll()
        setSpaces(r.getJSONArray("spaces"))
        val k = a.keys()
        if (k.optString("wrapped_master_key").isEmpty()) {
            signOut()
            throw IOException("This account has no encryption passphrase yet. Sign in on a computer with the Go-CloudDrive app first; it sets the passphrase.")
        }
        emit("account")
    }

    /** Unlocks the keys with the encryption passphrase. */
    fun unlock(passphrase: String) {
        val k = api.keys()
        val master = try {
            Crypto.unwrap(Crypto.deriveKEK(passphrase, Api.unb64(k.getString("salt"))), Api.unb64(k.getString("wrapped_master_key")))
        } catch (e: WrongKeyException) {
            throw IOException("Wrong passphrase.")
        }
        secrets = buildKeys(k, master).also { Secrets.save(ctx, it) }
        emit("account")
    }

    /** The keys of every space this user can open, from the server's wrapped copies. */
    private fun buildKeys(k: JSONObject, master: ByteArray): Secrets {
        val wp = k.optString("wrapped_private_key")
        if (wp.isEmpty()) throw IOException("This account has no key pair yet; sign in on a computer once more.")
        val priv = Crypto.unwrap(master, Api.unb64(wp))
        val vaults = db.spaces().filter { it.vault }.map { it.id }.toSet()
        val keys = mutableMapOf<Long, MutableMap<Long, ByteArray>>()
        fun each(field: String, f: (ByteArray) -> ByteArray) {
            val o = k.optJSONObject(field) ?: return
            for (s in o.keys()) {
                if (s.toLong() in vaults) continue // a vault's key needs its password too
                val vs = o.getJSONObject(s)
                for (v in vs.keys()) {
                    try {
                        keys.getOrPut(s.toLong()) { mutableMapOf() }[v.toLong()] = f(Api.unb64(vs.getString(v)))
                    } catch (e: Exception) {
                        Log.w(TAG, "key of space $s version $v: $e")
                    }
                }
            }
        }
        each("space_key_versions") { Crypto.unwrap(master, it) }
        each("sealed_space_keys") { Crypto.open(priv, it) }
        val cur = mutableMapOf<Long, Long>()
        val cv = k.optJSONObject("current_versions")
        for (s in keys.keys) cur[s] = cv?.optLong(s.toString(), 1)?.coerceAtLeast(1) ?: 1
        return Secrets(secrets.session, master, Api.unb64(k.getString("wrapped_master_key")), priv, k.optLong("epoch"), keys, cur)
    }

    fun signOut() {
        lockVaults()
        try {
            if (secrets.session.isNotEmpty()) api.logout()
        } catch (e: Exception) {
        }
        Workers.cancelAll(ctx)
        Secrets.clear(ctx)
        secrets = Secrets()
        apiCache = null
        db.clearAll()
        for (d in listOf(dirs.offline, dirs.staging, dirs.thumbs, dirs.open, dirs.tmp)) d.deleteRecursively()
        settings.clearAccount()
        emit("account")
    }

    private fun setSpaces(a: JSONArray) {
        db.setSpaces((0 until a.length()).map { a.getJSONObject(it) }.map {
            SpaceRow(it.getLong("id"), it.getString("name"), it.getString("kind"), it.optString("role"),
                it.optBoolean("read_only"), it.optBoolean("vault"), 0)
        })
    }

    // ---- file lists ----

    /**
     * Brings the file lists up to date: only what changed since the last
     * time is fetched. Locked vaults are skipped.
     */
    fun refresh() = synchronized(syncLock) {
        if (!unlocked) return
        val a = api
        setSpaces(a.spaces())
        checkKeys(a)
        if (!unlocked) return
        var changed = false
        for (s in db.spaces()) {
            val names = vaultNames[s.id]
            if (if (s.vault) names == null else secrets.keys[s.id] == null) continue
            var since = s.seq
            while (true) {
                val r = a.changes(s.id, since)
                val list = r.getJSONArray("entries")
                val entries = (0 until list.length()).mapNotNull {
                    val e = Entry.of(list.getJSONObject(it))
                    if (names == null) e else names.decrypt(e.path)?.let { p -> e.copy(path = p) }
                }
                val seq = r.optLong("seq", since)
                if (entries.isNotEmpty() || seq != since) {
                    db.apply(s.id, entries, seq)
                    changed = true
                }
                if (!r.optBoolean("has_more") || seq == since) break
                since = seq
            }
        }
        if (changed) emit("changed")
    }

    /** Rebuilds the keys when the server's changed: a new shared folder, or another device's passphrase change. */
    private fun checkKeys(a: Api) {
        val needs = db.spaces().any { !it.vault && secrets.keys[it.id] == null }
        val k = a.keys()
        val wm = Api.unb64(k.optString("wrapped_master_key", ""))
        val master = secrets.master ?: return
        if (!wm.contentEquals(secrets.wrappedMaster ?: ByteArray(0))) {
            secrets = Secrets(secrets.session).also { Secrets.save(ctx, it) } // the passphrase changed: ask for it
            emit("account")
            return
        }
        if (needs || k.optLong("epoch") != secrets.epoch) {
            secrets = buildKeys(k, master).also { Secrets.save(ctx, it) }
        }
    }

    private fun isUnder(p: String, dir: String) = dir.isEmpty() || p == dir || p.startsWith("$dir/")

    fun isOffline(space: Long, path: String, pinned: Set<String> = db.pinned(space)) = pinned.any { isUnder(path, it) }

    private fun thumbFile(r: Row) = File(dirs.thumbs, "${r.space}_${r.id}_${r.version}.jpg")
    private fun offlineFile(r: Row) = File(dirs.offline, "${r.space}_${r.id}_${r.version}.gcd")

    fun rowMap(r: Row, stars: Set<String>, pinned: Set<String>): Map<String, Any?> = mapOf(
        "space" to r.space, "path" to r.path, "name" to r.name, "isDir" to r.isDir, "size" to r.size,
        "mtime" to r.mtime, "kind" to r.kind, "starred" to (r.path in stars), "offline" to isOffline(r.space, r.path, pinned),
        "thumb" to thumbFile(r).takeIf { !r.isDir && it.exists() }?.path,
    )

    /** A page of a folder, as the app and the Files picker show it. */
    fun rows(space: Long, parent: String, sort: String, asc: Boolean, kind: String, offset: Int, limit: Int): List<Row> {
        val rows = db.list(space, parent, sort, asc, kind, offset, limit)
        if (parent.isEmpty() && db.space(space)?.kind == "personal") return rows.filterNot { mountParent(space, it) }
        return rows
    }

    fun list(space: Long, parent: String, sort: String, asc: Boolean, kind: String, offset: Int, limit: Int): List<Map<String, Any?>> {
        val stars = db.stars(space)
        val pinned = db.pinned(space)
        return rows(space, parent, sort, asc, kind, offset, limit).map { rowMap(it, stars, pinned) }
    }

    /**
     * The desktop client shows shared folders in Shared/ and vaults in
     * Vaults/ of its sync folder, and leaves those two folders, empty, in
     * the user's own files. The Shared tab shows them here, so empty ones
     * are left out.
     */
    private fun mountParent(space: Long, r: Row) =
        r.isDir && (r.name.equals("Shared", true) || r.name.equals("Vaults", true)) && db.list(space, r.path, "name", true, "", 0, 1).isEmpty()

    fun starred(sort: String, asc: Boolean, kind: String, offset: Int, limit: Int): List<Map<String, Any?>> {
        val rows = db.starred(sort, asc, kind, offset, limit)
        val stars = rows.map { it.space }.toSet().associateWith { db.stars(it) }
        val pinned = rows.map { it.space }.toSet().associateWith { db.pinned(it) }
        return rows.map { rowMap(it, stars[it.space]!!, pinned[it.space]!!) }
    }

    /** What is chosen to be kept offline. */
    fun pinned(): List<Map<String, Any?>> = db.pinnedAll().mapNotNull { (s, p) ->
        db.entry(s, p)?.let { rowMap(it, db.stars(s), db.pinned(s)) }
    }

    fun spaces(): List<Map<String, Any?>> = db.spaces().map {
        mapOf("id" to it.id, "name" to it.name, "kind" to it.kind, "role" to it.role, "readOnly" to (it.readOnly || it.role == "viewer" || settings.readOnly),
            "vault" to it.vault, "unlocked" to (vaultKeys[it.id] != null))
    }

    // ---- reading files ----

    private fun keyFor(r: Row): ByteArray {
        val s = db.space(r.space)
        if (s?.vault == true) return vaultKeys[r.space] ?: throw IOException("The vault is locked.")
        return secrets.keyOf(r.space, r.keyVersion) ?: throw IOException("This phone has no key for that file; refresh, or sign in again.")
    }

    /** The encrypted content: the offline copy, or downloaded into dst (its SHA-256 checked). */
    private fun cipherOf(r: Row, dst: File): File {
        offlineFile(r).takeIf { it.exists() }?.let { return it }
        val tmp = File(dst.path + ".part")
        val md = Crypto.sha256()
        api.download(r.space, r.id, r.version).use { src ->
            DigestOutputStream(tmp.outputStream(), md).use { src.copyTo(it, 64 * 1024) }
        }
        if (r.sha.isNotEmpty() && !Crypto.hex(md.digest()).equals(r.sha, true)) {
            tmp.delete()
            throw IOException("${r.name}: the download does not match its checksum")
        }
        tmp.renameTo(dst)
        return dst
    }

    /** Decrypts cipher into out and checks the content MAC. */
    private fun decrypt(r: Row, cipher: File, out: File) {
        val key = keyFor(r)
        val mac = Crypto.newContentMac(Crypto.macKey(key))
        val tmp = File(out.path + ".part")
        Crypto.DecryptStream(cipher.inputStream(), key).use { src ->
            tmp.outputStream().use { dst ->
                val buf = ByteArray(64 * 1024)
                while (true) {
                    val n = src.read(buf)
                    if (n < 0) break
                    mac.update(buf, 0, n)
                    dst.write(buf, 0, n)
                }
            }
        }
        if (r.mac.isNotEmpty() && !Crypto.hex(mac.doFinal()).equals(r.mac, true)) {
            tmp.delete()
            throw CorruptException()
        }
        tmp.renameTo(out)
    }

    /** A decrypted copy of a file, for opening it (in the cache; removed when the app starts or vaults lock). */
    fun decrypted(space: Long, path: String): File {
        val r = db.entry(space, path) ?: throw IOException("$path is no longer there")
        val dir = File(dirs.open, "${r.space}_${r.id}_${r.version}").apply { mkdirs() }
        val out = File(dir, r.name)
        if (out.exists()) return out
        val c = File(dirs.tmp, UUID.randomUUID().toString())
        try {
            decrypt(r, cipherOf(r, c), out)
        } finally {
            c.delete()
        }
        return out
    }

    /** A preview of a file (null: none can be made, or not now). */
    fun thumbnail(space: Long, path: String): String? {
        val r = db.entry(space, path) ?: return null
        val f = thumbFile(r)
        if (f.exists()) return f.path
        if (!Thumbs.supported(r) || !Thumbs.allowed(ctx, r, settings.previewsWifiOnly, offlineFile(r).exists())) return null
        val c = File(dirs.tmp, UUID.randomUUID().toString())
        val plain = File(dirs.tmp, UUID.randomUUID().toString() + "." + r.name.substringAfterLast('.', "bin"))
        return try {
            decrypt(r, cipherOf(r, c), plain)
            if (Thumbs.make(plain, r.kind, f)) {
                Thumbs.prune(dirs.thumbs)
                f.path
            } else null
        } catch (e: Exception) {
            Log.w(TAG, "preview of $path: $e")
            null
        } finally {
            c.delete(); plain.delete()
        }
    }

    // ---- offline copies ----

    fun setOffline(space: Long, path: String, on: Boolean) {
        db.setFlag("offline", space, path, on)
        if (on) Workers.syncOffline(ctx) else cleanOffline()
        emit("changed")
    }

    /** Downloads what is chosen to be offline and not here yet (encrypted, as the server stores it). */
    fun syncOffline() {
        for ((space, path) in db.pinnedAll()) {
            for (r in db.filesUnder(space, path)) {
                val f = offlineFile(r)
                if (f.exists()) continue
                val tmp = File(dirs.tmp, UUID.randomUUID().toString())
                cipherOf(r, tmp).renameTo(f)
            }
        }
        cleanOffline()
        emit("changed")
    }

    /** Removes offline copies nobody wants any more (no longer chosen, or an older version). */
    private fun cleanOffline() {
        val want = db.pinnedAll().flatMap { (s, p) -> db.filesUnder(s, p) }.map { offlineFile(it).name }.toSet()
        dirs.offline.listFiles()?.forEach { if (it.name !in want) it.delete() }
    }

    fun setStar(space: Long, path: String, on: Boolean) {
        db.setFlag("stars", space, path, on)
        emit("changed")
    }

    // ---- changing files ----

    private fun serverPath(space: Long, path: String) = vaultNames[space]?.encrypt(path) ?: path

    fun mkdir(space: Long, dir: String, name: String) {
        api.mkdir(space, serverPath(space, join(dir, name)))
        refresh()
    }

    fun rename(space: Long, path: String, name: String) {
        val r = db.entry(space, path) ?: throw IOException("$path is no longer there")
        val to = join(MetaDb.parentOf(path), name)
        api.move(space, serverPath(space, path), serverPath(space, to), r.version)
        db.renamed(space, path, to)
        refresh()
    }

    fun delete(space: Long, path: String) {
        val r = db.entry(space, path) ?: return
        api.delete(space, serverPath(space, path), r.version)
        db.setFlag("stars", space, path, false)
        db.setFlag("offline", space, path, false)
        refresh()
        cleanOffline()
    }

    /** Queues a file for upload into dir; it is copied first, so the source may go away. */
    fun enqueueUpload(space: Long, dir: String, name: String, src: InputStream, mtime: Long) {
        val f = File(dirs.staging, UUID.randomUUID().toString())
        src.use { s -> f.outputStream().use { s.copyTo(it, 64 * 1024) } }
        db.queueUpload(space, dir, name.replace('/', '_').ifBlank { "file" }, f.path, mtime)
        Workers.upload(ctx)
        emit("uploads")
    }

    /** Queues file (taken over: it is moved) for upload into dir. */
    fun enqueueUploadFile(space: Long, dir: String, name: String, file: File, mtime: Long) {
        val f = File(dirs.staging, UUID.randomUUID().toString())
        if (!file.renameTo(f)) {
            file.inputStream().use { enqueueUpload(space, dir, name, it, mtime) }
            file.delete()
            return
        }
        db.queueUpload(space, dir, name, f.path, mtime)
        Workers.upload(ctx)
        emit("uploads")
    }

    private fun uniqueName(names: Set<String>, name: String, n: Int): String {
        if (n == 0 && name !in names) return name
        val dot = name.lastIndexOf('.').takeIf { it > 0 } ?: name.length
        var i = maxOf(n, 1)
        while ("${name.substring(0, dot)} ($i)${name.substring(dot)}" in names) i++
        return "${name.substring(0, dot)} ($i)${name.substring(dot)}"
    }

    private val uploadLock = Any()

    /**
     * Uploads the queue. Returns false if some must wait (a locked vault, no
     * key). A file that fails stays queued and the rest still go; then the
     * error is thrown, one worth retrying soon if there is one. One at a
     * time: the background worker and the app may both start it.
     */
    fun processUploads(): Boolean = synchronized(uploadLock) {
        var all = true
        var failed: IOException? = null
        for (u in db.uploads()) {
            val src = File(u.file)
            if (!src.exists()) {
                db.uploadDone(u.id); continue
            }
            val space = db.space(u.space)
            if (space == null) {
                src.delete(); db.uploadDone(u.id); continue
            }
            val kk = if (space.vault) vaultKeys[u.space]?.let { 1L to it } else secrets.currentKey(u.space)
            if (kk == null) {
                all = false; continue
            }
            val (kv, key) = kk
            val cipher = File(dirs.tmp, UUID.randomUUID().toString())
            try {
                val mac = Crypto.newContentMac(Crypto.macKey(key))
                val md = Crypto.sha256()
                val zstd = src.inputStream().use { s -> Crypto.compressible(Crypto.sample(s)) }
                val out = DigestOutputStream(cipher.outputStream(), md)
                (if (zstd) Crypto.compressingEncrypt(out, key) else Crypto.EncryptStream(out, key)).use { enc ->
                    src.inputStream().use { s ->
                        val buf = ByteArray(64 * 1024)
                        while (true) {
                            val n = s.read(buf)
                            if (n < 0) break
                            mac.update(buf, 0, n)
                            enc.write(buf, 0, n)
                        }
                    }
                }
                val macHex = Crypto.hex(mac.doFinal())
                val shaHex = Crypto.hex(md.digest())
                val names = db.names(u.space, u.dir)
                var attempt = 0
                while (true) {
                    val path = join(u.dir, uniqueName(names, u.name, attempt))
                    val info = UploadInfo(serverPath(u.space, path), 0, src.length(), cipher.length(), u.mtime, macHex, shaHex, kv, if (zstd) "zstd" else "none")
                    try {
                        val e = api.upload(u.space, info, cipher)
                        db.apply(u.space, listOf(e.copy(path = path)), db.space(u.space)!!.seq)
                        break
                    } catch (e: ApiException) {
                        if (e.status != 409 || ++attempt > 50) throw e // 409: the name was taken meanwhile
                    }
                }
                src.delete()
                db.uploadDone(u.id)
                emit("uploads")
            } catch (e: IOException) {
                Log.w("CloudDrive", "upload ${u.name}: $e")
                if (failed == null || Workers.permanent(failed) && !Workers.permanent(e)) failed = e
            } finally {
                cipher.delete()
            }
        }
        emit("changed")
        failed?.let { throw it }
        return all
    }

    // ---- vaults ----

    fun unlockVault(space: Long, password: String): Boolean {
        val k = api.keys()
        val sealed = k.optJSONObject("sealed_space_keys")?.optJSONObject(space.toString())?.optString("1").orEmpty()
        if (sealed.isEmpty()) throw IOException("You no longer have access to this vault.")
        val priv = secrets.privateKey ?: throw IOException("Unlock with your passphrase first.")
        val locked = Crypto.open(priv, Api.unb64(sealed))
        var viaRecovery = false
        val key = try {
            Crypto.unlockKey(password, locked)
        } catch (e: WrongKeyException) {
            val rk = Crypto.normalizeRecoveryKey(password) ?: throw IOException("Wrong password.")
            val rec = Api.unb64(k.optJSONObject("vault_recovery")?.optString(space.toString()).orEmpty())
            if (rec.size <= Crypto.KEY_SIZE) throw IOException("Wrong password, and no recovery copy of this vault.")
            viaRecovery = true
            try {
                Crypto.open(Crypto.recoveryKeyPair(rk).second, rec.copyOfRange(Crypto.KEY_SIZE, rec.size))
            } catch (e: WrongKeyException) {
                throw IOException("Wrong recovery key.")
            }
        }
        vaultKeys[space] = key
        vaultNames[space] = Crypto.Names(key)
        db.forgetSpace(space, false)
        emit("vaults")
        refresh()
        return viaRecovery
    }

    /** Locks every vault: their keys, file lists and decrypted copies are dropped. */
    fun lockVaults() {
        if (vaultKeys.isEmpty()) return
        for (id in vaultKeys.keys.toList()) {
            vaultKeys.remove(id); vaultNames.remove(id)
            db.forgetSpace(id, false)
        }
        dirs.open.deleteRecursively()
        emit("vaults")
        emit("changed")
    }

    // ---- foreground: live updates, vault auto-lock ----

    private var ws: WebSocket? = null
    private var foreground = false
    private val io = Executors.newSingleThreadExecutor()
    private val lockTask = Runnable { lockVaults() }
    private val reconnect = Runnable { connect() }

    fun onForeground() {
        foreground = true
        main.removeCallbacks(lockTask)
        connect()
        io.execute { tryRefresh() }
    }

    fun onBackground() {
        foreground = false
        main.removeCallbacks(reconnect)
        ws?.close(1000, null)
        ws = null
        val m = settings.vaultLockMinutes
        if (m > 0) main.postDelayed(lockTask, m * 60_000L)
    }

    private fun tryRefresh() {
        try {
            refresh()
        } catch (e: Exception) {
            Log.w(TAG, "refresh: $e")
        }
    }

    /** The WebSocket is open only while the app is on screen; the server says when something changed. */
    private fun connect() {
        if (!foreground || ws != null || !unlocked) return
        ws = api.events(object : WebSocketListener() {
            override fun onMessage(webSocket: WebSocket, text: String) {
                io.execute { tryRefresh() }
            }

            override fun onFailure(webSocket: WebSocket, t: Throwable, response: Response?) {
                closed(webSocket)
            }

            override fun onClosed(webSocket: WebSocket, code: Int, reason: String) {
                closed(webSocket)
            }
        })
    }

    private fun closed(w: WebSocket) = main.post {
        if (ws === w) {
            ws = null
            if (foreground) main.postDelayed(reconnect, 30_000)
        }
    }
}
