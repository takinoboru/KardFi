package mcp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/takinoboru/KardFi/internal/diag"
	"github.com/takinoboru/KardFi/internal/lpac"
	"github.com/takinoboru/KardFi/internal/qr"
	"github.com/takinoboru/KardFi/internal/store"
	"github.com/takinoboru/KardFi/internal/stt"
	"github.com/takinoboru/KardFi/internal/ts43"
)

type fakeBackend struct {
	sms   []store.MergedSMS
	calls []store.CallRecord
}

func (f *fakeBackend) AppVersion() string { return "0.4.2-test" }
func (f *fakeBackend) GetStatusSummary() map[string]any {
	return map[string]any{"connected": true, "msisdn": "+639001234567", "carrier": "apple_smart_ph"}
}
func (f *fakeBackend) Connect(_ context.Context, reader, proxy, epdg string, waitReady bool, _ time.Duration) (map[string]any, error) {
	return map[string]any{"ok": true, "reader": reader, "wait_ready": waitReady}, nil
}
func (f *fakeBackend) Disconnect() error { return nil }
func (f *fakeBackend) Diagnose(_ context.Context, epdg, proxy string) diag.Result {
	return diag.Result{EPDGHost: epdg, UDPReachable: true, UDPExitIP: "1.2.3.4", HTTPExitIP: "1.2.3.4"}
}
func (f *fakeBackend) ListSMS(_, _, _, _ string, limit int) []store.MergedSMS {
	if limit > 0 && len(f.sms) > limit {
		return f.sms[len(f.sms)-limit:]
	}
	return f.sms
}
func (f *fakeBackend) WaitForSMS(_ context.Context, senderContains string, requireOTP bool, _ time.Duration) (*store.MergedSMS, string, error) {
	for i := len(f.sms) - 1; i >= 0; i-- {
		m := f.sms[i]
		if senderContains != "" && !strings.Contains(strings.ToLower(m.Peer), strings.ToLower(senderContains)) {
			continue
		}
		otp := ExtractOTP(m.Content)
		if requireOTP && otp == "" {
			continue
		}
		cp := m
		return &cp, otp, nil
	}
	return nil, "", errors.New("timed out waiting for SMS")
}
func (f *fakeBackend) SendSMS(recipient, text string) (map[string]any, error) {
	return map[string]any{"recipient": recipient, "text": text, "sent": true}, nil
}
func (f *fakeBackend) ListCalls(limit int) []store.CallRecord {
	return f.calls
}
func (f *fakeBackend) CallCommand(action, peer, digit string) (map[string]any, error) {
	return map[string]any{"action": action, "peer": peer, "digit": digit}, nil
}
func (f *fakeBackend) TranscribeCall(callID, rec string) (*store.CallRecord, *stt.Result, error) {
	return &store.CallRecord{ID: callID, RecordingFile: rec, Transcript: "Your code is five four one six five."},
		&stt.Result{Text: "Your code is five four one six five.", Engine: "local"}, nil
}
func (f *fakeBackend) USSDCommand(action, sessionID, text string) (map[string]any, error) {
	return map[string]any{"action": action, "session_id": "s1", "text": "BAL: P50.00", "session_active": true}, nil
}
func (f *fakeBackend) ListESIMProfiles(_ string, _ bool) ([]lpac.Profile, error) {
	return []lpac.Profile{{ICCID: "8900112233", State: "enabled", ServiceProviderName: "TestSIM"}}, nil
}
func (f *fakeBackend) SwitchESIM(_, _ string, _ bool) error { return nil }
func (f *fakeBackend) CheckEntitlement(_ context.Context, _, _, _ string) (*ts43.CheckResult, error) {
	return &ts43.CheckResult{EntitlementStatus: 1, HTTPStatus: 200}, nil
}
func (f *fakeBackend) DecodeQRFile(_ string) (qr.Result, error) {
	return qr.Result{Type: "sms", Recipient: "+447786209730", Body: "VERIFY-123"}, nil
}

func TestExtractOTPAndSpokenOTP(t *testing.T) {
	cases := map[string]string{
		"Telegram code: 37566":                        "37566",
		"Your verification code is 482427.":           "482427",
		"您的验证码为 908123，5分钟内有效":                        "908123",
		"【測試】您的驗證碼：654321":                            "654321",
		"認証コードは 778899 です。":                           "778899",
		"Hello world no otp here":                     "",
	}
	for input, want := range cases {
		if got := ExtractOTP(input); got != want {
			t.Fatalf("ExtractOTP(%q) = %q, want %q", input, got, want)
		}
	}
	if got := ExtractSpokenOTP("Your verification code is five four one six five."); got != "54165" {
		t.Fatalf("ExtractSpokenOTP spoken words = %q, want 54165", got)
	}
}

func TestStreamableHTTPAndStdioProxy(t *testing.T) {
	fb := &fakeBackend{
		sms: []store.MergedSMS{
			{ID: "m1", Direction: "inbound", Peer: "Telegram", Content: "Telegram code: 37566", At: time.Now().Format(time.RFC3339)},
		},
		calls: []store.CallRecord{
			{ID: "c1", Direction: "incoming", Peer: "+14155550100", Outcome: "answered", Transcript: "Your code is five four one six five"},
		},
	}
	srv := NewServer(fb)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// 1. GET /mcp -> 405 Method Not Allowed
	resp, err := http.Get(ts.URL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", resp.StatusCode)
	}

	// 2. Cross-origin POST -> 403 Forbidden
	reqBadOrigin, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	reqBadOrigin.Header.Set("Origin", "https://evil.example.com")
	resp, err = http.DefaultClient.Do(reqBadOrigin)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil origin status = %d, want 403", resp.StatusCode)
	}

	// 3. Notification -> 202 Accepted
	resp, err = http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("notification status = %d, want 202", resp.StatusCode)
	}

	// 4. End-to-end Stdio proxy against Streamable HTTP server
	stdioInput := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"kardfi_wait_for_otp","arguments":{"sender_contains":"telegram","timeout_sec":5}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"kardfi_transcribe_call","arguments":{"call_id":"c1"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"kardfi://sms/recent"}}`,
	}, "\n") + "\n"

	var outBuf bytes.Buffer
	if err := ServeStdioProxy(context.Background(), ts.URL, "0.4.2-test", strings.NewReader(stdioInput), &outBuf); err != nil {
		t.Fatalf("ServeStdioProxy error: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 JSON-RPC responses (notification omitted), got %d:\n%s", len(lines), outBuf.String())
	}
	if !strings.Contains(lines[1], `"kardfi_wait_for_otp"`) || !strings.Contains(lines[1], `"kardfi_send_ussd"`) {
		t.Fatalf("tools/list missing expected tools: %s", lines[1])
	}
	if !strings.Contains(lines[2], `37566`) {
		t.Fatalf("kardfi_wait_for_otp did not return expected OTP 37566: %s", lines[2])
	}
	if !strings.Contains(lines[3], `54165`) {
		t.Fatalf("kardfi_transcribe_call did not extract spoken OTP 54165: %s", lines[3])
	}
	if !strings.Contains(lines[4], `kardfi://sms/recent`) || !strings.Contains(lines[4], `37566`) {
		t.Fatalf("resources/read sms/recent mismatch: %s", lines[4])
	}
}
