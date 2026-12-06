//go:build windows

package ipsec

import "errors"

func (s *SocketManager) SetUDPEncap() error {
	return errors.New("kernel UDP_ENCAP_ESPINUDP is not used on Windows userspace dataplane")
}
