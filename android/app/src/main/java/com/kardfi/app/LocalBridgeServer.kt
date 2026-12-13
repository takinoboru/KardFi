package com.kardfi.app

import org.json.JSONArray
import org.json.JSONObject
import java.io.BufferedInputStream
import java.io.ByteArrayOutputStream
import java.io.InputStream
import java.net.InetAddress
import java.net.ServerSocket
import java.net.Socket
import java.nio.charset.StandardCharsets
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicBoolean

/**
 * Lightweight localhost-only HTTP/1.1 JSON server bridging the Go core binary
 * with Android's USB CCID reader, OMAPI SE readers, system notifications, and clipboard.
 */
class LocalBridgeServer(
    private val authToken: String,
    private val usbReader: UsbCcidReader,
    private val omapiReader: OmapiReader,
    private val onNotify: (sender: String, cardLabel: String, content: String, otp: String, at: String) -> Unit,
    private val onClipboard: (text: String) -> Unit
) {
    private val running = AtomicBoolean(false)
    private val pool = Executors.newCachedThreadPool()
    private var serverSocket: ServerSocket? = null
    private var activeBackend: CardReaderBackend? = null

    val port: Int
        get() = serverSocket?.localPort ?: 0

    fun start(): Int {
        if (running.getAndSet(true)) return port
        val ss = ServerSocket(0, 16, InetAddress.getByName("127.0.0.1"))
        serverSocket = ss
        pool.execute {
            while (running.get() && !ss.isClosed) {
                try {
                    val sock = ss.accept()
                    pool.execute { handleSocket(sock) }
                } catch (_: Exception) {
                    if (!running.get()) break
                }
            }
        }
        return ss.localPort
    }

    fun stop() {
        running.set(false)
        try {
            activeBackend?.close()
        } catch (_: Exception) {
        }
        try {
            serverSocket?.close()
        } catch (_: Exception) {
        }
        pool.shutdownNow()
    }

    private fun handleSocket(sock: Socket) {
        sock.use { s ->
            s.soTimeout = 30000
            val inp = BufferedInputStream(s.getInputStream())
            val req = readHttpRequest(inp) ?: return
            if (req.headers["x-kardfi-token"] != authToken) {
                writeJson(s, 401, JSONObject().put("error", "unauthorized"))
                return
            }

            try {
                when (req.path) {
                    "/readers" -> {
                        val list = JSONArray()
                        usbReader.listReaders().forEach { list.put(it) }
                        omapiReader.listReaders().forEach { list.put(it) }
                        writeJson(s, 200, JSONObject().put("readers", list))
                    }

                    "/open" -> {
                        val json = parseJson(req.body)
                        val requested = json.optString("reader", "").trim()
                        val usbAvailable = usbReader.listReaders()
                        val omapiAvailable = omapiReader.listReaders()
                        val backend: CardReaderBackend = when {
                            requested.startsWith(OmapiReader.PREFIX) -> omapiReader
                            requested.startsWith(UsbCcidReader.PREFIX) -> usbReader
                            usbAvailable.isNotEmpty() -> usbReader
                            omapiAvailable.isNotEmpty() -> omapiReader
                            else -> usbReader
                        }
                        synchronized(this) {
                            activeBackend?.close()
                            activeBackend = null
                            val openedName = backend.open(requested)
                            activeBackend = backend
                            writeJson(s, 200, JSONObject().put("reader", openedName))
                        }
                    }

                    "/transmit" -> {
                        val json = parseJson(req.body)
                        val apduHex = json.optString("apdu", "")
                        val backend = synchronized(this) { activeBackend }
                            ?: throw IllegalStateException("读卡器会话未打开")
                        val resp = backend.transmit(apduHex.hexToBytes())
                        writeJson(s, 200, JSONObject().put("response", resp.toHexUpper()))
                    }

                    "/close" -> {
                        synchronized(this) {
                            activeBackend?.close()
                            activeBackend = null
                        }
                        writeJson(s, 200, JSONObject().put("ok", true))
                    }

                    "/notify" -> {
                        val json = parseJson(req.body)
                        onNotify(
                            json.optString("sender", "KardFi"),
                            json.optString("card_label", ""),
                            json.optString("content", ""),
                            json.optString("otp", ""),
                            json.optString("at", "")
                        )
                        writeJson(s, 200, JSONObject().put("ok", true))
                    }

                    "/clipboard" -> {
                        val json = parseJson(req.body)
                        val text = json.optString("text", "")
                        onClipboard(text)
                        writeJson(s, 200, JSONObject().put("ok", true))
                    }

                    else -> writeJson(s, 404, JSONObject().put("error", "not found"))
                }
            } catch (e: Exception) {
                writeJson(s, 400, JSONObject().put("error", e.message ?: e.javaClass.simpleName))
            }
        }
    }

    private fun parseJson(bytes: ByteArray): JSONObject {
        val raw = String(bytes, StandardCharsets.UTF_8).trim()
        return if (raw.isEmpty()) JSONObject() else JSONObject(raw)
    }

    private data class HttpReq(
        val method: String,
        val path: String,
        val headers: Map<String, String>,
        val body: ByteArray
    )

    private fun readHttpRequest(inp: InputStream): HttpReq? {
        val headerBytes = ByteArrayOutputStream()
        var matched = 0
        while (true) {
            val b = inp.read()
            if (b == -1) return null
            headerBytes.write(b)
            val arr = headerBytes.toByteArray()
            val n = arr.size
            if (n >= 4 && arr[n - 4] == 13.toByte() && arr[n - 3] == 10.toByte() &&
                arr[n - 2] == 13.toByte() && arr[n - 1] == 10.toByte()
            ) {
                matched = n
                break
            }
            if (n > 32768) return null
        }
        val headerStr = String(headerBytes.toByteArray(), 0, matched - 4, StandardCharsets.US_ASCII)
        val lines = headerStr.split("\r\n")
        if (lines.isEmpty()) return null
        val reqParts = lines[0].split(" ")
        if (reqParts.size < 2) return null
        val method = reqParts[0].uppercase()
        val path = reqParts[1].substringBefore("?")

        val headers = mutableMapOf<String, String>()
        for (i in 1 until lines.size) {
            val idx = lines[i].indexOf(':')
            if (idx > 0) {
                headers[lines[i].substring(0, idx).trim().lowercase()] = lines[i].substring(idx + 1).trim()
            }
        }
        val contentLen = headers["content-length"]?.toIntOrNull() ?: 0
        val body = if (contentLen > 0 && contentLen < 4 * 1024 * 1024) {
            val buf = ByteArray(contentLen)
            var read = 0
            while (read < contentLen) {
                val r = inp.read(buf, read, contentLen - read)
                if (r <= 0) break
                read += r
            }
            if (read == contentLen) buf else buf.copyOf(read)
        } else {
            ByteArray(0)
        }
        return HttpReq(method, path, headers, body)
    }

    private fun writeJson(sock: Socket, code: Int, json: JSONObject) {
        val body = json.toString().toByteArray(StandardCharsets.UTF_8)
        val statusText = when (code) {
            200 -> "OK"
            400 -> "Bad Request"
            401 -> "Unauthorized"
            404 -> "Not Found"
            else -> "Error"
        }
        val hdr = "HTTP/1.1 $code $statusText\r\n" +
            "Content-Type: application/json; charset=utf-8\r\n" +
            "Content-Length: ${body.size}\r\n" +
            "Connection: close\r\n\r\n"
        val out = sock.getOutputStream()
        out.write(hdr.toByteArray(StandardCharsets.US_ASCII))
        out.write(body)
        out.flush()
    }
}
