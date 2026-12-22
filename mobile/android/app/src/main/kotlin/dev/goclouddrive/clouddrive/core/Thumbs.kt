package dev.goclouddrive.clouddrive.core

import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.pdf.PdfRenderer
import android.media.ThumbnailUtils
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.os.ParcelFileDescriptor
import android.util.Size
import java.io.File

/**
 * Previews, made on the phone: the server only has encrypted files. Making
 * one means downloading the file, so only small enough images, PDFs and
 * videos get one, by default only on Wi-Fi, and each only once.
 */
object Thumbs {
    private const val PX = 256
    private const val CACHE_BYTES = 200L shl 20

    fun supported(r: Row) = when (r.kind) {
        "image" -> r.size <= 15L shl 20 && r.name.substringAfterLast('.').lowercase() !in setOf("svg", "dng", "raw")
        "video" -> r.size <= 30L shl 20
        else -> r.name.endsWith(".pdf", true) && r.size <= 30L shl 20
    }

    fun unmetered(ctx: Context): Boolean {
        val cm = ctx.getSystemService(ConnectivityManager::class.java)
        val caps = cm.getNetworkCapabilities(cm.activeNetwork) ?: return false
        return caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_NOT_METERED)
    }

    /** Previews need no download for offline files; otherwise maybe only on Wi-Fi. */
    fun allowed(ctx: Context, r: Row, wifiOnly: Boolean, offline: Boolean) = offline || !wifiOnly || unmetered(ctx)

    /** Writes a preview of plain into out; false if none could be made. */
    fun make(plain: File, kind: String, out: File): Boolean {
        val bmp = when (kind) {
            "image" -> image(plain)
            "video" -> ThumbnailUtils.createVideoThumbnail(plain, Size(PX, PX), null)
            else -> pdf(plain)
        } ?: return false
        val tmp = File(out.path + ".part")
        tmp.outputStream().use { bmp.compress(Bitmap.CompressFormat.JPEG, 80, it) }
        return tmp.renameTo(out)
    }

    private fun image(f: File): Bitmap? {
        val o = BitmapFactory.Options().apply { inJustDecodeBounds = true }
        BitmapFactory.decodeFile(f.path, o)
        if (o.outWidth <= 0) return null
        var s = 1
        while (o.outWidth / (s * 2) >= PX && o.outHeight / (s * 2) >= PX) s *= 2
        val b = BitmapFactory.decodeFile(f.path, BitmapFactory.Options().apply { inSampleSize = s }) ?: return null
        return ThumbnailUtils.extractThumbnail(b, PX, PX)
    }

    private fun pdf(f: File): Bitmap? = ParcelFileDescriptor.open(f, ParcelFileDescriptor.MODE_READ_ONLY).use { fd ->
        PdfRenderer(fd).use { r ->
            if (r.pageCount == 0) return null
            r.openPage(0).use { p ->
                val w = PX
                val h = (PX.toFloat() * p.height / p.width).toInt().coerceIn(1, PX * 2)
                Bitmap.createBitmap(w, h, Bitmap.Config.ARGB_8888).also {
                    Canvas(it).drawColor(Color.WHITE)
                    p.render(it, null, null, PdfRenderer.Page.RENDER_MODE_FOR_DISPLAY)
                }
            }
        }
    }

    /** Keeps the cache under its limit, dropping the least recently made. */
    fun prune(dir: File) {
        val files = dir.listFiles()?.sortedBy { it.lastModified() } ?: return
        var total = files.sumOf { it.length() }
        for (f in files) {
            if (total <= CACHE_BYTES) break
            total -= f.length()
            f.delete()
        }
    }
}
