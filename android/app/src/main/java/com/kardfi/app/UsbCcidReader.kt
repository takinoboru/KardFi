package com.kardfi.app

import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.hardware.usb.UsbConstants
import android.hardware.usb.UsbDevice
import android.hardware.usb.UsbDeviceConnection
import android.hardware.usb.UsbEndpoint
import android.hardware.usb.UsbInterface
import android.hardware.usb.UsbManager
import android.os.Build
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicBoolean
import java.util.concurrent.atomic.AtomicInteger

/**
 * Pure-Kotlin USB Host CCID (Smart Card Device Class 0x0B) driver.
 * Supports USB-C OTG smart card readers such as SCR Prime, ACS ACR38U, Alcor Link, etc.
 */
class UsbCcidReader(private val context: Context) : CardReaderBackend {

    companion object {
        const val PREFIX = "USB: "
        private const val ACTION_USB_PERMISSION = "com.kardfi.app.USB_PERMISSION"

        private const val CCID_PC_TO_RDR_ICC_POWER_ON = 0x62.toByte()
        private const val CCID_PC_TO_RDR_ICC_POWER_OFF = 0x63.toByte()
        private const val CCID_PC_TO_RDR_XFR_BLOCK = 0x6F.toByte()

        private const val CCID_RDR_TO_PC_DATA_BLOCK = 0x80.toByte()
    }

    private val usbManager: UsbManager?
        get() = context.getSystemService(Context.USB_SERVICE) as? UsbManager

    private var activeDevice: UsbDevice? = null
    private var activeConnection: UsbDeviceConnection? = null
    private var activeInterface: UsbInterface? = null
    private var bulkIn: UsbEndpoint? = null
    private var bulkOut: UsbEndpoint? = null
    private val seq = AtomicInteger(0)

    override fun prefix(): String = PREFIX

    private fun findCcidDevices(): List<Pair<String, UsbDevice>> {
        val mgr = usbManager ?: return emptyList()
        val out = mutableListOf<Pair<String, UsbDevice>>()
        for (dev in mgr.deviceList.values) {
            if (findCcidInterface(dev) != null) {
                val product = dev.productName?.trim()?.takeIf { it.isNotEmpty() }
                    ?: "CCID %04X:%04X".format(dev.vendorId, dev.productId)
                out.add("$PREFIX$product" to dev)
            }
        }
        return out
    }

    private fun findCcidInterface(dev: UsbDevice): UsbInterface? {
        for (i in 0 until dev.interfaceCount) {
            val iface = dev.getInterface(i)
            if (iface.interfaceClass == UsbConstants.USB_CLASS_CSCID) {
                return iface
            }
        }
        return null
    }

    override fun listReaders(): List<String> = findCcidDevices().map { it.first }

    @Synchronized
    override fun open(readerName: String): String {
        close()
        val mgr = usbManager ?: throw IllegalStateException("Android 设备不支持 USB Host")
        val candidates = findCcidDevices()
        if (candidates.isEmpty()) {
            throw IllegalStateException("未检测到 USB CCID 读卡器，请确认已通过 OTG 转接头插好读卡器并开启 OTG 开关")
        }
        val target = candidates.firstOrNull { it.first == readerName } ?: candidates.first()
        val dev = target.second

        if (!mgr.hasPermission(dev)) {
            requestPermissionSync(mgr, dev)
        }

        val iface = findCcidInterface(dev)
            ?: throw IllegalStateException("设备 ${target.first} 缺少 CCID 接口")

        var epIn: UsbEndpoint? = null
        var epOut: UsbEndpoint? = null
        for (i in 0 until iface.endpointCount) {
            val ep = iface.getEndpoint(i)
            if (ep.type == UsbConstants.USB_ENDPOINT_XFER_BULK) {
                if (ep.direction == UsbConstants.USB_DIR_IN) epIn = ep
                else epOut = ep
            }
        }
        if (epIn == null || epOut == null) {
            throw IllegalStateException("USB 读卡器缺少 Bulk IN/OUT 端点")
        }

        val conn = mgr.openDevice(dev)
            ?: throw IllegalStateException("无法打开 USB 设备 ${target.first}，请授予 USB 访问权限")

        if (!conn.claimInterface(iface, true)) {
            conn.close()
            throw IllegalStateException("无法占用 USB CCID 接口（可能被其他 App 占用）")
        }

        activeDevice = dev
        activeConnection = conn
        activeInterface = iface
        bulkIn = epIn
        bulkOut = epOut
        seq.set(0)

        try {
            powerOnIcc()
        } catch (e: Exception) {
            close()
            throw e
        }
        return target.first
    }

    private fun requestPermissionSync(mgr: UsbManager, dev: UsbDevice) {
        val latch = CountDownLatch(1)
        val granted = AtomicBoolean(false)
        val receiver = object : BroadcastReceiver() {
            override fun onReceive(ctx: Context?, intent: Intent?) {
                if (intent?.action == ACTION_USB_PERMISSION) {
                    granted.set(intent.getBooleanExtra(UsbManager.EXTRA_PERMISSION_GRANTED, false))
                    latch.countDown()
                }
            }
        }
        val filter = IntentFilter(ACTION_USB_PERMISSION)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            context.registerReceiver(receiver, filter, Context.RECEIVER_NOT_EXPORTED)
        } else {
            context.registerReceiver(receiver, filter)
        }
        try {
            val flags = PendingIntent.FLAG_UPDATE_CURRENT or
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) PendingIntent.FLAG_MUTABLE else 0
            val pi = PendingIntent.getBroadcast(context, 0, Intent(ACTION_USB_PERMISSION).setPackage(context.packageName), flags)
            mgr.requestPermission(dev, pi)
            latch.await(20, TimeUnit.SECONDS)
        } finally {
            try {
                context.unregisterReceiver(receiver)
            } catch (_: Exception) {
            }
        }
        if (!granted.get() && !mgr.hasPermission(dev)) {
            throw IllegalStateException("未授予 USB 读卡器访问权限，请在系统弹窗中点击“允许”")
        }
    }

    private fun powerOnIcc() {
        var lastErr: Exception? = null
        // Try auto-voltage (0x00), then 5V (0x01), 3V (0x02), 1.8V (0x03)
        for (voltage in byteArrayOf(0x00, 0x01, 0x02, 0x03)) {
            try {
                val frame = ByteArray(10)
                frame[0] = CCID_PC_TO_RDR_ICC_POWER_ON
                frame[5] = 0x00 // slot 0
                frame[6] = nextSeq()
                frame[7] = voltage
                val atr = exchangeCcid(frame)
                if (atr.isNotEmpty()) return
            } catch (e: Exception) {
                lastErr = e
            }
        }
        throw IllegalStateException("SIM 卡上电失败，请确认 SIM 卡已插紧: ${lastErr?.message ?: "unknown"}")
    }

    @Synchronized
    override fun transmit(apdu: ByteArray): ByteArray {
        val header = ByteArray(10 + apdu.size)
        header[0] = CCID_PC_TO_RDR_XFR_BLOCK
        val len = apdu.size
        header[1] = (len and 0xFF).toByte()
        header[2] = ((len ushr 8) and 0xFF).toByte()
        header[3] = ((len ushr 16) and 0xFF).toByte()
        header[4] = ((len ushr 24) and 0xFF).toByte()
        header[5] = 0x00 // slot 0
        header[6] = nextSeq()
        header[7] = 0x00 // BWI
        header[8] = 0x00
        header[9] = 0x00
        System.arraycopy(apdu, 0, header, 10, apdu.size)
        return exchangeCcid(header)
    }

    private fun nextSeq(): Byte = (seq.incrementAndGet() and 0xFF).toByte()

    private fun exchangeCcid(outPacket: ByteArray): ByteArray {
        val conn = activeConnection ?: throw IllegalStateException("USB 读卡器会话已关闭")
        val epOut = bulkOut ?: throw IllegalStateException("Missing bulkOut")
        val epIn = bulkIn ?: throw IllegalStateException("Missing bulkIn")

        var offset = 0
        while (offset < outPacket.size) {
            val chunk = outPacket.copyOfRange(offset, outPacket.size)
            val sent = conn.bulkTransfer(epOut, chunk, chunk.size, 8000)
            if (sent <= 0) {
                throw IllegalStateException("USB CCID 发送失败 (sent=$sent)")
            }
            offset += sent
        }

        val expectedSeq = outPacket[6]
        val buf = ByteArray(maxOf(4096, epIn.maxPacketSize))
        var attempts = 0
        while (attempts++ < 30) {
            val n = conn.bulkTransfer(epIn, buf, buf.size, 10000)
            if (n < 10) {
                throw IllegalStateException("USB CCID 接收响应超时或长度不足 ($n)")
            }
            val msgType = buf[0]
            val dwLen = (buf[1].toInt() and 0xFF) or
                ((buf[2].toInt() and 0xFF) shl 8) or
                ((buf[3].toInt() and 0xFF) shl 16) or
                ((buf[4].toInt() and 0xFF) shl 24)
            val bSeq = buf[6]
            val bStatus = buf[7].toInt() and 0xFF
            val bError = buf[8].toInt() and 0xFF

            if (msgType != CCID_RDR_TO_PC_DATA_BLOCK || bSeq != expectedSeq) {
                continue
            }

            // Read remaining payload bytes if dwLen > (n - 10)
            val payload = ByteArray(dwLen)
            var copied = minOf(dwLen, n - 10)
            if (copied > 0) {
                System.arraycopy(buf, 10, payload, 0, copied)
            }
            while (copied < dwLen) {
                val m = conn.bulkTransfer(epIn, buf, buf.size, 5000)
                if (m <= 0) throw IllegalStateException("USB CCID 读取续传数据失败")
                val take = minOf(dwLen - copied, m)
                System.arraycopy(buf, 0, payload, copied, take)
                copied += take
            }

            val cmdStatus = (bStatus ushr 6) and 0x03
            if (cmdStatus == 2) {
                // Time extension requested by smart card: wait for next RDR_to_PC_DataBlock
                continue
            }
            if (cmdStatus == 1) {
                throw IllegalStateException("CCID 卡命令失败: status=0x%02X error=0x%02X".format(bStatus, bError))
            }
            return payload
        }
        throw IllegalStateException("USB CCID 等待卡片响应超时")
    }

    @Synchronized
    override fun close() {
        val conn = activeConnection
        val iface = activeInterface
        if (conn != null) {
            try {
                if (bulkOut != null && bulkIn != null) {
                    val off = ByteArray(10)
                    off[0] = CCID_PC_TO_RDR_ICC_POWER_OFF
                    off[6] = nextSeq()
                    conn.bulkTransfer(bulkOut, off, off.size, 1000)
                }
            } catch (_: Exception) {
            }
            if (iface != null) {
                try {
                    conn.releaseInterface(iface)
                } catch (_: Exception) {
                }
            }
            try {
                conn.close()
            } catch (_: Exception) {
            }
        }
        activeDevice = null
        activeConnection = null
        activeInterface = null
        bulkIn = null
        bulkOut = null
    }
}
