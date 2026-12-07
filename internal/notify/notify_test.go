package notify

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestExtractOTP(t *testing.T) {
	cases := []struct {
		text string
		want string
	}{
		{"G-482916 is your Google verification code.", "482916"},
		{"Your Sendwave login code is 769880. Do not share.", "769880"},
		{"【某服务】您的验证码为 391042，5分钟内有效。", "391042"},
		{"7384 is your One-Time PIN. Enter this PIN to continue.", "7384"},
		{"Your code is 123-456 for login.", "123456"},
		{"Copyright 2026 Company Inc. No code here.", ""},
	}
	for _, tc := range cases {
		if got := ExtractOTP(tc.text); got != tc.want {
			t.Errorf("ExtractOTP(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}

func TestParseBarkEndpoint(t *testing.T) {
	cases := []struct {
		raw     string
		wantURL string
		wantKey string
		wantErr bool
	}{
		{"https://api.day.app/MyKey123", "https://api.day.app/push", "MyKey123", false},
		{"https://api.day.app/MyKey123/", "https://api.day.app/push", "MyKey123", false},
		{"https://bark.example.com/sub/Key999", "https://bark.example.com/sub/push", "Key999", false},
		{"MyRawKeyOnly", "https://api.day.app/push", "MyRawKeyOnly", false},
		{"https://api.day.app/push?device_key=QueryKey7", "https://api.day.app/push", "QueryKey7", false},
		{"https://api.day.app/", "", "", true},
	}
	for _, tc := range cases {
		u, k, err := ParseBarkEndpoint(tc.raw)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseBarkEndpoint(%q) err=%v wantErr=%v", tc.raw, err, tc.wantErr)
		}
		if err == nil && (u != tc.wantURL || k != tc.wantKey) {
			t.Errorf("ParseBarkEndpoint(%q) = (%q, %q), want (%q, %q)", tc.raw, u, k, tc.wantURL, tc.wantKey)
		}
	}
}

func TestSendBarkPayload(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/push" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"message":"success"}`))
	}))
	defer srv.Close()

	d := NewDispatcher(func() Config { return Config{} }, nil)
	err := d.SendBark(context.Background(), srv.URL+"/TestDeviceKey", Message{
		Sender:    "Google",
		CardLabel: "VOXI (+447341897379)",
		Content:   "G-884210 is your Google verification code.",
		OTP:       "884210",
	})
	if err != nil {
		t.Fatalf("SendBark failed: %v", err)
	}
	if got["device_key"] != "TestDeviceKey" {
		t.Errorf("device_key=%v", got["device_key"])
	}
	if got["copy"] != "884210" || got["autoCopy"] != "1" || got["level"] != "timeSensitive" {
		t.Errorf("unexpected bark payload: %+v", got)
	}
}

func TestFormatAutoFillEmail(t *testing.T) {
	raw := string(FormatAutoFillEmail("sender@icloud.com", "me@icloud.com", Message{
		Sender:    "Apple",
		CardLabel: "DITO",
		Content:   "Your code is 654321",
		OTP:       "654321",
		At:        "2026-12-08 03:45:00",
	}))
	if !strings.Contains(raw, "Your verification code is 654321.") {
		t.Fatalf("missing Apple Mail AutoFill line: %s", raw)
	}
	if !strings.Contains(raw, "Verification Code: 654321") {
		t.Fatalf("missing OTP in subject: %s", raw)
	}
}

func TestConcatSMSCoalescing(t *testing.T) {
	var mu sync.Mutex
	var received []map[string]any
	done := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		received = append(received, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"message":"success"}`))
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer srv.Close()

	d := NewDispatcher(func() Config {
		return Config{
			DesktopEnabled: false,
			AutoCopyOTP:    false,
			BarkURL:        srv.URL + "/KeyConcat",
		}
	}, nil)

	// Send part 2 first, then part 1 -> should coalesce into ONE push with merged content & OTP!
	d.EnqueueRawSMS("89001", "TestCard", "Bank", "verification code is 902104.", "2026-12-08T03:00:00Z", 42, 2, 2)
	d.EnqueueRawSMS("89001", "TestCard", "Bank", "[MyBank] Your ", "2026-12-08T03:00:00Z", 42, 1, 2)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for coalesced notification")
	}
	time.Sleep(50 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("expected 1 coalesced push, got %d", len(received))
	}
	if received[0]["body"] != "[MyBank] Your verification code is 902104." {
		t.Errorf("unexpected merged body: %v", received[0]["body"])
	}
	if received[0]["copy"] != "902104" {
		t.Errorf("expected extracted OTP 902104, got %v", received[0]["copy"])
	}
}
