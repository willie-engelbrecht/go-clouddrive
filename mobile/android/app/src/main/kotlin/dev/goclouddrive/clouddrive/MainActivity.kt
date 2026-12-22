package dev.goclouddrive.clouddrive

import android.content.ActivityNotFoundException
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.provider.MediaStore
import android.provider.OpenableColumns
import androidx.core.content.FileProvider
import androidx.core.content.IntentCompat
import android.Manifest
import android.content.pm.PackageManager
import dev.goclouddrive.clouddrive.core.ApiException
import dev.goclouddrive.clouddrive.core.Drive
import dev.goclouddrive.clouddrive.core.DriveProvider
import dev.goclouddrive.clouddrive.core.UntrustedCertException
import dev.goclouddrive.clouddrive.core.Api
import dev.goclouddrive.clouddrive.core.Workers
import io.flutter.embedding.android.FlutterFragmentActivity
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.EventChannel
import io.flutter.plugin.common.MethodCall
import io.flutter.plugin.common.MethodChannel
import java.io.File
import java.text.SimpleDateFormat
import java.util.Date
import java.util.Locale
import java.util.concurrent.Executors

/**
 * The Flutter UI's way to the core (Drive): a method channel for calls and
 * an event channel for "something changed". Calls run on background
 * threads. Also receives files shared from other apps.
 */
class MainActivity : FlutterFragmentActivity() {
    private val drive by lazy { Drive.get(this) }
    private val pool = Executors.newFixedThreadPool(3)
    private val thumbPool = Executors.newFixedThreadPool(2)
    private var events: EventChannel.EventSink? = null
    private var listener: ((String) -> Unit)? = null
    /** Files shared to Cloud Drive, copied in as they arrive (the sender's permission may not last): file, name. */
    @Volatile private var shared: List<Pair<File, String>> = emptyList()
    private var pickTarget: Pair<Long, String>? = null
    private var pickResult: MethodChannel.Result? = null
    private var cameraFile: File? = null

    companion object {
        private const val PICK = 1
        private const val CAMERA = 2
    }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        takeShare(intent)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        takeShare(intent)
    }

    /** Files shared to Cloud Drive (the Share menu of another app). */
    private fun takeShare(i: Intent?) {
        val uris = when (i?.action) {
            Intent.ACTION_SEND -> listOfNotNull(IntentCompat.getParcelableExtra(i, Intent.EXTRA_STREAM, Uri::class.java))
            Intent.ACTION_SEND_MULTIPLE -> IntentCompat.getParcelableArrayListExtra(i, Intent.EXTRA_STREAM, Uri::class.java).orEmpty()
            else -> return
        }
        if (uris.isEmpty()) return
        pool.execute {
            val dir = File(cacheDir, "shared-in").apply { mkdirs() }
            val got = uris.mapNotNull { uri ->
                try {
                    val f = File(dir, java.util.UUID.randomUUID().toString())
                    contentResolver.openInputStream(uri)?.use { s -> f.outputStream().use { s.copyTo(it) } } ?: return@mapNotNull null
                    f to nameOf(uri)
                } catch (e: Exception) {
                    android.util.Log.w("CloudDrive", "shared file $uri: $e")
                    null
                }
            }
            runOnUiThread {
                if (got.isEmpty()) {
                    events?.success("sharefailed"); return@runOnUiThread
                }
                shared.forEach { it.first.delete() }
                shared = got
                events?.success("share")
            }
        }
    }

    override fun onDestroy() {
        listener?.let { drive.removeListener(it) }
        listener = null
        super.onDestroy()
    }

    override fun onStart() {
        super.onStart()
        drive.onForeground()
    }

    override fun onStop() {
        drive.onBackground()
        super.onStop()
    }

    override fun configureFlutterEngine(flutterEngine: FlutterEngine) {
        super.configureFlutterEngine(flutterEngine)
        val m = flutterEngine.dartExecutor.binaryMessenger
        EventChannel(m, "gocd/events").setStreamHandler(object : EventChannel.StreamHandler {
            override fun onListen(arguments: Any?, sink: EventChannel.EventSink) {
                events = sink
                listener?.let { drive.removeListener(it) }
                listener = { e: String -> sink.success(e) }.also { drive.addListener(it) }
                if (shared.isNotEmpty()) sink.success("share")
            }

            override fun onCancel(arguments: Any?) {
                events = null
                listener?.let { drive.removeListener(it) }
                listener = null
            }
        })
        MethodChannel(m, "gocd/drive").setMethodCallHandler { call, result -> handle(call, result) }
    }

    private fun bg(result: MethodChannel.Result, pool: java.util.concurrent.ExecutorService = this.pool, f: () -> Any?) = pool.execute {
        try {
            val v = f()
            runOnUiThread { result.success(v) }
        } catch (e: UntrustedCertException) {
            runOnUiThread { result.error("untrusted", e.message, e.fingerprint) }
        } catch (e: ApiException) {
            runOnUiThread { result.error("api${e.status}", e.message, null) }
        } catch (e: Exception) {
            runOnUiThread { result.error("error", e.message ?: e.toString(), null) }
        }
    }

    private fun handle(call: MethodCall, result: MethodChannel.Result) {
        fun s(k: String) = call.argument<String>(k) ?: ""
        fun l(k: String) = (call.argument<Any>(k) as Number).toLong()
        fun i(k: String) = (call.argument<Any>(k) as Number).toInt()
        fun b(k: String) = call.argument<Boolean>(k) ?: false
        val d = drive
        when (call.method) {
            "status" -> bg(result) { d.status() }
            "settings" -> result.success(d.settings.toMap())
            "setSetting" -> {
                when (s("key")) {
                    "previewsWifiOnly" -> d.settings.previewsWifiOnly = b("value")
                    "offlineWifiOnly" -> d.settings.offlineWifiOnly = b("value")
                    "refreshHours" -> d.settings.refreshHours = i("value")
                    "vaultLockMinutes" -> d.settings.vaultLockMinutes = i("value")
                    "appLock" -> d.settings.appLock = b("value")
                }
                Workers.schedule(this)
                result.success(null)
            }
            "fingerprint" -> bg(result) { Api.fetchFingerprint(s("url")) }
            "signIn" -> bg(result) { d.signIn(s("url"), s("username"), s("token"), s("code"), s("pin")); d.status() }
            "unlock" -> bg(result) {
                d.unlock(s("passphrase"))
                Workers.schedule(this)
                d.refresh()
                d.onForeground()
                d.status()
            }
            "signOut" -> bg(result) { d.signOut(); null }
            "refresh" -> bg(result) { d.refresh(); null }
            "spaces" -> bg(result) { d.spaces() }
            "pinned" -> bg(result) { d.pinned() }
            "list" -> bg(result) { d.list(l("space"), s("parent"), s("sort"), b("asc"), s("kind"), i("offset"), i("limit")) }
            "starred" -> bg(result) { d.starred(s("sort"), b("asc"), s("kind"), i("offset"), i("limit")) }
            "thumbnail" -> bg(result, thumbPool) { d.thumbnail(l("space"), s("path")) }
            "open", "send" -> bg(result) {
                val f = d.decrypted(l("space"), s("path")) // decrypted here, with the app showing progress
                val uri = DriveProvider.uri(l("space"), s("path"))
                val mime = DriveProvider.mimeOf(f.name)
                val i = if (call.method == "open") Intent(Intent.ACTION_VIEW).setDataAndType(uri, mime)
                else Intent.createChooser(Intent(Intent.ACTION_SEND).setType(mime).putExtra(Intent.EXTRA_STREAM, uri)
                    .addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION), f.name)
                i.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION)
                runOnUiThread {
                    try {
                        startActivity(i)
                    } catch (e: ActivityNotFoundException) {
                        events?.success("noapp")
                    }
                }
                null
            }
            "setStar" -> bg(result) { d.setStar(l("space"), s("path"), b("on")); null }
            "setOffline" -> bg(result) { d.setOffline(l("space"), s("path"), b("on")); null }
            "mkdir" -> bg(result) { d.mkdir(l("space"), s("dir"), s("name")); null }
            "rename" -> bg(result) { d.rename(l("space"), s("path"), s("name")); null }
            "delete" -> bg(result) { d.delete(l("space"), s("path")); null }
            "unlockVault" -> bg(result) { d.unlockVault(l("space"), s("password")) }
            "lockVaults" -> bg(result) { d.lockVaults(); null }
            "sharedCount" -> result.success(shared.size)
            "uploadShared" -> {
                val files = shared
                shared = emptyList()
                bg(result) {
                    files.forEach { (f, name) -> d.enqueueUploadFile(l("space"), s("dir"), name, f, System.currentTimeMillis()) }
                    files.size
                }
            }
            "cancelShared" -> {
                shared.forEach { it.first.delete() }
                shared = emptyList(); result.success(null)
            }
            "pickUpload" -> {
                pickTarget = l("space") to s("dir")
                pickResult = result
                startActivityForResult(Intent(Intent.ACTION_OPEN_DOCUMENT).addCategory(Intent.CATEGORY_OPENABLE).setType("*/*")
                    .putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true), PICK)
            }
            "camera" -> {
                pickTarget = l("space") to s("dir")
                pickResult = result
                // The QR scanner declares the camera permission, so the camera app may only be asked once it is granted.
                if (checkSelfPermission(Manifest.permission.CAMERA) != PackageManager.PERMISSION_GRANTED) {
                    requestPermissions(arrayOf(Manifest.permission.CAMERA), CAMERA)
                } else startCamera()
            }
            else -> result.notImplemented()
        }
    }

    override fun onRequestPermissionsResult(requestCode: Int, permissions: Array<out String>, grantResults: IntArray) {
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
        if (requestCode != CAMERA) return
        if (grantResults.firstOrNull() == PackageManager.PERMISSION_GRANTED) startCamera()
        else {
            pickResult?.error("error", "Cloud Drive needs the camera permission to take photos.", null)
            pickResult = null
        }
    }

    private fun startCamera() {
        val f = File(cacheDir, "camera").apply { mkdirs() }.let { File(it, "IMG_" + SimpleDateFormat("yyyyMMdd_HHmmss", Locale.US).format(Date()) + ".jpg") }
        cameraFile = f
        val uri = FileProvider.getUriForFile(this, "$packageName.files", f)
        try {
            startActivityForResult(Intent(MediaStore.ACTION_IMAGE_CAPTURE).putExtra(MediaStore.EXTRA_OUTPUT, uri)
                .addFlags(Intent.FLAG_GRANT_WRITE_URI_PERMISSION), CAMERA)
        } catch (e: ActivityNotFoundException) {
            pickResult?.error("error", "No camera app found.", null)
            pickResult = null
        }
    }

    private fun nameOf(uri: Uri): String {
        contentResolver.query(uri, arrayOf(OpenableColumns.DISPLAY_NAME), null, null, null)?.use { c ->
            if (c.moveToFirst() && !c.isNull(0)) return c.getString(0)
        }
        return uri.lastPathSegment?.substringAfterLast('/') ?: "file"
    }

    private fun enqueue(target: Pair<Long, String>, uri: Uri) {
        val input = contentResolver.openInputStream(uri) ?: return
        drive.enqueueUpload(target.first, target.second, nameOf(uri), input, System.currentTimeMillis())
    }

    @Deprecated("startActivityForResult is enough here")
    override fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?) {
        super.onActivityResult(requestCode, resultCode, data)
        val result = pickResult ?: return
        val target = pickTarget ?: return
        pickResult = null
        if (resultCode != RESULT_OK) {
            cameraFile?.delete()
            result.success(0)
            return
        }
        when (requestCode) {
            PICK -> {
                val uris = data?.clipData?.let { c -> (0 until c.itemCount).map { c.getItemAt(it).uri } } ?: listOfNotNull(data?.data)
                bg(result) { uris.forEach { enqueue(target, it) }; uris.size }
            }
            CAMERA -> {
                val f = cameraFile ?: return result.success(0)
                cameraFile = null
                bg(result) { drive.enqueueUploadFile(target.first, target.second, f.name, f, System.currentTimeMillis()); 1 }
            }
        }
    }
}
