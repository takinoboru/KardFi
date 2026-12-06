//go:build windows

package driver

import "errors"

// TUNDevice is unused in KardFi userspace netstack mode on Windows.
type TUNDevice struct {
	Name string
}

func NewTUNDevice(name string) (*TUNDevice, error) {
	return nil, errors.New("kernel TUN device is not supported on Windows; use netstack dataplane")
}

func (t *TUNDevice) Read(p []byte) (int, error)  { return 0, errors.New("unsupported") }
func (t *TUNDevice) Write(p []byte) (int, error) { return 0, errors.New("unsupported") }
func (t *TUNDevice) Close() error                { return nil }
func (t *TUNDevice) DeviceName() string          { return t.Name }
