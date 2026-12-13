package com.kardfi.app

import android.content.Context
import android.se.omapi.Channel
import android.se.omapi.SEService
import android.se.omapi.Session
import java.util.concurrent.CountDownLatch
import java.util.concurrent.Executors
import java.util.concurrent.TimeUnit

/**
 * Android OMAPI (Open Mobile API) backend for accessing built-in SIM / eSIM slots
 * when carrier privileges / ARA-M access rules allow.
 */
class OmapiReader(private val context: Context) : CardReaderBackend {

    companion object {
        const val PREFIX = "OMAPI: "
    }

    private var seService: SEService? = null
    private var activeSession: Session? = null
    private var activeChannel: Channel? = null
    private val executor = Executors.newSingleThreadExecutor()

    override fun prefix(): String = PREFIX

    @Synchronized
    private fun ensureService(): SEService? {
        val cur = seService
        if (cur != null && cur.isConnected) return cur

        val latch = CountDownLatch(1)
        val svc = try {
            SEService(context, executor) {
                latch.countDown()
            }
        } catch (_: Throwable) {
            return null
        }
        latch.await(3, TimeUnit.SECONDS)
        if (!svc.isConnected) {
            try {
                svc.shutdown()
            } catch (_: Throwable) {
            }
            return null
        }
        seService = svc
        return svc
    }

    override fun listReaders(): List<String> {
        val svc = ensureService() ?: return emptyList()
        return try {
            svc.readers
                .filter { it.name.startsWith("SIM", ignoreCase = true) && it.isSecureElementPresent }
                .map { "$PREFIX${it.name}" }
        } catch (_: Throwable) {
            emptyList()
        }
    }

    @Synchronized
    override fun open(readerName: String): String {
        close()
        val svc = ensureService()
            ?: throw IllegalStateException("当前设备未启用 Android OMAPI 服务，请改用 USB-C OTG 外接读卡器")

        val rawName = readerName.removePrefix(PREFIX)
        val target = svc.readers.firstOrNull {
            it.isSecureElementPresent && (it.name == rawName || "$PREFIX${it.name}" == readerName)
        } ?: svc.readers.firstOrNull {
            it.name.startsWith("SIM", ignoreCase = true) && it.isSecureElementPresent
        } ?: throw IllegalStateException("未在机内卡槽检测到可用 SIM/eSIM（OMAPI）")

        activeSession = try {
            target.openSession()
        } catch (e: SecurityException) {
            throw IllegalStateException("无权通过 OMAPI 访问机内 SIM 卡（受运营商 ARA-M 签名限制），请外接 USB-C OTG 读卡器（如 SCR Prime）")
        }
        return "$PREFIX${target.name}"
    }

    @Synchronized
    override fun transmit(apdu: ByteArray): ByteArray {
        val session = activeSession ?: throw IllegalStateException("OMAPI 会话未打开")
        if (apdu.size < 4) throw IllegalArgumentException("APDU 长度不足")

        val cla = apdu[0].toInt() and 0xFF
        val ins = apdu[1].toInt() and 0xFF
        val p1 = apdu[2].toInt() and 0xFF
        val p2 = apdu[3].toInt() and 0xFF

        // Virtualize MANAGE CHANNEL OPEN (00 70 00 00) for pure-Go LPA clients: Android OMAPI opens the real channel during SELECT AID.
        if (cla == 0x00 && ins == 0x70 && p1 == 0x00 && p2 == 0x00) {
            return byteArrayOf(0x01, 0x90.toByte(), 0x00)
        }

        // Virtualize MANAGE CHANNEL CLOSE (00 70 80 ch) by closing the active OMAPI channel.
        if ((cla and 0xFC) == 0x00 && ins == 0x70 && p1 == 0x80) {
            try {
                activeChannel?.close()
            } catch (_: Throwable) {
            }
            activeChannel = null
            return byteArrayOf(0x90.toByte(), 0x00)
        }

        // Intercept TERMINAL CAPABILITY (80 AA 00 00) when sent before logical channel open.
        if (activeChannel == null && (cla and 0xFC) == 0x80 && ins == 0xAA) {
            return byteArrayOf(0x90.toByte(), 0x00)
        }

        // OMAPI forbids raw SELECT AID via Channel.transmit(); intercept SELECT by DF Name (0xA4 0x04)
        if ((cla and 0xFC) == 0x00 && ins == 0xA4 && p1 == 0x04 && apdu.size >= 5) {
            val lc = apdu[4].toInt() and 0xFF
            if (apdu.size >= 5 + lc) {
                val aid = apdu.copyOfRange(5, 5 + lc)
                val aidHex = aid.toHexUpper()
                try {
                    activeChannel?.close()
                } catch (_: Throwable) {
                }
                activeChannel = null
                val ch = try {
                    session.openLogicalChannel(aid)
                } catch (e: SecurityException) {
                    if (aidHex.startsWith("A0000005591010")) {
                        throw IllegalStateException("机内卡槽 eUICC 的 ARA-M 安全规则未授权本应用签名访问 ISD-R；请使用开放 ARA-M 的可写 eSIM 卡或外接 USB-C OTG 读卡器")
                    }
                    throw IllegalStateException("机内 SIM 卡槽拒绝第三方 App 访问该 USIM/ISIM 应用（ARA-M 权限不足）；无 Root 手机请外接 USB-C OTG 读卡器使用")
                } ?: throw IllegalStateException("OMAPI 无法打开逻辑通道 (AID=$aidHex)")
                activeChannel = ch
                val selResp = ch.selectResponse
                return if (selResp != null && selResp.size >= 2) selResp else byteArrayOf(0x90.toByte(), 0x00)
            }
        }

        var ch = activeChannel
        if (ch == null) {
            ch = try {
                session.openBasicChannel(null)
            } catch (_: SecurityException) {
                null
            } catch (_: Throwable) {
                null
            } ?: throw IllegalStateException("Android OMAPI 限制第三方 App 打开基础通道（3F00/USIM）；管理内置卡槽 eSIM 请使用「eSIM 与设置」页，VoWiFi 请外接 USB-C OTG 读卡器")
            activeChannel = ch
        }

        // Clear logical channel bits (lowest 2 bits of CLA when CLA < 0x40 / 0x80) because OMAPI inserts channel ID automatically
        val cleanApdu = apdu.copyOf()
        if ((cleanApdu[0].toInt() and 0x40) == 0) {
            cleanApdu[0] = (cleanApdu[0].toInt() and 0xFC).toByte()
        }
        return try {
            ch.transmit(cleanApdu)
        } catch (e: SecurityException) {
            throw IllegalStateException("OMAPI APDU 发送被系统权限拦截（请改用 USB-C OTG 读卡器）: ${e.message}")
        }
    }

    @Synchronized
    override fun close() {
        try {
            activeChannel?.close()
        } catch (_: Throwable) {
        }
        activeChannel = null
        try {
            activeSession?.close()
        } catch (_: Throwable) {
        }
        activeSession = null
    }

    fun shutdown() {
        close()
        try {
            seService?.shutdown()
        } catch (_: Throwable) {
        }
        seService = null
        executor.shutdownNow()
    }
}
