//go:build darwin

package pcsc

/*
#cgo LDFLAGS: -framework PCSC
#include <PCSC/winscard.h>
#include <PCSC/wintypes.h>
#include <stdlib.h>

static LONG kf_transmit(
	SCARDHANDLE card,
	DWORD proto,
	const BYTE *sendBuf,
	DWORD sendLen,
	BYTE *recvBuf,
	DWORD *recvLen
) {
	SCARD_IO_REQUEST pioSend;
	SCARD_IO_REQUEST pioRecv;
	pioSend.dwProtocol = proto;
	pioSend.cbPciLength = sizeof(SCARD_IO_REQUEST);
	pioRecv.dwProtocol = proto;
	pioRecv.cbPciLength = sizeof(SCARD_IO_REQUEST);
	return SCardTransmit(card, &pioSend, sendBuf, sendLen, &pioRecv, recvBuf, recvLen);
}
*/
import "C"

import (
	"fmt"
	"strings"
	"unsafe"
)

type darwinSession struct {
	ctx    C.SCARDCONTEXT
	card   C.SCARDHANDLE
	proto  C.DWORD
	reader string
	closed bool
}

// ListReaders returns all connected PC/SC smart card readers on macOS.
func ListReaders() ([]string, error) {
	var ctx C.SCARDCONTEXT
	if rv := C.SCardEstablishContext(C.SCARD_SCOPE_SYSTEM, nil, nil, &ctx); rv != C.SCARD_S_SUCCESS {
		return nil, fmt.Errorf("SCardEstablishContext failed: 0x%x", uint32(rv))
	}
	defer C.SCardReleaseContext(ctx)

	var bufLen C.DWORD
	rv := C.SCardListReaders(ctx, nil, nil, &bufLen)
	if uint32(rv) == 0x8010002E || bufLen == 0 {
		return []string{}, nil
	}
	if rv != C.SCARD_S_SUCCESS {
		return nil, fmt.Errorf("SCardListReaders(len) failed: 0x%x", uint32(rv))
	}
	buf := make([]byte, int(bufLen))
	rv = C.SCardListReaders(ctx, nil, (*C.char)(unsafe.Pointer(&buf[0])), &bufLen)
	if rv != C.SCARD_S_SUCCESS {
		return nil, fmt.Errorf("SCardListReaders failed: 0x%x", uint32(rv))
	}
	return parseMultiString(buf[:int(bufLen)]), nil
}

// Open connects to the specified PC/SC reader (or first available if empty).
func Open(readerName string) (CardSession, error) {
	readers, err := ListReaders()
	if err != nil {
		return nil, err
	}
	if len(readers) == 0 {
		return nil, fmt.Errorf("未检测到任何 PC/SC 读卡器，请检查 USB 连接")
	}
	target := strings.TrimSpace(readerName)
	if target == "" {
		target = readers[0]
	} else {
		found := false
		for _, r := range readers {
			if r == target {
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("找不到读卡器 %q（当前可用: %s）", target, strings.Join(readers, ", "))
		}
	}

	var ctx C.SCARDCONTEXT
	if rv := C.SCardEstablishContext(C.SCARD_SCOPE_SYSTEM, nil, nil, &ctx); rv != C.SCARD_S_SUCCESS {
		return nil, fmt.Errorf("SCardEstablishContext failed: 0x%x", uint32(rv))
	}

	cName := C.CString(target)
	defer C.free(unsafe.Pointer(cName))

	var card C.SCARDHANDLE
	var proto C.DWORD
	rv := C.SCardConnect(
		ctx,
		cName,
		C.SCARD_SHARE_SHARED,
		C.SCARD_PROTOCOL_T0|C.SCARD_PROTOCOL_T1,
		&card,
		&proto,
	)
	if rv != C.SCARD_S_SUCCESS {
		C.SCardReleaseContext(ctx)
		return nil, fmt.Errorf("连接读卡器 %q 失败 (0x%x)，请确认已插入 SIM 卡且未被其他程序独占", target, uint32(rv))
	}

	return &darwinSession{
		ctx:    ctx,
		card:   card,
		proto:  proto,
		reader: target,
	}, nil
}

func (s *darwinSession) ReaderName() string {
	return s.reader
}

func (s *darwinSession) TransmitRaw(apdu []byte) ([]byte, error) {
	if s.closed {
		return nil, fmt.Errorf("session closed")
	}
	if len(apdu) == 0 {
		return nil, fmt.Errorf("empty APDU")
	}
	recv := make([]byte, 1024)
	recvLen := C.DWORD(len(recv))
	rv := C.kf_transmit(
		s.card,
		s.proto,
		(*C.BYTE)(unsafe.Pointer(&apdu[0])),
		C.DWORD(len(apdu)),
		(*C.BYTE)(unsafe.Pointer(&recv[0])),
		&recvLen,
	)
	if rv != C.SCARD_S_SUCCESS {
		return nil, fmt.Errorf("SCardTransmit failed: 0x%x", uint32(rv))
	}
	return recv[:int(recvLen)], nil
}

func (s *darwinSession) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	C.SCardDisconnect(s.card, C.SCARD_LEAVE_CARD)
	C.SCardReleaseContext(s.ctx)
	return nil
}

func parseMultiString(buf []byte) []string {
	var out []string
	start := 0
	for i := 0; i < len(buf); i++ {
		if buf[i] == 0 {
			if i > start {
				out = append(out, string(buf[start:i]))
			}
			start = i + 1
		}
	}
	return out
}
