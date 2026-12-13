package com.kardfi.app

/**
 * Unified interface for Android smart card access (USB-C OTG CCID readers & OMAPI built-in SIM/eUICC).
 */
interface CardReaderBackend {
    fun prefix(): String
    fun listReaders(): List<String>
    fun open(readerName: String): String
    fun transmit(apdu: ByteArray): ByteArray
    fun close()
}

fun ByteArray.toHexUpper(): String = joinToString("") { "%02X".format(it) }

fun String.hexToBytes(): ByteArray {
    val clean = trim().replace(" ", "")
    require(clean.length % 2 == 0) { "Odd hex length: ${clean.length}" }
    return ByteArray(clean.length / 2) { i ->
        clean.substring(i * 2, i * 2 + 2).toInt(16).toByte()
    }
}
