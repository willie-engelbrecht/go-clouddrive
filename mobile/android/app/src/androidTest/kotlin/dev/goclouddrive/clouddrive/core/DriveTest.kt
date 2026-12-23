package dev.goclouddrive.clouddrive.core

import android.provider.DocumentsContract
import androidx.test.ext.junit.runners.AndroidJUnit4
import androidx.test.platform.app.InstrumentationRegistry
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import org.junit.runner.RunWith
import java.io.File

/**
 * Checks the core against a running Go-CloudDrive server set up with known
 * files (see mobile/README.md, "Testing"). Arguments: url, token, pin,
 * passphrase, recovery.
 */
@RunWith(AndroidJUnit4::class)
class DriveTest {
    private val args = InstrumentationRegistry.getArguments()
    private val ctx = InstrumentationRegistry.getInstrumentation().targetContext

    private fun arg(k: String) = args.getString(k) ?: throw AssertionError("instrumentation argument $k is missing")

    @Test
    fun endToEnd() {
        val d = Drive.get(ctx)
        // A one-time pairing code (as in the desktop app's QR code) signs in once.
        args.getString("code")?.let { code ->
            d.signIn(arg("url"), "test", "", code, arg("pin"))
            assertTrue(d.signedIn)
            try {
                d.signIn(arg("url"), "test", "", code, arg("pin")); fail("a pairing code worked twice")
            } catch (e: ApiException) {
                assertEquals(401, e.status)
            }
        }
        d.signIn(arg("url"), "test", arg("token"), "", arg("pin"))
        try {
            d.unlock("wrong passphrase"); fail("a wrong passphrase unlocked")
        } catch (e: java.io.IOException) {
        }
        d.unlock(arg("passphrase").replace('_', ' '))
        d.settings.previewsWifiOnly = false
        d.refresh()

        val spaces = d.db.spaces()
        val me = spaces.first { it.kind == "personal" }.id
        val team = spaces.first { it.name == "Team" }.id
        val vault = spaces.first { it.vault }.id

        // Listing, paging, sorting.
        val top = d.list(me, "", "name", true, "", 0, 200).map { it["name"] }
        assertTrue(top.toString(), top.containsAll(listOf("Documents", "Many", "Photos", "big.bin", "readme.md")))
        assertEquals("Documents", top.first()) // folders first
        val many = (0 until 2).flatMap { d.list(me, "Many", "name", false, "", it * 200, 200) }
        assertEquals(300, many.size)
        assertEquals("file 300.txt", many.first()["name"])
        assertEquals(listOf("Photos"), d.list(me, "", "name", true, "folder", 0, 200).map { it["name"] }.filter { it == "Photos" })
        assertEquals(2, d.list(me, "Photos", "name", true, "image", 0, 200).size)

        // Reading: small, large (12 MB), and a preview.
        assertEquals("Hello from the desktop.\n", d.decrypted(me, "Documents/notes.txt").readText())
        assertEquals(12L shl 20, d.decrypted(me, "big.bin").length())
        assertNotNull(d.thumbnail(me, "Photos/sunset.jpg"))
        assertNotNull(d.thumbnail(me, "Documents/report.pdf"))

        // Uploading: a name that is taken gets " (1)"; 10 MB goes in resumable chunks.
        d.enqueueUpload(me, "Documents", "from-phone.txt", "written on the phone\n".byteInputStream(), 1_700_000_000_000)
        d.enqueueUpload(me, "Documents", "from-phone.txt", "second\n".byteInputStream(), 1_700_000_000_000)
        val big = ByteArray(10 shl 20) { (it * 31 + 7).toByte() }
        d.enqueueUpload(me, "", "phone-big.bin", big.inputStream(), 1_700_000_000_000)
        assertTrue(d.processUploads())
        d.refresh()
        val docs = d.list(me, "Documents", "name", true, "", 0, 200).map { it["name"] }
        assertTrue(docs.toString(), docs.containsAll(listOf("from-phone.txt", "from-phone (1).txt")))
        assertTrue(big.contentEquals(d.decrypted(me, "phone-big.bin").readBytes()))

        // A file the server refuses stays queued and does not hold up the ones after it.
        d.enqueueUpload(me, "Documents", "..", "refused\n".byteInputStream(), 1_700_000_000_000)
        d.enqueueUpload(me, "Documents", "after-refused.txt", "still sent\n".byteInputStream(), 1_700_000_000_000)
        try {
            d.processUploads(); fail("the refused upload was not reported")
        } catch (e: ApiException) {
            assertEquals(400, e.status)
        }
        assertEquals("still sent\n", d.decrypted(me, "Documents/after-refused.txt").readText())
        val left = d.db.uploads()
        assertEquals(listOf(".."), left.map { it.name })
        left.forEach { File(it.file).delete(); d.db.uploadDone(it.id) }

        // Folders: create, rename, delete; stars follow a rename.
        d.mkdir(me, "", "PhoneDir")
        d.setStar(me, "PhoneDir", true)
        d.rename(me, "PhoneDir", "PhoneDir2")
        assertEquals(listOf("PhoneDir2"), d.starred("name", true, "", 0, 100).map { it["name"] })
        d.delete(me, "PhoneDir2")
        assertTrue(d.list(me, "", "name", true, "", 0, 200).none { it["name"].toString().startsWith("PhoneDir") })

        // A shared folder.
        assertEquals("team plan\n", d.decrypted(team, "plan.txt").readText())
        d.enqueueUpload(team, "", "from-phone-team.txt", "hi team\n".byteInputStream(), 1_700_000_000_000)
        assertTrue(d.processUploads())

        // The vault: locked until its password; the recovery key opens it too.
        assertEquals(0, d.list(vault, "", "name", true, "", 0, 100).size)
        try {
            d.unlockVault(vault, "wrong password"); fail("a wrong password unlocked the vault")
        } catch (e: java.io.IOException) {
        }
        assertEquals(false, d.unlockVault(vault, "vaultpass1"))
        val inVault = d.list(vault, "", "name", true, "", 0, 100).map { it["name"] }
        assertTrue(inVault.toString(), inVault.containsAll(listOf("diary.txt", "hidden.jpg")))
        assertEquals("secret diary\n", d.decrypted(vault, "diary.txt").readText())
        d.enqueueUpload(vault, "", "phone-secret.txt", "from the phone, secretly\n".byteInputStream(), 1_700_000_000_000)
        assertTrue(d.processUploads())
        d.lockVaults()
        assertEquals(0, d.list(vault, "", "name", true, "", 0, 100).size)
        assertTrue(File(ctx.cacheDir, "open").listFiles().isNullOrEmpty())
        assertEquals(true, d.unlockVault(vault, arg("recovery")))
        assertTrue(d.list(vault, "", "name", true, "", 0, 100).any { it["name"] == "phone-secret.txt" })
        d.lockVaults()

        // The Files picker: listing, reading, and saving a new file (as "Save as" in another app does).
        val cr = ctx.contentResolver
        val auth = DriveProvider.AUTHORITY
        val names = cr.query(DocumentsContract.buildChildDocumentsUri(auth, "root"), null, null, null, null)!!.use { c ->
            val i = c.getColumnIndexOrThrow(DocumentsContract.Document.COLUMN_DISPLAY_NAME)
            generateSequence { if (c.moveToNext()) c.getString(i) else null }.toList()
        }
        assertTrue(names.toString(), names.containsAll(listOf("Documents", "Shared folders")) && "Vaults" !in names && "Shared" !in names)
        cr.openInputStream(DriveProvider.uri(me, "Documents/notes.txt"))!!.use { assertEquals("Hello from the desktop.\n", it.reader().readText()) }
        val made = DocumentsContract.createDocument(cr, DriveProvider.uri(me, "Documents"), "text/plain", "provider-test")!!
        cr.openOutputStream(made)!!.use { it.write("saved through the Files picker\n".toByteArray()) }
        for (i in 0 until 50) { // the provider queues it when the writer closes it (on another thread)
            if (d.db.uploads().isNotEmpty() || d.db.entry(me, "Documents/provider-test.txt") != null) break
            Thread.sleep(200)
        }
        d.processUploads()
        assertEquals("saved through the Files picker\n", d.decrypted(me, "Documents/provider-test.txt").readText())
        cr.query(made, null, null, null, null)!!.use { assertTrue(it.moveToFirst()) } // still there for the writer

        // Offline copies are kept encrypted.
        d.setOffline(me, "Photos", true)
        d.syncOffline()
        val copies = File(ctx.filesDir, "offline").listFiles()!!
        assertEquals(3, copies.size)
        for (c in copies) assertEquals("GCD1", String(c.readBytes().copyOf(4)))
        assertTrue(d.isOffline(me, "Photos/2024/forest.jpg"))
        d.setOffline(me, "Photos", false)
        assertEquals(0, File(ctx.filesDir, "offline").listFiles()!!.size)
    }
}
