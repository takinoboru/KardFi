package pcsc

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

var (
	bridgeMu    sync.RWMutex
	bridgeURL   string
	bridgeToken string
)

// ConfigureBridge sets the local HTTP APDU bridge URL and auth token used by the Android backend.
func ConfigureBridge(url, token string) {
	bridgeMu.Lock()
	bridgeURL = strings.TrimRight(strings.TrimSpace(url), "/")
	bridgeToken = strings.TrimSpace(token)
	bridgeMu.Unlock()
}

func getBridgeConfig() (string, string) {
	bridgeMu.RLock()
	defer bridgeMu.RUnlock()
	return bridgeURL, bridgeToken
}

// CardSession represents an open PC/SC connection to a smart card reader.
type CardSession interface {
	ReaderName() string
	TransmitRaw(apdu []byte) ([]byte, error)
	Close() error
}

// Manager serializes APDU batches over a CardSession and handles ISO 7816-4
// 6Cxx (wrong Le) and 61xx/9Fxx (GET RESPONSE) continuations.
type Manager struct {
	mu      sync.Mutex
	session CardSession
}

// NewManager opens a CardSession on the requested reader (or the first available
// reader if readerName is empty).
func NewManager(readerName string) (*Manager, error) {
	sess, err := Open(readerName)
	if err != nil {
		return nil, err
	}
	return &Manager{session: sess}, nil
}

func (m *Manager) ReaderName() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil {
		return ""
	}
	return m.session.ReaderName()
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil {
		return nil
	}
	err := m.session.Close()
	m.session = nil
	return err
}

// ExchangeOne sends one hex-encoded C-APDU and returns the full uppercase hex
// R-APDU (data + final SW1SW2), resolving 6Cxx and 61xx/9Fxx automatically.
func (m *Manager) ExchangeOne(cmdHex string) (string, error) {
	apdu, err := hex.DecodeString(strings.TrimSpace(cmdHex))
	if err != nil {
		return "", fmt.Errorf("invalid APDU hex: %w", err)
	}
	if len(apdu) < 4 {
		return "", fmt.Errorf("APDU too short (%d bytes)", len(apdu))
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.session == nil {
		return "", fmt.Errorf("PC/SC reader session is closed")
	}

	cla := apdu[0]
	resp, err := m.session.TransmitRaw(apdu)
	if err != nil {
		return "", err
	}
	if len(resp) < 2 {
		return "", fmt.Errorf("short R-APDU (%d bytes)", len(resp))
	}
	sw1, sw2 := resp[len(resp)-2], resp[len(resp)-1]

	// Handle 6Cxx: resend with corrected Le
	if sw1 == 0x6C {
		var apdu2 []byte
		if len(apdu) == 4 {
			apdu2 = append(append([]byte{}, apdu...), sw2)
		} else {
			apdu2 = append([]byte{}, apdu...)
			apdu2[len(apdu2)-1] = sw2
		}
		resp, err = m.session.TransmitRaw(apdu2)
		if err != nil {
			return "", err
		}
		if len(resp) < 2 {
			return "", fmt.Errorf("short R-APDU after 6Cxx (%d bytes)", len(resp))
		}
		sw1, sw2 = resp[len(resp)-2], resp[len(resp)-1]
	}

	// Handle 61xx / 9Fxx: GET RESPONSE loop
	data := append([]byte{}, resp[:len(resp)-2]...)
	for sw1 == 0x61 || sw1 == 0x9F {
		getResp := []byte{cla & 0xFC, 0xC0, 0x00, 0x00, sw2}
		r2, err := m.session.TransmitRaw(getResp)
		if err != nil {
			return "", err
		}
		if len(r2) < 2 {
			return "", fmt.Errorf("short GET RESPONSE (%d bytes)", len(r2))
		}
		data = append(data, r2[:len(r2)-2]...)
		sw1, sw2 = r2[len(r2)-2], r2[len(r2)-1]
	}

	data = append(data, sw1, sw2)
	return strings.ToUpper(hex.EncodeToString(data)), nil
}

// ExchangeBatchJSON implements the mobilecore.Host ExchangeAPDUs contract.
func (m *Manager) ExchangeBatchJSON(requestJSON string) (string, error) {
	var req struct {
		Commands []string `json:"commands"`
	}
	if err := json.Unmarshal([]byte(requestJSON), &req); err != nil {
		return "", fmt.Errorf("invalid APDU batch JSON: %w", err)
	}
	responses := make([]string, 0, len(req.Commands))
	for _, cmd := range req.Commands {
		r, err := m.ExchangeOne(cmd)
		if err != nil {
			return "", err
		}
		responses = append(responses, r)
	}
	out, err := json.Marshal(map[string]any{"responses": responses})
	if err != nil {
		return "", err
	}
	return string(out), nil
}
