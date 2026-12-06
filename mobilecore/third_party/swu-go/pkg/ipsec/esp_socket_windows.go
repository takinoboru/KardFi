//go:build windows

package ipsec

import (
	"encoding/binary"
	"errors"
	"net"
	"time"
)

// ESPSocket raw protocol-50 socket is unused in NAT-T UDP mode on Windows.
type ESPSocket struct {
	localAddr  net.IP
	remoteAddr net.IP
	timeout    time.Duration
}

func NewESPSocket(localIP, remoteIP string) (*ESPSocket, error) {
	return nil, errors.New("raw IP protocol 50 ESP socket is not supported on Windows; NAT-T UDP is used")
}

func (s *ESPSocket) Send(data []byte) error                  { return errors.New("unsupported") }
func (s *ESPSocket) Receive() ([]byte, error)                { return nil, errors.New("unsupported") }
func (s *ESPSocket) ReceiveFrom() ([]byte, net.IP, error)    { return nil, nil, errors.New("unsupported") }
func (s *ESPSocket) SetTimeout(timeout time.Duration)        { s.timeout = timeout }
func (s *ESPSocket) Close() error                            { return nil }

func GetSPI(espPacket []byte) (uint32, error) {
	if len(espPacket) < 4 {
		return 0, errors.New("ESP 包太短")
	}
	return binary.BigEndian.Uint32(espPacket[0:4]), nil
}

func GetSequenceNumber(espPacket []byte) (uint32, error) {
	if len(espPacket) < 8 {
		return 0, errors.New("ESP 包太短")
	}
	return binary.BigEndian.Uint32(espPacket[4:8]), nil
}

type ESPSocketUDP struct {
	conn       *net.UDPConn
	remoteAddr *net.UDPAddr
}

func NewESPSocketUDP(localAddr, remoteAddr string) (*ESPSocketUDP, error) {
	local, err := net.ResolveUDPAddr("udp", localAddr)
	if err != nil {
		return nil, err
	}
	remote, err := net.ResolveUDPAddr("udp", remoteAddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", local)
	if err != nil {
		return nil, err
	}
	return &ESPSocketUDP{conn: conn, remoteAddr: remote}, nil
}

func (s *ESPSocketUDP) Send(data []byte) error {
	_, err := s.conn.WriteToUDP(data, s.remoteAddr)
	return err
}

func (s *ESPSocketUDP) Receive() ([]byte, error) {
	buf := make([]byte, 2048)
	n, _, err := s.conn.ReadFromUDP(buf)
	if err != nil {
		return nil, err
	}
	if n == 1 && buf[0] == 0xff {
		return nil, errors.New("NAT-keepalive 包")
	}
	return buf[:n], nil
}

func (s *ESPSocketUDP) Close() error { return s.conn.Close() }
