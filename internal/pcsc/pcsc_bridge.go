//go:build (linux && !cgo) || android

package pcsc

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

type bridgeSession struct {
	client *http.Client
	base   string
	token  string
	reader string
	closed bool
}

func resolveBridge() (string, string, error) {
	u, tok := getBridgeConfig()
	if u == "" {
		u = strings.TrimRight(strings.TrimSpace(os.Getenv("KARDFI_APDU_BRIDGE")), "/")
	}
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("KARDFI_BRIDGE_TOKEN"))
	}
	if u == "" {
		return "", "", fmt.Errorf("未配置 Android APDU 桥接地址（请启动 KardFi Android 服务或传入 --apdu-bridge）")
	}
	return u, tok, nil
}

func doBridgeJSON(client *http.Client, method, url, token string, reqBody, respBody any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("X-KardFi-Token", token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errObj) == nil && errObj.Error != "" {
			return fmt.Errorf("%s", errObj.Error)
		}
		return fmt.Errorf("bridge HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if respBody != nil {
		if err := json.Unmarshal(raw, respBody); err != nil {
			return fmt.Errorf("invalid bridge response: %w", err)
		}
	}
	return nil
}

// ListReaders returns available smart card readers from the local Android bridge.
func ListReaders() ([]string, error) {
	base, token, err := resolveBridge()
	if err != nil {
		return []string{}, nil
	}
	cli := &http.Client{Timeout: 8 * time.Second}
	var out struct {
		Readers []string `json:"readers"`
	}
	if err := doBridgeJSON(cli, http.MethodGet, base+"/readers", token, nil, &out); err != nil {
		return nil, err
	}
	if out.Readers == nil {
		return []string{}, nil
	}
	return out.Readers, nil
}

// Open connects to the requested smart card reader (or first available) via the Android bridge.
func Open(readerName string) (CardSession, error) {
	base, token, err := resolveBridge()
	if err != nil {
		return nil, err
	}
	cli := &http.Client{Timeout: 15 * time.Second}
	var out struct {
		Reader string `json:"reader"`
	}
	err = doBridgeJSON(cli, http.MethodPost, base+"/open", token, map[string]string{
		"reader": strings.TrimSpace(readerName),
	}, &out)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out.Reader) == "" {
		out.Reader = strings.TrimSpace(readerName)
	}
	return &bridgeSession{
		client: cli,
		base:   base,
		token:  token,
		reader: out.Reader,
	}, nil
}

func (s *bridgeSession) ReaderName() string {
	return s.reader
}

func (s *bridgeSession) TransmitRaw(apdu []byte) ([]byte, error) {
	if s.closed {
		return nil, fmt.Errorf("session closed")
	}
	if len(apdu) == 0 {
		return nil, fmt.Errorf("empty APDU")
	}
	var out struct {
		Response string `json:"response"`
	}
	err := doBridgeJSON(s.client, http.MethodPost, s.base+"/transmit", s.token, map[string]string{
		"apdu": strings.ToUpper(hex.EncodeToString(apdu)),
	}, &out)
	if err != nil {
		return nil, err
	}
	respBytes, err := hex.DecodeString(strings.TrimSpace(out.Response))
	if err != nil {
		return nil, fmt.Errorf("invalid APDU response hex from bridge: %w", err)
	}
	return respBytes, nil
}

func (s *bridgeSession) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	return doBridgeJSON(s.client, http.MethodPost, s.base+"/close", s.token, map[string]any{}, nil)
}
