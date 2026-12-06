//go:build windows

package pcsc

import (
	"fmt"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	scardSSuccess           = 0x00000000
	scardENoReadersAvail    = 0x8010002E
	scardScopeSystem        = 2
	scardShareShared        = 2
	scardProtocolT0         = 1
	scardProtocolT1         = 2
	scardLeaveCard          = 0
)

var (
	modWinSCard              = windows.NewLazySystemDLL("winscard.dll")
	procSCardEstablishCtx    = modWinSCard.NewProc("SCardEstablishContext")
	procSCardReleaseCtx      = modWinSCard.NewProc("SCardReleaseContext")
	procSCardListReadersW    = modWinSCard.NewProc("SCardListReadersW")
	procSCardConnectW        = modWinSCard.NewProc("SCardConnectW")
	procSCardDisconnect      = modWinSCard.NewProc("SCardDisconnect")
	procSCardTransmit        = modWinSCard.NewProc("SCardTransmit")
)

type scardIORequest struct {
	dwProtocol  uint32
	cbPciLength uint32
}

type windowsSession struct {
	ctx    uintptr
	card   uintptr
	proto  uint32
	reader string
	closed bool
}

// ListReaders returns all connected PC/SC smart card readers on Windows (zero-CGO via winscard.dll).
func ListReaders() ([]string, error) {
	var ctx uintptr
	r, _, _ := procSCardEstablishCtx.Call(scardScopeSystem, 0, 0, uintptr(unsafe.Pointer(&ctx)))
	if uint32(r) != scardSSuccess {
		return nil, fmt.Errorf("SCardEstablishContext failed: 0x%x (请确认 Windows Smart Card 服务已启动)", uint32(r))
	}
	defer procSCardReleaseCtx.Call(ctx)

	var bufLen uint32
	r, _, _ = procSCardListReadersW.Call(ctx, 0, 0, uintptr(unsafe.Pointer(&bufLen)))
	if uint32(r) == scardENoReadersAvail || bufLen == 0 {
		return []string{}, nil
	}
	if uint32(r) != scardSSuccess {
		return nil, fmt.Errorf("SCardListReadersW(len) failed: 0x%x", uint32(r))
	}

	buf := make([]uint16, bufLen)
	r, _, _ = procSCardListReadersW.Call(ctx, 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&bufLen)))
	if uint32(r) != scardSSuccess {
		return nil, fmt.Errorf("SCardListReadersW failed: 0x%x", uint32(r))
	}

	var readers []string
	start := 0
	for i := 0; i < int(bufLen) && i < len(buf); i++ {
		if buf[i] == 0 {
			if i > start {
				readers = append(readers, string(utf16.Decode(buf[start:i])))
			}
			start = i + 1
		}
	}
	return readers, nil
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

	var ctx uintptr
	r, _, _ := procSCardEstablishCtx.Call(scardScopeSystem, 0, 0, uintptr(unsafe.Pointer(&ctx)))
	if uint32(r) != scardSSuccess {
		return nil, fmt.Errorf("SCardEstablishContext failed: 0x%x", uint32(r))
	}

	namePtr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		procSCardReleaseCtx.Call(ctx)
		return nil, err
	}

	var card uintptr
	var proto uint32
	r, _, _ = procSCardConnectW.Call(
		ctx,
		uintptr(unsafe.Pointer(namePtr)),
		scardShareShared,
		scardProtocolT0|scardProtocolT1,
		uintptr(unsafe.Pointer(&card)),
		uintptr(unsafe.Pointer(&proto)),
	)
	if uint32(r) != scardSSuccess {
		procSCardReleaseCtx.Call(ctx)
		return nil, fmt.Errorf("连接读卡器 %q 失败 (0x%x)，请确认已插入 SIM 卡且未被其他软件占用", target, uint32(r))
	}

	return &windowsSession{
		ctx:    ctx,
		card:   card,
		proto:  proto,
		reader: target,
	}, nil
}

func (s *windowsSession) ReaderName() string {
	return s.reader
}

func (s *windowsSession) TransmitRaw(apdu []byte) ([]byte, error) {
	if s.closed {
		return nil, fmt.Errorf("session closed")
	}
	if len(apdu) == 0 {
		return nil, fmt.Errorf("empty APDU")
	}
	pioSend := scardIORequest{
		dwProtocol:  s.proto,
		cbPciLength: uint32(unsafe.Sizeof(scardIORequest{})),
	}
	pioRecv := scardIORequest{
		dwProtocol:  s.proto,
		cbPciLength: uint32(unsafe.Sizeof(scardIORequest{})),
	}
	recv := make([]byte, 1024)
	recvLen := uint32(len(recv))
	r, _, _ := procSCardTransmit.Call(
		s.card,
		uintptr(unsafe.Pointer(&pioSend)),
		uintptr(unsafe.Pointer(&apdu[0])),
		uintptr(len(apdu)),
		uintptr(unsafe.Pointer(&pioRecv)),
		uintptr(unsafe.Pointer(&recv[0])),
		uintptr(unsafe.Pointer(&recvLen)),
	)
	if uint32(r) != scardSSuccess {
		return nil, fmt.Errorf("SCardTransmit failed: 0x%x", uint32(r))
	}
	return recv[:recvLen], nil
}

func (s *windowsSession) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	procSCardDisconnect.Call(s.card, scardLeaveCard)
	procSCardReleaseCtx.Call(s.ctx)
	return nil
}
