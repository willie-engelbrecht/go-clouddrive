package dev.goclouddrive.clouddrive.core

import android.content.ContentValues
import android.content.Context
import android.database.sqlite.SQLiteDatabase
import android.database.sqlite.SQLiteOpenHelper

/** A space of the user (proto.Space). */
data class SpaceRow(
    val id: Long, val name: String, val kind: String, val role: String, val readOnly: Boolean, val vault: Boolean, val seq: Long,
)

/** A file or folder as the phone knows it. */
data class Row(
    val space: Long, val path: String, val name: String, val id: Long, val isDir: Boolean, val size: Long, val mtime: Long,
    val version: Long, val keyVersion: Long, val mac: String, val sha: String, val kind: String,
)

/** A file waiting to be uploaded. */
data class UploadRow(val id: Long, val space: Long, val dir: String, val name: String, val file: String, val mtime: Long)

/**
 * The phone's copy of the server's file lists (only metadata), stars,
 * offline choices and the upload queue. Listing, sorting and filtering are
 * queries here: they cost no network.
 */
class MetaDb(ctx: Context) : SQLiteOpenHelper(ctx, "meta.db", null, 1) {
    override fun onConfigure(db: SQLiteDatabase) {
        db.enableWriteAheadLogging()
    }

    override fun onCreate(db: SQLiteDatabase) {
        db.execSQL("""CREATE TABLE spaces (id INTEGER PRIMARY KEY, name TEXT NOT NULL, kind TEXT NOT NULL, role TEXT NOT NULL,
            read_only INTEGER NOT NULL, vault INTEGER NOT NULL, seq INTEGER NOT NULL DEFAULT 0)""")
        db.execSQL("""CREATE TABLE entries (space INTEGER NOT NULL, path TEXT NOT NULL, parent TEXT NOT NULL, name TEXT NOT NULL,
            id INTEGER NOT NULL, is_dir INTEGER NOT NULL, size INTEGER NOT NULL, mtime INTEGER NOT NULL, version INTEGER NOT NULL,
            key_version INTEGER NOT NULL, mac TEXT NOT NULL, sha TEXT NOT NULL, kind TEXT NOT NULL, PRIMARY KEY (space, path))""")
        db.execSQL("CREATE INDEX entries_parent ON entries (space, parent)")
        db.execSQL("CREATE TABLE stars (space INTEGER NOT NULL, path TEXT NOT NULL, PRIMARY KEY (space, path))")
        db.execSQL("CREATE TABLE offline (space INTEGER NOT NULL, path TEXT NOT NULL, PRIMARY KEY (space, path))")
        db.execSQL("""CREATE TABLE uploads (id INTEGER PRIMARY KEY AUTOINCREMENT, space INTEGER NOT NULL, dir TEXT NOT NULL,
            name TEXT NOT NULL, file TEXT NOT NULL, mtime INTEGER NOT NULL)""")
    }

    override fun onUpgrade(db: SQLiteDatabase, old: Int, new: Int) {}

    // ---- spaces ----

    fun spaces(): List<SpaceRow> = readableDatabase.rawQuery("SELECT id,name,kind,role,read_only,vault,seq FROM spaces ORDER BY kind DESC, name", null).use { c ->
        generateSequence { if (c.moveToNext()) SpaceRow(c.getLong(0), c.getString(1), c.getString(2), c.getString(3), c.getInt(4) != 0, c.getInt(5) != 0, c.getLong(6)) else null }.toList()
    }

    fun space(id: Long) = spaces().firstOrNull { it.id == id }

    /** Makes the spaces table what the server lists; removed spaces lose their entries too. */
    fun setSpaces(list: List<SpaceRow>) = writableDatabase.run {
        beginTransaction()
        try {
            val keep = list.map { it.id }.toSet()
            for (s in spaces()) if (s.id !in keep) forgetSpace(s.id, true)
            for (s in list) {
                val v = ContentValues().apply {
                    put("id", s.id); put("name", s.name); put("kind", s.kind); put("role", s.role)
                    put("read_only", s.readOnly); put("vault", s.vault)
                }
                if (update("spaces", v, "id=?", arrayOf(s.id.toString())) == 0) insert("spaces", null, v.apply { put("seq", 0) })
            }
            setTransactionSuccessful()
        } finally {
            endTransaction()
        }
    }

    /** Drops what the phone knows of a space's files (a vault that locked, or a space that is gone). */
    fun forgetSpace(id: Long, all: Boolean) = writableDatabase.run {
        val a = arrayOf(id.toString())
        delete("entries", "space=?", a)
        update("spaces", ContentValues().apply { put("seq", 0) }, "id=?", a)
        if (all) {
            delete("spaces", "id=?", a); delete("stars", "space=?", a); delete("offline", "space=?", a)
        }
    }

    /** Applies a page of changes and moves the space's cursor to seq. */
    fun apply(space: Long, entries: List<Entry>, seq: Long) = writableDatabase.run {
        beginTransaction()
        try {
            for (e in entries) {
                if (e.deleted) {
                    delete("entries", "space=? AND path=?", arrayOf(space.toString(), e.path))
                    continue
                }
                val name = e.path.substringAfterLast('/')
                insertWithOnConflict("entries", null, ContentValues().apply {
                    put("space", space); put("path", e.path); put("parent", parentOf(e.path)); put("name", name)
                    put("id", e.id); put("is_dir", e.isDir); put("size", e.size); put("mtime", e.mtime)
                    put("version", e.version); put("key_version", e.keyVersion); put("mac", e.mac); put("sha", e.sha)
                    put("kind", if (e.isDir) "folder" else kindOf(name))
                }, SQLiteDatabase.CONFLICT_REPLACE)
            }
            update("spaces", ContentValues().apply { put("seq", seq) }, "id=?", arrayOf(space.toString()))
            setTransactionSuccessful()
        } finally {
            endTransaction()
        }
    }

    // ---- entries ----

    private val cols = "e.space,e.path,e.name,e.id,e.is_dir,e.size,e.mtime,e.version,e.key_version,e.mac,e.sha,e.kind"

    private fun rows(sql: String, args: Array<String>): List<Row> = readableDatabase.rawQuery(sql, args).use { c ->
        generateSequence {
            if (c.moveToNext()) Row(c.getLong(0), c.getString(1), c.getString(2), c.getLong(3), c.getInt(4) != 0, c.getLong(5),
                c.getLong(6), c.getLong(7), c.getLong(8), c.getString(9), c.getString(10), c.getString(11)) else null
        }.toList()
    }

    fun entry(space: Long, path: String) = rows("SELECT $cols FROM entries e WHERE space=? AND path=?", arrayOf(space.toString(), path)).firstOrNull()

    private fun order(sort: String, asc: Boolean): String {
        val d = if (asc) "ASC" else "DESC"
        val by = when (sort) {
            "modified" -> "e.mtime $d, e.name COLLATE NOCASE"
            "size" -> "e.size $d, e.name COLLATE NOCASE"
            else -> "e.name COLLATE NOCASE $d"
        }
        return "ORDER BY e.is_dir DESC, $by"
    }

    private fun filter(kind: String) = when (kind) {
        "", "all" -> ""
        else -> " AND e.kind='" + kind.filter { it.isLetter() } + "'"
    }

    /** One page of a folder. */
    fun list(space: Long, parent: String, sort: String, asc: Boolean, kind: String, offset: Int, limit: Int) =
        rows("SELECT $cols FROM entries e WHERE e.space=? AND e.parent=?${filter(kind)} ${order(sort, asc)} LIMIT $limit OFFSET $offset",
            arrayOf(space.toString(), parent))

    /** One page of the starred files and folders of every space. */
    fun starred(sort: String, asc: Boolean, kind: String, offset: Int, limit: Int) =
        rows("SELECT $cols FROM entries e JOIN stars s ON s.space=e.space AND s.path=e.path WHERE 1=1${filter(kind)} ${order(sort, asc)} LIMIT $limit OFFSET $offset", arrayOf())

    /** The files at or under path (path "" = the whole space). */
    fun filesUnder(space: Long, path: String): List<Row> =
        rows("SELECT $cols FROM entries e WHERE e.space=? AND e.is_dir=0 AND (?='' OR e.path=? OR e.path LIKE ? ESCAPE '\\')",
            arrayOf(space.toString(), path, path, like(path) + "/%"))

    fun names(space: Long, parent: String): Set<String> = readableDatabase.rawQuery("SELECT name FROM entries WHERE space=? AND parent=?",
        arrayOf(space.toString(), parent)).use { c -> generateSequence { if (c.moveToNext()) c.getString(0) else null }.toSet() }

    // ---- stars and offline choices ----

    private fun pathsOf(table: String, space: Long): Set<String> = readableDatabase.rawQuery("SELECT path FROM $table WHERE space=?", arrayOf(space.toString()))
        .use { c -> generateSequence { if (c.moveToNext()) c.getString(0) else null }.toSet() }

    fun stars(space: Long) = pathsOf("stars", space)
    fun pinned(space: Long) = pathsOf("offline", space)

    fun pinnedAll(): List<Pair<Long, String>> = readableDatabase.rawQuery("SELECT space, path FROM offline", null).use { c ->
        generateSequence { if (c.moveToNext()) c.getLong(0) to c.getString(1) else null }.toList()
    }

    fun setFlag(table: String, space: Long, path: String, on: Boolean) = writableDatabase.run {
        if (on) insertWithOnConflict(table, null, ContentValues().apply { put("space", space); put("path", path) }, SQLiteDatabase.CONFLICT_IGNORE)
        else delete(table, "space=? AND path=?", arrayOf(space.toString(), path))
    }

    /** Stars and offline choices follow a rename. */
    fun renamed(space: Long, from: String, to: String) = writableDatabase.run {
        for (t in listOf("stars", "offline")) {
            execSQL("UPDATE OR REPLACE $t SET path=? || substr(path, ?) WHERE space=? AND (path=? OR path LIKE ? ESCAPE '\\')",
                arrayOf<Any>(to, from.length + 1, space, from, like(from) + "/%"))
        }
    }

    // ---- uploads ----

    fun queueUpload(space: Long, dir: String, name: String, file: String, mtime: Long) = writableDatabase.insert("uploads", null, ContentValues().apply {
        put("space", space); put("dir", dir); put("name", name); put("file", file); put("mtime", mtime)
    })

    fun uploads(): List<UploadRow> = readableDatabase.rawQuery("SELECT id,space,dir,name,file,mtime FROM uploads ORDER BY id", null).use { c ->
        generateSequence { if (c.moveToNext()) UploadRow(c.getLong(0), c.getLong(1), c.getString(2), c.getString(3), c.getString(4), c.getLong(5)) else null }.toList()
    }

    fun uploadDone(id: Long) = writableDatabase.delete("uploads", "id=?", arrayOf(id.toString()))

    fun clearAll() = writableDatabase.run {
        for (t in listOf("spaces", "entries", "stars", "offline", "uploads")) delete(t, null, null)
    }

    companion object {
        fun parentOf(p: String) = p.substringBeforeLast('/', "")
        private fun like(s: String) = s.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_")

        private val kinds = mapOf(
            "image" to "jpg jpeg png gif webp heic heif bmp svg tif tiff dng raw",
            "video" to "mp4 mkv mov avi webm m4v 3gp wmv",
            "audio" to "mp3 m4a aac flac wav ogg opus wma",
            "document" to "pdf doc docx xls xlsx ppt pptx odt ods odp txt md rtf csv epub",
        ).flatMap { (k, v) -> v.split(" ").map { it to k } }.toMap()

        fun kindOf(name: String) = kinds[name.substringAfterLast('.', "").lowercase()] ?: "other"
    }
}
