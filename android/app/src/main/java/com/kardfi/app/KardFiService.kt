package com.kardfi.app

import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.Intent
import android.net.ConnectivityManager
import android.os.Build
import android.os.Handler
import android.os.IBinder
import android.os.Looper
import android.util.Log
import androidx.core.app.NotificationCompat
import java.io.File
import java.security.SecureRandom
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger

class KardFiService : Service() {

    companion object {
        private const val TAG = "KardFiService"
        private const val CHANNEL_SERVICE = "kardfi_service"
        private const val CHANNEL_SMS = "kardfi_sms"
        private const val SERVICE_NOTIF_ID = 1001
        const val EXTRA_RESCAN = "rescan"
    }

    private val smsNotifSeq = AtomicInteger(2000)
    private val mainHandler = Handler(Looper.getMainLooper())
    private val starting = AtomicBoolean(false)

    private var bridgeToken: String = ""
    private var usbReader: UsbCcidReader? = null
    private var omapiReader: OmapiReader? = null
    private var bridgeServer: LocalBridgeServer? = null
    private var goProcess: Process? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onCreate() {
        super.onCreate()
        createNotificationChannels()
        startForeground(SERVICE_NOTIF_ID, buildServiceNotification("正在启动 KardFi 本地 VoWiFi 引擎..."))

        val rnd = ByteArray(16)
        SecureRandom().nextBytes(rnd)
        bridgeToken = rnd.toHexUpper()

        val usb = UsbCcidReader(this).also { usbReader = it }
        val omapi = OmapiReader(this).also { omapiReader = it }

        val srv = LocalBridgeServer(
            authToken = bridgeToken,
            usbReader = usb,
            omapiReader = omapi,
            onNotify = { sender, cardLabel, content, otp, _ ->
                showSmsNotification(sender, cardLabel, content, otp)
            },
            onClipboard = { text ->
                copyToClipboard(text)
            }
        )
        bridgeServer = srv
        val bridgePort = srv.start()
        startGoCore(bridgePort)
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (goProcess?.isAlive != true && !starting.get()) {
            val port = bridgeServer?.port ?: 0
            if (port > 0) startGoCore(port)
        }
        return START_STICKY
    }

    override fun onDestroy() {
        super.onDestroy()
        try {
            goProcess?.destroy()
        } catch (_: Exception) {
        }
        goProcess = null
        try {
            bridgeServer?.stop()
        } catch (_: Exception) {
        }
        bridgeServer = null
        try {
            usbReader?.close()
        } catch (_: Exception) {
        }
        try {
            omapiReader?.shutdown()
        } catch (_: Exception) {
        }
    }

    private fun startGoCore(bridgePort: Int) {
        if (starting.getAndSet(true)) return
        Thread {
            try {
                val nativeLibDir = applicationInfo.nativeLibraryDir
                val coreExe = File(nativeLibDir, "libkardfi_core.so")
                if (!coreExe.exists()) {
                    Log.e(TAG, "Missing native Go core binary at ${coreExe.absolutePath}")
                    updateServiceNotification("缺少内核文件 libkardfi_core.so")
                    return@Thread
                }
                coreExe.setExecutable(true, false)

                val dataDir = File(filesDir, "kardfi_data").apply { mkdirs() }
                val dnsCsv = queryActiveDnsCsv()
                val cmd = mutableListOf(
                    coreExe.absolutePath,
                    "--addr", "127.0.0.1:8765",
                    "--data", dataDir.absolutePath,
                    "--auto-connect=true",
                    "--open=false",
                    "--apdu-bridge", "http://127.0.0.1:$bridgePort",
                    "--bridge-token", bridgeToken
                )
                if (dnsCsv.isNotEmpty()) {
                    cmd.add("--dns")
                    cmd.add(dnsCsv)
                }

                val pb = ProcessBuilder(cmd)
                pb.directory(filesDir)
                pb.redirectErrorStream(true)
                val proc = pb.start()
                goProcess = proc
                updateServiceNotification("KardFi 运行中 · 点击打开控制台 (http://127.0.0.1:8765)")

                proc.inputStream.bufferedReader().useLines { lines ->
                    lines.forEach { line ->
                        Log.i("KardFiCore", line)
                    }
                }
                val code = proc.waitFor()
                Log.w(TAG, "KardFi Go core exited with code $code")
            } catch (e: Exception) {
                Log.e(TAG, "Failed to launch KardFi Go core", e)
                updateServiceNotification("启动失败: ${e.message}")
            } finally {
                starting.set(false)
            }
        }.start()
    }

    private fun queryActiveDnsCsv(): String {
        return try {
            val cm = getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager ?: return ""
            val lp = cm.getLinkProperties(cm.activeNetwork) ?: return ""
            val v4 = lp.dnsServers
                .mapNotNull { it.hostAddress }
                .filter { !it.contains(':') }
            val combined = v4 + listOf("223.5.5.5", "8.8.8.8", "1.1.1.1")
            combined.distinct().joinToString(",")
        } catch (_: Exception) {
            "223.5.5.5,8.8.8.8,1.1.1.1"
        }
    }

    private fun copyToClipboard(text: String) {
        if (text.isBlank()) return
        mainHandler.post {
            val cm = getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
            cm?.setPrimaryClip(ClipData.newPlainText("KardFi OTP", text))
        }
    }

    private fun showSmsNotification(sender: String, cardLabel: String, content: String, otp: String) {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        val openIntent = Intent(this, MainActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP
        }
        val piFlags = PendingIntent.FLAG_UPDATE_CURRENT or
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.M) PendingIntent.FLAG_IMMUTABLE else 0
        val contentPi = PendingIntent.getActivity(this, 0, openIntent, piFlags)

        val title = if (otp.isNotEmpty()) "验证码 $otp · $sender" else "KardFi · $sender"
        val sub = cardLabel.ifEmpty { "VoWiFi 短信" }

        val builder = NotificationCompat.Builder(this, CHANNEL_SMS)
            .setSmallIcon(android.R.drawable.sym_action_chat)
            .setContentTitle(title)
            .setContentText(content)
            .setSubText(sub)
            .setStyle(NotificationCompat.BigTextStyle().bigText(content))
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setAutoCancel(true)
            .setContentIntent(contentPi)

        if (otp.isNotEmpty()) {
            val copyIntent = Intent(this, CopyOtpReceiver::class.java).apply {
                putExtra("otp", otp)
            }
            val copyPi = PendingIntent.getBroadcast(
                this,
                smsNotifSeq.incrementAndGet(),
                copyIntent,
                PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
            )
            builder.addAction(android.R.drawable.ic_menu_edit, "复制验证码 $otp", copyPi)
        }

        nm.notify(smsNotifSeq.incrementAndGet(), builder.build())
    }

    private fun buildServiceNotification(text: String) =
        NotificationCompat.Builder(this, CHANNEL_SERVICE)
            .setSmallIcon(android.R.drawable.stat_sys_data_bluetooth)
            .setContentTitle("KardFi VoWiFi")
            .setContentText(text)
            .setOngoing(true)
            .setContentIntent(
                PendingIntent.getActivity(
                    this,
                    0,
                    Intent(this, MainActivity::class.java).apply {
                        flags = Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_SINGLE_TOP
                    },
                    PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
                )
            )
            .build()

    private fun updateServiceNotification(text: String) {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        nm.notify(SERVICE_NOTIF_ID, buildServiceNotification(text))
    }

    private fun createNotificationChannels() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.O) {
            val nm = getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
            val svcCh = NotificationChannel(
                CHANNEL_SERVICE,
                "KardFi 后台保活服务",
                NotificationManager.IMPORTANCE_LOW
            ).apply {
                description = "保持 VoWiFi 注册与实时接听来电/收短信"
            }
            val smsCh = NotificationChannel(
                CHANNEL_SMS,
                "短信与验证码提醒",
                NotificationManager.IMPORTANCE_HIGH
            ).apply {
                description = "收到新短信及验证码时第一时间提醒并支持一键复制"
                enableVibration(true)
            }
            nm.createNotificationChannel(svcCh)
            nm.createNotificationChannel(smsCh)
        }
    }
}
