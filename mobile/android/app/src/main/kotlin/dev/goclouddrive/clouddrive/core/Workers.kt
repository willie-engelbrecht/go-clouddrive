package dev.goclouddrive.clouddrive.core

import android.content.Context
import android.util.Log
import androidx.work.BackoffPolicy
import androidx.work.Constraints
import androidx.work.ExistingPeriodicWorkPolicy
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.PeriodicWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.Worker
import androidx.work.WorkerParameters
import java.io.IOException
import java.util.concurrent.TimeUnit

/**
 * Background work, run by Android's WorkManager when its conditions hold,
 * so the phone is not kept awake: there is no polling loop.
 */
object Workers {
    private const val UPLOAD = "upload"
    private const val OFFLINE = "offline"
    private const val REFRESH = "refresh"

    /** Uploads the queue as soon as there is a network. */
    fun upload(ctx: Context) = WorkManager.getInstance(ctx).enqueueUniqueWork(
        UPLOAD, ExistingWorkPolicy.APPEND_OR_REPLACE,
        OneTimeWorkRequestBuilder<UploadWorker>()
            .setConstraints(Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build())
            .setBackoffCriteria(BackoffPolicy.EXPONENTIAL, 30, TimeUnit.SECONDS).build()
    )

    /** Downloads newly chosen offline files (on Wi-Fi only, if so set). */
    fun syncOffline(ctx: Context) = WorkManager.getInstance(ctx).enqueueUniqueWork(
        OFFLINE, ExistingWorkPolicy.REPLACE,
        OneTimeWorkRequestBuilder<OfflineWorker>().setConstraints(network(ctx)).build()
    )

    private fun network(ctx: Context) = Constraints.Builder().setRequiredNetworkType(
        if (Drive.get(ctx).settings.offlineWifiOnly) NetworkType.UNMETERED else NetworkType.CONNECTED
    )
        .setRequiresBatteryNotLow(true).build()

    /** Keeps offline files up to date: every few hours, on Wi-Fi (if so set), not on a low battery. */
    fun schedule(ctx: Context) {
        val s = Drive.get(ctx).settings
        WorkManager.getInstance(ctx).enqueueUniquePeriodicWork(
            REFRESH, ExistingPeriodicWorkPolicy.UPDATE,
            PeriodicWorkRequestBuilder<RefreshWorker>(s.refreshHours.toLong().coerceAtLeast(1), TimeUnit.HOURS)
                .setConstraints(network(ctx)).build()
        )
    }

    fun cancelAll(ctx: Context) = WorkManager.getInstance(ctx).run {
        cancelUniqueWork(UPLOAD); cancelUniqueWork(OFFLINE); cancelUniqueWork(REFRESH)
    }

    private fun run(tag: String, f: () -> Unit): androidx.work.ListenableWorker.Result = try {
        f()
        androidx.work.ListenableWorker.Result.success()
    } catch (e: IOException) {
        Log.w("CloudDrive", "$tag: $e")
        if (permanent(e)) androidx.work.ListenableWorker.Result.failure()
        else androidx.work.ListenableWorker.Result.retry()
    }

    /** Whether the server refused the request, so retrying soon will not help. */
    fun permanent(e: IOException) = e is ApiException && e.status in 400..499 && e.status != 429 && e.status != 408

    class UploadWorker(ctx: Context, p: WorkerParameters) : Worker(ctx, p) {
        override fun doWork() = run("upload") {
            val d = Drive.get(applicationContext)
            if (d.unlocked) d.processUploads()
        }
    }

    class OfflineWorker(ctx: Context, p: WorkerParameters) : Worker(ctx, p) {
        override fun doWork() = run("offline") {
            val d = Drive.get(applicationContext)
            if (d.unlocked) {
                d.refresh(); d.syncOffline()
            }
        }
    }

    class RefreshWorker(ctx: Context, p: WorkerParameters) : Worker(ctx, p) {
        override fun doWork() = run("refresh") {
            val d = Drive.get(applicationContext)
            if (!d.unlocked) return@run
            d.refresh()
            if (d.db.pinnedAll().isNotEmpty()) d.syncOffline()
            if (d.db.uploads().isNotEmpty()) d.processUploads()
        }
    }
}
