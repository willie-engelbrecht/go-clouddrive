package dev.goclouddrive.clouddrive.core

import org.json.JSONObject
import org.junit.Assert.assertArrayEquals
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Assert.assertNull
import org.junit.Assert.fail
import org.junit.Test
import java.io.ByteArrayInputStream
import java.io.ByteArrayOutputStream
import java.io.File

/**
 * Checks Crypto against vectors written by the Go code
 * (GOCD_WRITE_VECTORS=1 go test ./internal/shared/gcrypto -run TestWriteVectors),
 * and writes kotlin.json, which TestKotlinVectors in Go decrypts.
 */
class CryptoTest {
    private val dir = File(javaClass.classLoader!!.getResource("vectors/vectors.json")!!.toURI()).parentFile!!
    private val v = JSONObject(File(dir, "vectors.json").readText())
    private fun h(o: JSONObject, k: String) = Crypto.unhex(o.getString(k))

    private fun plain(n: Int) = ByteArray(n) { (it * 7 + 3).toByte() }

    @Test
    fun kek() {
        val o = v.getJSONObject("kek")
        assertArrayEquals(h(o, "kek"), Crypto.deriveKEK(o.getString("pass"), h(o, "salt")))
    }

    @Test
    fun wrap() {
        val o = v.getJSONObject("wrap")
        assertArrayEquals(h(o, "key"), Crypto.unwrap(h(o, "kek"), h(o, "wrapped")))
        try {
            Crypto.unwrap(Crypto.newKey(), h(o, "wrapped")); fail("wrong key unwrapped")
        } catch (e: WrongKeyException) {
        }
    }

    @Test
    fun mac() {
        val o = v.getJSONObject("mac")
        assertArrayEquals(h(o, "mac_key"), Crypto.macKey(h(o, "space_key")))
        val m = Crypto.newContentMac(Crypto.macKey(h(o, "space_key")))
        assertArrayEquals(h(o, "mac"), m.doFinal(o.getString("data").toByteArray()))
    }

    @Test
    fun streams() {
        val o = v.getJSONObject("streams")
        val key = h(o, "space_key")
        val items = o.getJSONArray("items")
        for (i in 0 until items.length()) {
            val it = items.getJSONObject(i)
            val ct = File(dir, it.getString("file")).readBytes()
            assertEquals(it.getString("cipher_sha256"), Crypto.hex(Crypto.sha256().digest(ct)))
            val got = Crypto.DecryptStream(ByteArrayInputStream(ct), key).readBytes()
            assertArrayEquals("size ${it.getInt("size")}", plain(it.getInt("size")), got)
            // Tampering and truncation are refused.
            for (bad in listOf(ct.copyOf(ct.size - 1), ct.clone().also { b -> b[b.size - 3] = (b[b.size - 3] + 1).toByte() })) {
                try {
                    Crypto.DecryptStream(ByteArrayInputStream(bad), key).readBytes(); fail("bad stream accepted")
                } catch (e: CorruptException) {
                }
            }
        }
        // Round trips across chunk boundaries.
        for (n in listOf(0, 1, Crypto.CHUNK_SIZE - 1, Crypto.CHUNK_SIZE, Crypto.CHUNK_SIZE + 1, 3 * Crypto.CHUNK_SIZE + 7)) {
            val out = ByteArrayOutputStream()
            Crypto.EncryptStream(out, key).use { s -> s.write(plain(n)) }
            assertArrayEquals("round trip $n", plain(n), Crypto.DecryptStream(ByteArrayInputStream(out.toByteArray()), key).readBytes())
        }
    }

    @Test
    fun compressed() {
        val key = Crypto.newKey()
        val text = plain(3 * Crypto.CHUNK_SIZE + 7)
        val random = Crypto.random(2 * Crypto.CHUNK_SIZE + 3) // compressed, still more than one chunk
        for (data in listOf(ByteArray(0), byteArrayOf(1), text, random)) {
            val out = ByteArrayOutputStream()
            Crypto.compressingEncrypt(out, key).use { it.write(data) }
            val ct = out.toByteArray()
            assertEquals("GCD2", String(ct, 0, 4))
            assertArrayEquals("size ${data.size}", data, Crypto.DecryptStream(ByteArrayInputStream(ct), key).readBytes())
            if (data === text) assertTrue("text compresses", ct.size < data.size / 20)
            // The magic is authenticated: relabelled as uncompressed, the stream is refused; so is truncation.
            for (bad in listOf(ct.clone().also { b -> b[3] = '1'.code.toByte() }, ct.copyOf(ct.size - 1))) {
                try {
                    Crypto.DecryptStream(ByteArrayInputStream(bad), key).readBytes(); fail("bad stream accepted")
                } catch (e: CorruptException) {
                }
            }
        }
        assertTrue(Crypto.compressible(Crypto.sample(ByteArrayInputStream(text))))
        assertEquals(Crypto.SAMPLE_SIZE, Crypto.sample(ByteArrayInputStream(text)).size)
        assertFalse(Crypto.compressible(Crypto.sample(ByteArrayInputStream(random))))
        assertFalse(Crypto.compressible(ByteArray(0)))
    }

    @Test
    fun seal() {
        val o = v.getJSONObject("seal")
        assertArrayEquals(h(o, "pub"), Crypto.publicKey(h(o, "priv")))
        assertArrayEquals(h(o, "key"), Crypto.open(h(o, "priv"), h(o, "sealed")))
    }

    @Test
    fun vault() {
        val o = v.getJSONObject("vault")
        assertArrayEquals(h(o, "key"), Crypto.unlockKey(o.getString("password"), h(o, "locked")))
    }

    @Test
    fun recovery() {
        val o = v.getJSONObject("recovery")
        val n = Crypto.normalizeRecoveryKey(" " + o.getString("key").lowercase() + " ")
        assertEquals(o.getString("normalized"), n)
        val (pub, priv) = Crypto.recoveryKeyPair(n!!)
        assertArrayEquals(h(o, "pub"), pub)
        assertArrayEquals(h(o, "priv"), priv)
        assertNull(Crypto.normalizeRecoveryKey("not a key"))
    }

    @Test
    fun names() {
        val o = v.getJSONObject("names")
        val names = Crypto.Names(h(o, "space_key"))
        val items = o.getJSONArray("items")
        for (i in 0 until items.length()) {
            val it = items.getJSONObject(i)
            assertEquals(it.getString("enc"), names.encrypt(it.getString("plain")))
            assertEquals(it.getString("plain"), names.decrypt(it.getString("enc")))
        }
        assertNull(Crypto.Names(Crypto.newKey()).decrypt(items.getJSONObject(0).getString("enc")))
    }

    /** Output for the Go side to check. */
    @Test
    fun writeKotlinVectors() {
        val key = Crypto.newKey()
        val salt = Crypto.random(Crypto.SALT_SIZE)
        val spaceKey = Crypto.newKey()
        val size = Crypto.CHUNK_SIZE + 9
        val out = ByteArrayOutputStream()
        Crypto.EncryptStream(out, spaceKey).use { it.write(plain(size)) }
        val zout = ByteArrayOutputStream()
        Crypto.compressingEncrypt(zout, spaceKey).use { it.write(plain(size)) }
        val (pub, priv) = Crypto.newKeyPair()
        val names = Crypto.Names(spaceKey)
        val j = JSONObject()
            .put("Passphrase", "kotlin pass").put("Salt", Crypto.hex(salt))
            .put("Wrapped", Crypto.hex(Crypto.wrap(Crypto.deriveKEK("kotlin pass", salt), key)))
            .put("SpaceKey", Crypto.hex(spaceKey)).put("Stream", Crypto.hex(out.toByteArray()))
            .put("StreamZstd", Crypto.hex(zout.toByteArray())).put("Size", size)
            .put("Sealed", Crypto.hex(Crypto.seal(pub, key))).put("Priv", Crypto.hex(priv))
            .put("Password", "vault pw").put("Locked", Crypto.hex(Crypto.lockKey("vault pw", key)))
            .put("Key", Crypto.hex(key))
            .put("NamePlain", "Docs/ünï/x.pdf").put("NameEnc", names.encrypt("Docs/ünï/x.pdf"))
        // Next to the vectors in the source tree (not the build copy), for the Go test.
        val src = File(System.getProperty("user.dir"), "src/test/resources/vectors")
        File(if (src.isDirectory) src else dir, "kotlin.json").writeText(j.toString())
    }
}
