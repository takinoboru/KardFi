//go:build !windows

package ipsec

import (
	"fmt"
	"syscall"

	"github.com/1239t/swu-go/pkg/logger"
)

func (s *SocketManager) SetUDPEncap() error {
	rawConn, err := s.Conn.SyscallConn()
	if err != nil {
		return fmt.Errorf("获取 SyscallConn 失败: %v", err)
	}

	var setErr error
	err = rawConn.Control(func(fd uintptr) {
		const (
			solUDP           = 17 // SOL_UDP
			udpEncap         = 100
			udpEncapESPInUDP = 2
		)
		setErr = syscall.SetsockoptInt(int(fd), solUDP, udpEncap, udpEncapESPInUDP)
	})
	if err != nil {
		return fmt.Errorf("Control 调用失败: %v", err)
	}
	if setErr != nil {
		return fmt.Errorf("设置 UDP_ENCAP_ESPINUDP 失败: %v", setErr)
	}

	logger.Info("已在 socket 上设置 UDP_ENCAP_ESPINUDP",
		logger.String("local", s.LocalAddr.String()))
	return nil
}
