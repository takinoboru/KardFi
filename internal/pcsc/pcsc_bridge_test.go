//go:build (linux && !cgo) || android

package pcsc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBridgeBackendAndContinuation(t *testing.T) {
	const testToken = "secret-token-123"
	var closedCalled bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-KardFi-Token") != testToken {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		switch r.URL.Path {
		case "/readers":
			_, _ = w.Write([]byte(`{"readers":["USB: SCR Prime","OMAPI: SIM1"]}`))
		case "/open":
			_, _ = w.Write([]byte(`{"reader":"USB: SCR Prime"}`))
		case "/transmit":
			var req struct {
				APDU string `json:"apdu"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.APDU {
			case "00A40400023F00":
				// Simulate T=0 61xx (GET RESPONSE required for 2 bytes)
				_, _ = w.Write([]byte(`{"response":"6102"}`))
			case "00C0000002":
				_, _ = w.Write([]byte(`{"response":"AB129000"}`))
			default:
				_, _ = w.Write([]byte(`{"response":"9000"}`))
			}
		case "/close":
			closedCalled = true
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ConfigureBridge(srv.URL, testToken)
	defer ConfigureBridge("", "")

	readers, err := ListReaders()
	if err != nil {
		t.Fatalf("ListReaders failed: %v", err)
	}
	if len(readers) != 2 || readers[0] != "USB: SCR Prime" {
		t.Fatalf("unexpected readers: %+v", readers)
	}

	mgr, err := NewManager("")
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	if mgr.ReaderName() != "USB: SCR Prime" {
		t.Fatalf("unexpected ReaderName: %s", mgr.ReaderName())
	}

	batchResp, err := mgr.ExchangeBatchJSON(`{"commands":["00A40400023F00","00B0000004"]}`)
	if err != nil {
		t.Fatalf("ExchangeBatchJSON failed: %v", err)
	}
	if !strings.Contains(batchResp, `"AB129000"`) || !strings.Contains(batchResp, `"9000"`) {
		t.Fatalf("unexpected batchResp: %s", batchResp)
	}

	if err := mgr.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !closedCalled {
		t.Fatalf("expected /close to be called")
	}
}
