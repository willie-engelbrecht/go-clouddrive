package dev.goclouddrive.clouddrive.core

import android.content.Context
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyProperties
import org.json.JSONObject
import java.io.File
import java.security.KeyStore
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

/**
 * The session and the keys this phone holds, encrypted by a key that never
 * leaves the Android Keystore. Vault keys are not here: they stay in memory.
 */
class Secrets(
    var session: String = "",
    var master: ByteArray? = null,
    var wrappedMaster: ByteArray? = null,
    var privateKey: ByteArray? = null,
    var epoch: Long = 0,
    /** space id -> key version -> space key */
    var keys: MutableMap<Long, MutableMap<Long, ByteArray>> = mutableMapOf(),
    /** space id -> version new uploads use */
    var current: MutableMap<Long, Long> = mutableMapOf(),
) {
    fun keyOf(space: Long, version: Long): ByteArray? = keys[space]?.get(maxOf(version, 1))
    fun currentKey(space: Long): Pair<Long, ByteArray>? {
        val v = current[space] ?: return null
        return keyOf(space, v)?.let { v to it }
    }

    private fun toJson(): JSONObject {
        val j = JSONObject().put("session", session).put("epoch", epoch)
        master?.let { j.put("master", Crypto.hex(it)) }
        wrappedMaster?.let { j.put("wrapped_master", Crypto.hex(it)) }
        privateKey?.let { j.put("private_key", Crypto.hex(it)) }
        val k = JSONObject()
        for ((s, vs) in keys) k.put(s.toString(), JSONObject().apply { for ((v, key) in vs) put(v.toString(), Crypto.hex(key)) })
        j.put("keys", k)
        j.put("current", JSONObject().apply { for ((s, v) in current) put(s.toString(), v) })
        return j
    }

    companion object {
        private const val ALIAS = "gocd-secrets"
        private fun file(ctx: Context) = File(ctx.filesDir, "secrets.bin")

        private fun storeKey(): SecretKey {
            val ks = KeyStore.getInstance("AndroidKeyStore").apply { load(null) }
            (ks.getKey(ALIAS, null) as? SecretKey)?.let { return it }
            val g = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, "AndroidKeyStore")
            g.init(
                KeyGenParameterSpec.Builder(ALIAS, KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT)
                    .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                    .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                    .setKeySize(256).build()
            )
            return g.generateKey()
        }

        fun load(ctx: Context): Secrets {
            val f = file(ctx)
            if (!f.exists()) return Secrets()
            return try {
                val b = f.readBytes()
                val c = Cipher.getInstance("AES/GCM/NoPadding")
                c.init(Cipher.DECRYPT_MODE, storeKey(), GCMParameterSpec(128, b, 0, 12))
                fromJson(JSONObject(String(c.doFinal(b, 12, b.size - 12))))
            } catch (e: Exception) {
                Secrets() // unreadable (for example the Keystore key is gone): sign in again
            }
        }

        fun save(ctx: Context, s: Secrets) {
            val c = Cipher.getInstance("AES/GCM/NoPadding")
            c.init(Cipher.ENCRYPT_MODE, storeKey())
            val tmp = File(ctx.filesDir, "secrets.tmp")
            tmp.writeBytes(c.iv + c.doFinal(s.toJson().toString().toByteArray()))
            tmp.renameTo(file(ctx))
        }

        fun clear(ctx: Context) {
            file(ctx).delete()
        }

        private fun fromJson(j: JSONObject): Secrets {
            fun opt(k: String) = j.optString(k, "").takeIf { it.isNotEmpty() }?.let { Crypto.unhex(it) }
            val keys = mutableMapOf<Long, MutableMap<Long, ByteArray>>()
            val kj = j.getJSONObject("keys")
            for (s in kj.keys()) {
                val vj = kj.getJSONObject(s)
                keys[s.toLong()] = vj.keys().asSequence().associate { it.toLong() to Crypto.unhex(vj.getString(it)) }.toMutableMap()
            }
            val cj = j.getJSONObject("current")
            val cur = cj.keys().asSequence().associate { it.toLong() to cj.getLong(it) }.toMutableMap()
            return Secrets(j.getString("session"), opt("master"), opt("wrapped_master"), opt("private_key"), j.getLong("epoch"), keys, cur)
        }
    }
}
