package dev.goclouddrive.clouddrive.core

import org.bouncycastle.crypto.generators.Argon2BytesGenerator
import org.bouncycastle.crypto.params.Argon2Parameters
import com.github.luben.zstd.Zstd
import com.github.luben.zstd.ZstdIOException
import com.github.luben.zstd.ZstdInputStream
import com.github.luben.zstd.ZstdOutputStream
import org.bouncycastle.math.ec.rfc7748.X25519
import java.io.FilterOutputStream
import java.io.IOException
import java.io.InputStream
import java.io.OutputStream
import java.security.MessageDigest
import java.security.SecureRandom
import java.util.Base64
import javax.crypto.AEADBadTagException
import javax.crypto.Cipher
import javax.crypto.Mac
import javax.crypto.spec.GCMParameterSpec
import javax.crypto.spec.IvParameterSpec
import javax.crypto.spec.SecretKeySpec

/** Wrong passphrase, password or key. */
class WrongKeyException : Exception("wrong key or passphrase")

/** Encrypted data that does not verify. */
class CorruptException : IOException("encrypted data is corrupt or truncated")

/**
 * The encryption of Go-CloudDrive, byte for byte as internal/shared/gcrypto
 * in the Go code: the server stores only what this produces.
 */
object Crypto {
    const val KEY_SIZE = 32
    const val SALT_SIZE = 16
    const val CHUNK_SIZE = 1 shl 20
    private const val MAGIC = "GCD1"
    private const val MAGIC_ZSTD = "GCD2" // a zstd stream inside; the magic is authenticated with the header
    private const val PREFIX_SIZE = 7
    private const val WRAPPED_SIZE = 12 + KEY_SIZE + 16
    const val HEADER_SIZE = 4 + WRAPPED_SIZE + PREFIX_SIZE
    private const val TAG_SIZE = 16
    private val WRAP_AD = "gocd-wrap-v1".toByteArray()

    private val rng = SecureRandom()

    fun random(n: Int): ByteArray = ByteArray(n).also { rng.nextBytes(it) }
    fun newKey() = random(KEY_SIZE)

    /** The key that wraps the master key, from the passphrase (Argon2id). */
    fun deriveKEK(passphrase: String, salt: ByteArray): ByteArray {
        val p = Argon2Parameters.Builder(Argon2Parameters.ARGON2_id)
            .withVersion(Argon2Parameters.ARGON2_VERSION_13)
            .withIterations(3).withMemoryAsKB(64 * 1024).withParallelism(4)
            .withSalt(salt).build()
        val out = ByteArray(KEY_SIZE)
        Argon2BytesGenerator().apply { init(p) }.generateBytes(passphrase.toByteArray(), out)
        return out
    }

    private fun gcm(mode: Int, key: ByteArray, nonce: ByteArray): Cipher {
        require(key.size == KEY_SIZE) { "key must be 32 bytes" }
        return Cipher.getInstance("AES/GCM/NoPadding").apply {
            init(mode, SecretKeySpec(key, "AES"), GCMParameterSpec(128, nonce))
        }
    }

    fun wrap(kek: ByteArray, key: ByteArray): ByteArray {
        val nonce = random(12)
        val c = gcm(Cipher.ENCRYPT_MODE, kek, nonce)
        c.updateAAD(WRAP_AD)
        return nonce + c.doFinal(key)
    }

    fun unwrap(kek: ByteArray, wrapped: ByteArray): ByteArray {
        if (wrapped.size < 12 + TAG_SIZE) throw WrongKeyException()
        try {
            val c = gcm(Cipher.DECRYPT_MODE, kek, wrapped.copyOfRange(0, 12))
            c.updateAAD(WRAP_AD)
            return c.doFinal(wrapped, 12, wrapped.size - 12)
        } catch (e: AEADBadTagException) {
            throw WrongKeyException()
        }
    }

    fun hmac(key: ByteArray, vararg data: ByteArray): ByteArray {
        val m = Mac.getInstance("HmacSHA256")
        m.init(SecretKeySpec(key, "HmacSHA256"))
        data.forEach { m.update(it) }
        return m.doFinal()
    }

    /** HKDF-SHA256 with no salt, 32 bytes, as Go's hkdf.New(sha256.New, secret, nil, info). */
    fun hkdf(secret: ByteArray, info: String): ByteArray {
        val prk = hmac(ByteArray(32), secret)
        return hmac(prk, info.toByteArray(), byteArrayOf(1))
    }

    fun macKey(spaceKey: ByteArray) = hkdf(spaceKey, "gocd-content-mac-v1")

    fun newContentMac(macKey: ByteArray): Mac =
        Mac.getInstance("HmacSHA256").apply { init(SecretKeySpec(macKey, "HmacSHA256")) }

    fun sha256(): MessageDigest = MessageDigest.getInstance("SHA-256")

    // ---- streams: a header, then 1 MiB chunks of AES-GCM ----

    /**
     * Encrypts what is written to it with a new file key wrapped by spaceKey. Close writes the final chunk.
     * With compressed, what is written must be a zstd stream (see compressingEncrypt).
     */
    class EncryptStream(out: OutputStream, spaceKey: ByteArray, compressed: Boolean = false) : FilterOutputStream(out) {
        private val fileKey = newKey()
        private val header: ByteArray
        private val nonce = ByteArray(12)
        private var count = 0
        private val buf = ByteArray(CHUNK_SIZE)
        private var n = 0
        private var closed = false

        init {
            val prefix = random(PREFIX_SIZE)
            header = (if (compressed) MAGIC_ZSTD else MAGIC).toByteArray() + wrap(spaceKey, fileKey) + prefix
            prefix.copyInto(nonce)
            out.write(header)
        }

        override fun write(b: Int) = write(byteArrayOf(b.toByte()), 0, 1)

        override fun write(b: ByteArray, off: Int, len: Int) {
            var o = off
            var left = len
            while (left > 0) {
                if (n == CHUNK_SIZE) flushChunk(false)
                val k = minOf(CHUNK_SIZE - n, left)
                System.arraycopy(b, o, buf, n, k)
                n += k; o += k; left -= k
            }
        }

        private fun flushChunk(final: Boolean) {
            setCounter(nonce, count, final)
            val c = gcm(Cipher.ENCRYPT_MODE, fileKey, nonce)
            c.updateAAD(header)
            out.write(c.doFinal(buf, 0, n))
            count++
            n = 0
        }

        override fun close() {
            if (closed) return
            closed = true
            flushChunk(true)
            out.close()
        }
    }

    private fun setCounter(nonce: ByteArray, count: Int, final: Boolean) {
        nonce[7] = (count ushr 24).toByte()
        nonce[8] = (count ushr 16).toByte()
        nonce[9] = (count ushr 8).toByte()
        nonce[10] = count.toByte()
        nonce[11] = if (final) 1 else 0
    }

    /** Compresses with zstd what is written to it, then encrypts it as EncryptStream does. */
    fun compressingEncrypt(out: OutputStream, spaceKey: ByteArray): OutputStream =
        ZstdOutputStream(EncryptStream(out, spaceKey, true))

    /** Content worth compressing starts with a sample (its first SAMPLE_SIZE bytes) that zstd shrinks by 3% or more. */
    const val SAMPLE_SIZE = 1 shl 20

    /** Up to SAMPLE_SIZE bytes from the start of s. */
    fun sample(s: InputStream): ByteArray {
        val buf = ByteArray(SAMPLE_SIZE)
        var n = 0
        while (n < buf.size) {
            val r = s.read(buf, n, buf.size - n)
            if (r < 0) break
            n += r
        }
        return buf.copyOf(n)
    }

    fun compressible(sample: ByteArray): Boolean =
        sample.isNotEmpty() && Zstd.compress(sample).size <= sample.size.toLong() * 97 / 100

    /** Decrypts a stream made by EncryptStream or compressingEncrypt (or the Go client). */
    class DecryptStream(src: InputStream, spaceKey: ByteArray) : InputStream() {
        private val raw = ChunkReader(src, spaceKey)
        private val inner: InputStream = if (raw.compressed) ZstdInputStream(raw) else raw

        override fun read(): Int = guard { inner.read() }
        override fun read(b: ByteArray, off: Int, len: Int): Int = guard { inner.read(b, off, len) }
        override fun close() = inner.close()

        // Bad zstd data inside an authentic stream cannot happen; report it as corrupt.
        private inline fun guard(f: () -> Int): Int = try {
            f()
        } catch (e: ZstdIOException) {
            throw CorruptException()
        }
    }

    private class ChunkReader(private val src: InputStream, spaceKey: ByteArray) : InputStream() {
        private val header = ByteArray(HEADER_SIZE)
        private val fileKey: ByteArray
        private val nonce = ByteArray(12)
        private var count = 0
        private val inBuf = ByteArray(CHUNK_SIZE + TAG_SIZE + 1) // +1: peek for the end
        private var have = 0 // bytes in inBuf
        private var out = ByteArray(0)
        private var pos = 0
        private var done = false
        val compressed: Boolean

        init {
            if (readFull(header, 0, HEADER_SIZE) != HEADER_SIZE) throw CorruptException()
            compressed = when (String(header, 0, 4)) {
                MAGIC -> false
                MAGIC_ZSTD -> true
                else -> throw CorruptException()
            }
            fileKey = unwrap(spaceKey, header.copyOfRange(4, 4 + WRAPPED_SIZE))
            header.copyInto(nonce, 0, 4 + WRAPPED_SIZE, HEADER_SIZE)
        }

        private fun readFull(b: ByteArray, off: Int, len: Int): Int {
            var got = 0
            while (got < len) {
                val r = src.read(b, off + got, len - got)
                if (r < 0) break
                got += r
            }
            return got
        }

        private fun next() {
            val want = CHUNK_SIZE + TAG_SIZE + 1
            have += readFull(inBuf, have, want - have)
            val final = have < want
            val n = if (final) have else CHUNK_SIZE + TAG_SIZE
            if (n < TAG_SIZE) throw CorruptException()
            setCounter(nonce, count, final)
            out = try {
                val c = gcm(Cipher.DECRYPT_MODE, fileKey, nonce)
                c.updateAAD(header)
                c.doFinal(inBuf, 0, n)
            } catch (e: AEADBadTagException) {
                throw CorruptException()
            }
            pos = 0
            count++
            if (final) {
                done = true
                have = 0
            } else {
                inBuf[0] = inBuf[n] // the peeked byte starts the next chunk
                have = 1
            }
        }

        override fun read(): Int {
            val b = ByteArray(1)
            return if (read(b, 0, 1) < 0) -1 else b[0].toInt() and 0xff
        }

        override fun read(b: ByteArray, off: Int, len: Int): Int {
            if (len == 0) return 0
            while (pos == out.size) {
                if (done) return -1
                next()
            }
            val k = minOf(len, out.size - pos)
            System.arraycopy(out, pos, b, off, k)
            pos += k
            return k
        }

        override fun close() = src.close()
    }

    // ---- sharing: X25519 sealed keys ----

    fun publicKey(priv: ByteArray): ByteArray = ByteArray(32).also { X25519.scalarMultBase(priv, 0, it, 0) }

    fun newKeyPair(): Pair<ByteArray, ByteArray> {
        val priv = newKey()
        return publicKey(priv) to priv
    }

    private fun sealKEK(secret: ByteArray, ephPub: ByteArray, pub: ByteArray): ByteArray =
        sha256().run {
            update("go-clouddrive seal v1".toByteArray()); update(secret); update(ephPub); update(pub); digest()
        }

    private fun shared(priv: ByteArray, pub: ByteArray): ByteArray {
        val s = ByteArray(32)
        if (!X25519.calculateAgreement(priv, 0, pub, 0, s, 0)) throw WrongKeyException()
        return s
    }

    fun seal(pub: ByteArray, key: ByteArray): ByteArray {
        val (ephPub, ephPriv) = newKeyPair()
        return ephPub + wrap(sealKEK(shared(ephPriv, pub), ephPub, pub), key)
    }

    fun open(priv: ByteArray, sealed: ByteArray): ByteArray {
        if (sealed.size < 32) throw WrongKeyException()
        val ephPub = sealed.copyOfRange(0, 32)
        return unwrap(sealKEK(shared(priv, ephPub), ephPub, publicKey(priv)), sealed.copyOfRange(32, sealed.size))
    }

    // ---- vaults ----

    fun lockKey(password: String, key: ByteArray): ByteArray {
        val salt = random(SALT_SIZE)
        return salt + wrap(deriveKEK(password, salt), key)
    }

    fun unlockKey(password: String, locked: ByteArray): ByteArray {
        if (locked.size < SALT_SIZE) throw WrongKeyException()
        return unwrap(deriveKEK(password, locked.copyOfRange(0, SALT_SIZE)), locked.copyOfRange(SALT_SIZE, locked.size))
    }

    private const val B32 = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

    /** A recovery key without dashes or spaces, upper case; null if it is not one. */
    fun normalizeRecoveryKey(s: String): String? {
        val n = s.trim().replace("-", "").replace(" ", "").uppercase()
        if (n.length != 32 || n.any { it !in B32 }) return null
        return n
    }

    /** The key pair a vault's recovery copy is sealed to (from a normalized recovery key). */
    fun recoveryKeyPair(normalized: String): Pair<ByteArray, ByteArray> {
        val priv = hkdf(normalized.toByteArray(), "gocd-vault-recovery-v1")
        return publicKey(priv) to priv
    }

    /** Encrypted names of files in vaults: each path element on its own, the same name always the same. */
    class Names(spaceKey: ByteArray) {
        private val enc = hkdf(spaceKey, "gocd-name-enc-v1")
        private val mac = hkdf(spaceKey, "gocd-name-mac-v1")
        private val b64e = Base64.getUrlEncoder().withoutPadding()
        private val b64d = Base64.getUrlDecoder()

        private fun iv(name: ByteArray) = hmac(mac, name).copyOf(16)

        private fun ctr(iv: ByteArray, b: ByteArray): ByteArray =
            Cipher.getInstance("AES/CTR/NoPadding").run {
                init(Cipher.ENCRYPT_MODE, SecretKeySpec(enc, "AES"), IvParameterSpec(iv))
                doFinal(b)
            }

        fun encrypt(path: String): String {
            if (path.isEmpty()) return ""
            return path.split("/").joinToString("/") {
                val name = it.toByteArray()
                val iv = iv(name)
                b64e.encodeToString(iv + ctr(iv, name))
            }
        }

        /** The plain path, or null if it was not made with this key. */
        fun decrypt(path: String): String? {
            if (path.isEmpty()) return ""
            val out = ArrayList<String>()
            for (part in path.split("/")) {
                if (part.contains('=')) return null
                val b = try {
                    b64d.decode(part)
                } catch (e: IllegalArgumentException) {
                    return null
                }
                if (b.size <= 16) return null
                val iv = b.copyOfRange(0, 16)
                val name = ctr(iv, b.copyOfRange(16, b.size))
                val s = String(name)
                if (!MessageDigest.isEqual(iv, iv(name)) || s == "." || s == ".." || s.any { it == '/' || it == '\\' || it == '\u0000' }) return null
                out.add(s)
            }
            return out.joinToString("/")
        }
    }

    fun hex(b: ByteArray) = b.joinToString("") { "%02x".format(it) }
    fun unhex(s: String) = ByteArray(s.length / 2) { s.substring(it * 2, it * 2 + 2).toInt(16).toByte() }
}
