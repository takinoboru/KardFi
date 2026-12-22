package main

import (
	"strings"
	"time"
)

func isAutoReconnectableError(errStr string) bool {
	msg := strings.ToLower(strings.TrimSpace(errStr))
	if msg == "" {
		return false
	}
	nonRetryable := []string{
		"authentication_failed",
		"at_mac",
		"at_checkcode",
		"aka' mac",
		"sim rejected aka",
		"sim status 69",
		"sim status 98",
		"sim status 6a",
		"invalid aka key",
		"incomplete sim identity",
		"no usim",
		"eap failure",
		"certificate rejected",
		"non-retryable",
	}
	for _, marker := range nonRetryable {
		if strings.Contains(msg, marker) {
			return false
		}
	}
	return true
}

func reconnectBackoff(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return 10 * time.Second
	case attempt == 2:
		return 20 * time.Second
	case attempt == 3:
		return 30 * time.Second
	default:
		return 60 * time.Second
	}
}
