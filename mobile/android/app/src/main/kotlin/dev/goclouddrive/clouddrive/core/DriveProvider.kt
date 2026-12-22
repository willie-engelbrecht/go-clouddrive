package dev.goclouddrive.clouddrive.core

import android.content.res.AssetFileDescriptor
import android.database.Cursor
import android.database.MatrixCursor
import android.graphics.Point
import android.net.Uri
import android.os.CancellationSignal
import android.os.Handler
import android.os.HandlerThread
import android.os.ParcelFileDescriptor
import android.provider.DocumentsContract
import android.provider.DocumentsContract.Document
import android.provider.DocumentsContract.Root
import android.provider.DocumentsProvider
import android.webkit.MimeTypeMap
import dev.goclouddrive.clouddrive.R
import java.io.File
import java.io.FileNotFoundException
import java.util.UUID
import java.util.concurrent.ConcurrentHashMap
import java.util.concurrent.Executors

/**
 * Cloud Drive in Android's Files picker: other apps open files from it and
 * save files into it ("Save as", "Save to"). The lists come from the
 * phone's copy (MetaDb); new files are queued for upload when the app that
 * writes them closes them.
 *
 * Document ids: "root", "shared" (the shared folders), "s<space>:<path>".
 */
class DriveProvider : DocumentsProvider() {
    companion object {
        const val AUTHORITY = "dev.goclouddrive.clouddrive.documents"
        private const val ROOT = "root"
        private const val SHARED = "shared"
        private const val SHARED_NAME = "Shared folders"
        private val ROOT_COLS = arrayOf(Root.COLUMN_ROOT_ID, Root.COLUMN_FLAGS, Root.COLUMN_TITLE, Root.COLUMN_SUMMARY,
            Root.COLUMN_DOCUMENT_ID, Root.COLUMN_ICON, Root.COLUMN_MIME_TYPES)
        private val DOC_COLS = arrayOf(Document.COLUMN_DOCUMENT_ID, Document.COLUMN_MIME_TYPE, Document.COLUMN_DISPLAY_NAME,
            Document.COLUMN_LAST_MODIFIED, Document.COLUMN_FLAGS, Document.COLUMN_SIZE)

        fun docId(space: Long, path: String) = "s$space:$path"

        fun uri(space: Long, path: String): Uri = DocumentsContract.buildDocumentUri(AUTHORITY, docId(space, path))

        fun mimeOf(name: String): String =
            MimeTypeMap.getSingleton().getMimeTypeFromExtension(name.substringAfterLast('.', "").lowercase()) ?: "application/octet-stream"

        /** Tells the Files picker that lists or the account changed. */
        fun notifyChanged(d: Drive) {
            val r = d.ctx.contentResolver
            r.notifyChange(DocumentsContract.buildRootsUri(AUTHORITY), null)
            for (id in watched) r.notifyChange(DocumentsContract.buildChildDocumentsUri(AUTHORITY, id), null)
        }

        private val watched = ConcurrentHashMap.newKeySet<String>()
    }

    private val drive get() = Drive.get(context!!)
    private val bg = Executors.newSingleThreadExecutor()
    private val closer by lazy { Handler(HandlerThread("provider-close").apply { start() }.looper) }
    @Volatile private var lastRefresh = 0L
    /** Files being written or waiting for upload: their id -> where they go. */
    private val pending = ConcurrentHashMap<String, Pair<Long, String>>()

    override fun onCreate() = true

    private fun parse(id: String): Pair<Long, String> {
        if (!id.startsWith("s") || !id.contains(':')) throw FileNotFoundException(id)
        return id.substring(1, id.indexOf(':')).toLong() to id.substring(id.indexOf(':') + 1)
    }

    private fun personal() = drive.db.spaces().firstOrNull { it.kind == "personal" }

    private fun writable(space: Long): Boolean {
        val s = drive.db.space(space) ?: return false
        return !s.readOnly && s.role != "viewer" && !drive.settings.readOnly
    }

    override fun queryRoots(projection: Array<String>?): Cursor {
        val c = MatrixCursor(projection ?: ROOT_COLS)
        val d = drive
        if (!d.unlocked) return c
        c.newRow().add(Root.COLUMN_ROOT_ID, ROOT).add(Root.COLUMN_DOCUMENT_ID, ROOT)
            .add(Root.COLUMN_FLAGS, Root.FLAG_SUPPORTS_CREATE or Root.FLAG_SUPPORTS_IS_CHILD)
            .add(Root.COLUMN_TITLE, "Cloud Drive").add(Root.COLUMN_SUMMARY, d.settings.username)
            .add(Root.COLUMN_ICON, R.mipmap.ic_launcher).add(Root.COLUMN_MIME_TYPES, "*/*")
        return c
    }

    private fun addDir(c: MatrixCursor, id: String, name: String, canCreate: Boolean) {
        c.newRow().add(Document.COLUMN_DOCUMENT_ID, id).add(Document.COLUMN_MIME_TYPE, Document.MIME_TYPE_DIR)
            .add(Document.COLUMN_DISPLAY_NAME, name).add(Document.COLUMN_FLAGS, if (canCreate) Document.FLAG_DIR_SUPPORTS_CREATE else 0)
    }

    private fun addRow(c: MatrixCursor, r: Row) {
        if (r.isDir) {
            addDir(c, docId(r.space, r.path), r.name, writable(r.space)); return
        }
        var flags = 0
        if (File(context!!.cacheDir, "thumbs/${r.space}_${r.id}_${r.version}.jpg").exists()) flags = flags or Document.FLAG_SUPPORTS_THUMBNAIL
        c.newRow().add(Document.COLUMN_DOCUMENT_ID, docId(r.space, r.path)).add(Document.COLUMN_MIME_TYPE, mimeOf(r.name))
            .add(Document.COLUMN_DISPLAY_NAME, r.name).add(Document.COLUMN_LAST_MODIFIED, r.mtime)
            .add(Document.COLUMN_SIZE, r.size).add(Document.COLUMN_FLAGS, flags)
    }

    override fun queryDocument(documentId: String, projection: Array<String>?): Cursor {
        val c = MatrixCursor(projection ?: DOC_COLS)
        when (documentId) {
            ROOT -> addDir(c, ROOT, "Cloud Drive", personal() != null)
            SHARED -> addDir(c, SHARED, SHARED_NAME, false)
            else -> {
                val (space, path) = parse(documentId)
                val s = drive.db.space(space) ?: throw FileNotFoundException(documentId)
                if (path.isEmpty()) addDir(c, documentId, s.name, writable(space))
                else {
                    drive.db.entry(space, path)?.let {
                        pending.remove(documentId) // uploaded
                        addRow(c, it)
                        return c
                    }
                    pending[documentId]?.let {
                        c.newRow().add(Document.COLUMN_DOCUMENT_ID, documentId).add(Document.COLUMN_MIME_TYPE, mimeOf(path))
                            .add(Document.COLUMN_DISPLAY_NAME, path.substringAfterLast('/')).add(Document.COLUMN_FLAGS, Document.FLAG_SUPPORTS_WRITE)
                        return c
                    }
                    addRow(c, drive.db.entry(space, path) ?: throw FileNotFoundException(documentId))
                }
            }
        }
        return c
    }

    override fun queryChildDocuments(parentDocumentId: String, projection: Array<String>?, sortOrder: String?): Cursor {
        val c = MatrixCursor(projection ?: DOC_COLS)
        val d = drive
        when (parentDocumentId) {
            ROOT -> {
                personal()?.let { p -> d.rows(p.id, "", "name", true, "", 0, 100_000).forEach { addRow(c, it) } }
                if (d.db.spaces().any { it.kind != "personal" }) addDir(c, SHARED, SHARED_NAME, false)
            }
            SHARED -> for (s in d.spaces()) {
                if (s["kind"] == "personal" || (s["vault"] == true && s["unlocked"] != true)) continue
                addDir(c, docId(s["id"] as Long, ""), s["name"] as String, s["readOnly"] != true)
            }
            else -> {
                val (space, path) = parse(parentDocumentId)
                d.rows(space, path, "name", true, "", 0, 100_000).forEach { addRow(c, it) }
            }
        }
        watched.add(parentDocumentId)
        c.setNotificationUri(context!!.contentResolver, DocumentsContract.buildChildDocumentsUri(AUTHORITY, parentDocumentId))
        // Fetch what changed meanwhile, at most once a minute; the list updates when it arrives.
        if (System.currentTimeMillis() - lastRefresh > 60_000) {
            lastRefresh = System.currentTimeMillis()
            bg.execute {
                try {
                    d.refresh()
                    notifyChanged(d)
                } catch (e: Exception) {
                }
            }
        }
        return c
    }

    override fun isChildDocument(parentDocumentId: String, documentId: String): Boolean {
        if (parentDocumentId == ROOT) return true
        if (parentDocumentId == SHARED) return documentId.startsWith("s") && personal()?.let { !documentId.startsWith("s${it.id}:") } != false
        if (!documentId.startsWith("s")) return false
        val (ps, pp) = parse(parentDocumentId)
        val (s, p) = parse(documentId)
        return ps == s && (pp.isEmpty() || p.startsWith("$pp/"))
    }

    override fun createDocument(parentDocumentId: String, mimeType: String, displayName: String): String {
        val (space, dir) = when (parentDocumentId) {
            ROOT -> (personal() ?: throw FileNotFoundException("no personal space")).id to ""
            SHARED -> throw UnsupportedOperationException("choose a shared folder")
            else -> parse(parentDocumentId)
        }
        if (!writable(space)) throw SecurityException("read-only")
        val d = drive
        var name = displayName.replace('/', '_')
        if (mimeType != Document.MIME_TYPE_DIR && !name.contains('.')) {
            MimeTypeMap.getSingleton().getExtensionFromMimeType(mimeType)?.let { name += ".$it" }
        }
        val taken = d.db.names(space, dir) + pending.values.filter { it.first == space && MetaDb.parentOf(it.second) == dir }.map { it.second.substringAfterLast('/') }
        if (name in taken) {
            val dot = name.lastIndexOf('.').takeIf { it > 0 } ?: name.length
            var i = 1
            while ("${name.substring(0, dot)} ($i)${name.substring(dot)}" in taken) i++
            name = "${name.substring(0, dot)} ($i)${name.substring(dot)}"
        }
        val path = Drive.join(dir, name)
        if (mimeType == Document.MIME_TYPE_DIR) {
            d.mkdir(space, dir, name)
            return docId(space, path)
        }
        val id = docId(space, path)
        pending[id] = space to path
        return id
    }

    override fun openDocument(documentId: String, mode: String, signal: CancellationSignal?): ParcelFileDescriptor {
        val target = pending[documentId]
        if (target != null) {
            // A new file: written here, uploaded when the writer closes it.
            val f = File(context!!.cacheDir, "provider-" + UUID.randomUUID())
            f.createNewFile()
            return ParcelFileDescriptor.open(f, ParcelFileDescriptor.parseMode(mode), closer) { e ->
                if (e == null) {
                    val (space, path) = target
                    drive.enqueueUploadFile(space, MetaDb.parentOf(path), path.substringAfterLast('/'), f, System.currentTimeMillis())
                } else {
                    pending.remove(documentId); f.delete()
                }
            }
        }
        if (mode != "r") throw UnsupportedOperationException("files in Cloud Drive are opened for reading; save a new file instead")
        val (space, path) = parse(documentId)
        signal?.throwIfCanceled()
        val f = try {
            drive.decrypted(space, path)
        } catch (e: Exception) {
            throw FileNotFoundException(e.message)
        }
        return ParcelFileDescriptor.open(f, ParcelFileDescriptor.MODE_READ_ONLY)
    }

    override fun openDocumentThumbnail(documentId: String, sizeHint: Point?, signal: CancellationSignal?): AssetFileDescriptor {
        val (space, path) = parse(documentId)
        val t = drive.thumbnail(space, path) ?: throw FileNotFoundException("no preview")
        val pfd = ParcelFileDescriptor.open(File(t), ParcelFileDescriptor.MODE_READ_ONLY)
        return AssetFileDescriptor(pfd, 0, AssetFileDescriptor.UNKNOWN_LENGTH)
    }
}
