package main

import (
	"testing"
	"time"
)

func TestIsAutoReconnectableError(t *testing.T) {
	retryable := []string{
		"VoWiFi stopped after repeated startup failures exhausted retries: IKE authentication timed out (stage=ike_auth, limit=90s)",
		"IMS OPTIONS heartbeat timed out after 12s",
		"IMS secure transport read ended: EOF",
		"network unreachable",
	}
	for _, msg := range retryable {
		if !isAutoReconnectableError(msg) {
			t.Errorf("expected retryable: %q", msg)
		}
	}

	permanent := []string{
		"",
		"VoWiFi stopped immediately after IKE authentication failure: AUTHENTICATION_FAILED",
		"EAP-AKA AT_MAC 校验失败",
		"SIM rejected AKA challenge: SIM status 6982",
		"active profile has no USIM application",
		"VoWiFi stopped after a non-retryable session failure: certificate rejected",
	}
	for _, msg := range permanent {
		if isAutoReconnectableError(msg) {
			t.Errorf("expected permanent (non-retryable): %q", msg)
		}
	}
}

func TestReconnectBackoff(t *testing.T) {
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{0, 10 * time.Second},
		{1, 10 * time.Second},
		{2, 20 * time.Second},
		{3, 30 * time.Second},
		{4, 60 * time.Second},
		{12, 60 * time.Second},
	}
	for _, tc := range cases {
		if got := reconnectBackoff(tc.attempt); got != tc.want {
			t.Errorf("reconnectBackoff(%d) = %s, want %s", tc.attempt, got, tc.want)
		}
	}
}
