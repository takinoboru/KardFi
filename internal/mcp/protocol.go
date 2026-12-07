package mcp

import (
	"encoding/json"
	"regexp"
	"strings"
)

const (
	ProtocolVersion = "2025-03-26"
	ServerName      = "kardfi"
)

// JSON-RPC 2.0 wire types.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

// MCP schema types.
type Tool struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	InputSchema map[string]any   `json:"inputSchema"`
	Annotations *ToolAnnotations `json:"annotations,omitempty"`
}

type ToolAnnotations struct {
	ReadOnlyHint    bool `json:"readOnlyHint,omitempty"`
	DestructiveHint bool `json:"destructiveHint,omitempty"`
	IdempotentHint  bool `json:"idempotentHint,omitempty"`
	OpenWorldHint   bool `json:"openWorldHint,omitempty"`
}

type Resource struct {
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

type ContentItem struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type CallToolResult struct {
	Content []ContentItem `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type ResourceContent struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text"`
}

func objSchema(props map[string]any, required ...string) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	s := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func strProp(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intProp(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func boolProp(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

// ToolCatalog returns all KardFi MCP tools.
func ToolCatalog() []Tool {
	ro := &ToolAnnotations{ReadOnlyHint: true}
	act := &ToolAnnotations{OpenWorldHint: true}
	return []Tool{
		{
			Name:        "kardfi_get_status",
			Description: "Get current KardFi VoWiFi status (phase, carrier, phone number/MSISDN, active SIM ICCID/IMSI/PLMN/SMSC, connected USB PC/SC readers, live voice call state, STT readiness, and lpac availability).",
			InputSchema: objSchema(nil),
			Annotations: ro,
		},
		{
			Name:        "kardfi_connect",
			Description: "Connect KardFi to VoWiFi using the USB PC/SC smart card reader (optionally specifying reader name, SOCKS5 proxy, or custom ePDG host). Set wait_ready=true to wait up to timeout_sec for IMS registration.",
			InputSchema: objSchema(map[string]any{
				"reader":      strProp("Optional PC/SC reader name (leave empty to auto-select the first detected reader)."),
				"proxy":       strProp("Optional SOCKS5 proxy host:port override (e.g. 127.0.0.1:7897)."),
				"epdg":        strProp("Optional custom ePDG hostname override."),
				"wait_ready":  boolProp("If true, wait until VoWiFi IMS registration is ready (or fails/times out). Default false."),
				"timeout_sec": intProp("Max seconds to wait when wait_ready=true (default 35, max 120)."),
			}),
			Annotations: act,
		},
		{
			Name:        "kardfi_disconnect",
			Description: "Disconnect the active VoWiFi session and release the USB PC/SC card reader.",
			InputSchema: objSchema(nil),
			Annotations: &ToolAnnotations{IdempotentHint: true},
		},
		{
			Name:        "kardfi_diagnose_network",
			Description: "Run VoWiFi pre-flight network diagnostics: checks HTTP exit IP/country/ISP, STUN UDP exit IP (verifying UDP 500/4500 tunnel path), system DNS vs DoH real ePDG IP, and Fake-IP detection.",
			InputSchema: objSchema(map[string]any{
				"epdg":  strProp("Optional ePDG hostname to test DNS resolution against (defaults to active SIM's ePDG)."),
				"proxy": strProp("Optional SOCKS5 proxy host:port to test."),
			}),
			Annotations: ro,
		},
		{
			Name:        "kardfi_list_sms",
			Description: "List SMS messages stored in KardFi (merged multipart SMS), with automatic OTP code extraction. Supports filtering by card ICCID, sender/peer, search query, direction, and limit.",
			InputSchema: objSchema(map[string]any{
				"iccid":     strProp("Optional SIM card ICCID filter (defaults to all cards; pass 'active' for the currently connected SIM)."),
				"peer":      strProp("Optional substring filter on sender/recipient number or name."),
				"query":     strProp("Optional case-insensitive substring filter on SMS content or peer."),
				"direction": strProp("Optional direction filter: 'inbound', 'outbound', or '' for both."),
				"limit":     intProp("Maximum number of most recent messages to return (default 20, max 200)."),
			}),
			Annotations: ro,
		},
		{
			Name:        "kardfi_wait_for_otp",
			Description: "Wait for a new incoming SMS (or one containing a verification OTP code) to arrive on KardFi without polling. Returns immediately when a matching SMS arrives, along with the extracted OTP code.",
			InputSchema: objSchema(map[string]any{
				"timeout_sec":     intProp("Maximum seconds to wait for a new inbound SMS (default 60, max 300)."),
				"sender_contains": strProp("Optional case-insensitive substring that the sender must match (e.g. 'Google', 'Telegram', 'Bank')."),
				"require_otp":     boolProp("If true (default), only return when an OTP code is extracted from the SMS. Set false to return on any new inbound SMS."),
				"lookback_sec":    intProp("Also check recent inbound SMS received within the last N seconds before waiting (default 15, max 300). Set 0 to only match future SMS."),
			}),
			Annotations: ro,
		},
		{
			Name:        "kardfi_send_sms",
			Description: "Send an outbound SMS message over the active VoWiFi IMS connection (e.g. to a phone number or carrier shortcode like 85075).",
			InputSchema: objSchema(map[string]any{
				"recipient": strProp("Recipient phone number in E.164 format (e.g. +44...) or carrier shortcode (e.g. 85075)."),
				"text":      strProp("SMS message body to send."),
			}, "recipient", "text"),
			Annotations: act,
		},
		{
			Name:        "kardfi_list_calls",
			Description: "List VoWiFi voice call history records, including direction, outcome, duration, local WAV recording filename, Speech-to-Text transcript, and extracted spoken OTP if present.",
			InputSchema: objSchema(map[string]any{
				"limit": intProp("Maximum number of most recent calls to return (default 20, max 100)."),
			}),
			Annotations: ro,
		},
		{
			Name:        "kardfi_dial_call",
			Description: "Place an outbound VoWiFi voice call to a phone number or carrier shortcode (e.g. *888 or +63...). Audio is automatically recorded to a local WAV file.",
			InputSchema: objSchema(map[string]any{
				"peer": strProp("Destination phone number or shortcode to dial."),
			}, "peer"),
			Annotations: act,
		},
		{
			Name:        "kardfi_answer_call",
			Description: "Answer an incoming VoWiFi call (e.g. a bank or Telegram voice OTP call). Audio is automatically recorded to WAV and transcribed via STT when the call ends.",
			InputSchema: objSchema(nil),
			Annotations: act,
		},
		{
			Name:        "kardfi_reject_call",
			Description: "Decline/reject a ringing incoming VoWiFi call.",
			InputSchema: objSchema(nil),
			Annotations: act,
		},
		{
			Name:        "kardfi_hangup_call",
			Description: "Hang up the currently active or ringing VoWiFi call.",
			InputSchema: objSchema(nil),
			Annotations: act,
		},
		{
			Name:        "kardfi_send_dtmf",
			Description: "Send a DTMF keypad digit (0-9, *, #) during an active VoWiFi call to navigate IVR menus.",
			InputSchema: objSchema(map[string]any{
				"digit": strProp("Single DTMF key to send: '0'-'9', '*', or '#'."),
			}, "digit"),
			Annotations: act,
		},
		{
			Name:        "kardfi_transcribe_call",
			Description: "Run Speech-to-Text (local whisper.cpp or OpenAI-compatible API) on a recorded call WAV file and return the transcript plus any extracted spoken OTP code.",
			InputSchema: objSchema(map[string]any{
				"call_id":        strProp("Call record ID from kardfi_list_calls (optional if recording_file is given; if both omitted, transcribes the latest recorded call)."),
				"recording_file": strProp("WAV recording filename (e.g. call_....wav) from kardfi_list_calls."),
			}),
			Annotations: act,
		},
		{
			Name:        "kardfi_send_ussd",
			Description: "Send a 3GPP TS 24.390 USSD-over-IMS (USSI) command (e.g. '*123#' on Smart PH for balance & promos). Returns the carrier's menu text, session_id, and whether the interactive session awaits a reply.",
			InputSchema: objSchema(map[string]any{
				"command": strProp("USSD code to send, e.g. '*123#' or '*100#'."),
			}, "command"),
			Annotations: act,
		},
		{
			Name:        "kardfi_reply_ussd",
			Description: "Reply to an active interactive USSD menu session (e.g. selecting menu option '1' or '5').",
			InputSchema: objSchema(map[string]any{
				"session_id": strProp("Session ID returned by kardfi_send_ussd (optional; defaults to current active session)."),
				"input":      strProp("Menu option or text reply to send."),
			}, "input"),
			Annotations: act,
		},
		{
			Name:        "kardfi_cancel_ussd",
			Description: "End/cancel an active interactive USSD session.",
			InputSchema: objSchema(map[string]any{
				"session_id": strProp("Optional session ID to cancel."),
			}),
			Annotations: &ToolAnnotations{IdempotentHint: true},
		},
		{
			Name:        "kardfi_list_esim_profiles",
			Description: "List eSIM profiles stored on a removable eUICC card via lpac. Note: reading profiles temporarily releases an active VoWiFi session on the reader.",
			InputSchema: objSchema(map[string]any{
				"reader":  strProp("Optional PC/SC reader name."),
				"release": boolProp("If true (default), disconnect active VoWiFi first so lpac can access the card reader cleanly."),
			}),
			Annotations: ro,
		},
		{
			Name:        "kardfi_switch_esim",
			Description: "Enable/switch to a specific eSIM profile on a removable eUICC card by ICCID via lpac, optionally reconnecting VoWiFi automatically.",
			InputSchema: objSchema(map[string]any{
				"iccid":     strProp("Target eSIM profile ICCID to enable."),
				"reader":    strProp("Optional PC/SC reader name."),
				"reconnect": boolProp("If true (default), automatically reconnect VoWiFi after switching profiles."),
			}, "iccid"),
			Annotations: act,
		},
		{
			Name:        "kardfi_check_entitlement",
			Description: "Run GSMA TS.43 EAP-AKA VoWiFi entitlement & E911 emergency address status check using the USB SIM card (for carriers such as US T-Mobile, Tello, Ultra Mobile, AT&T).",
			InputSchema: objSchema(map[string]any{
				"entitlement_url": strProp("Optional custom TS.43 entitlement HTTPS URL (leave empty to auto-match from carrier profile)."),
				"proxy":           strProp("Optional SOCKS5 proxy host:port."),
				"reader":          strProp("Optional PC/SC reader name."),
			}),
			Annotations: ro,
		},
		{
			Name:        "kardfi_decode_qr",
			Description: "Decode a QR code image (PNG/JPEG/GIF/WebP) from a local file path and automatically parse SMSTO:/sms: (recipient + verification message), LPA:1$... (eSIM activation code), or tel: payloads.",
			InputSchema: objSchema(map[string]any{
				"image_path": strProp("Absolute path to a local QR code image file (PNG, JPEG, GIF, or WebP)."),
			}, "image_path"),
			Annotations: ro,
		},
	}
}

// ResourceCatalog returns the read-only MCP resources exposed by KardFi.
func ResourceCatalog() []Resource {
	return []Resource{
		{
			URI:         "kardfi://status",
			Name:        "KardFi Live Status",
			Description: "Current VoWiFi registration status, active SIM card, USB readers, and live voice call state.",
			MimeType:    "application/json",
		},
		{
			URI:         "kardfi://sms/recent",
			Name:        "Recent SMS Messages",
			Description: "Most recent 50 SMS messages across cards with automatically extracted OTP codes.",
			MimeType:    "application/json",
		},
		{
			URI:         "kardfi://calls/recent",
			Name:        "Recent Voice Calls",
			Description: "Most recent 30 VoWiFi call records with recording filenames and STT transcripts.",
			MimeType:    "application/json",
		},
	}
}

var (
	reQuotedOTP   = regexp.MustCompile(`(?i)(?:OTP|code|passcode|pin|验证码|驗證碼|認証コード|確認コード)[^'":\n]{0,30}['"` + "`" + `]([A-Za-z0-9]{4,8})['"` + "`" + `]`)
	reLabeledOTP  = regexp.MustCompile(`(?i)(?:OTP|code|passcode|verification|验证码|校验码|驗證碼|認證碼|認証コード|確認コード|ワンタイム)[\s:：为是为は]{1,6}(\d{4,8})\b`)
	reOTPContext  = regexp.MustCompile(`(?i)code|otp|verify|login|sign in|验证|登录|驗證|登入|認証|確認`)
	reDigits      = regexp.MustCompile(`\b(\d{4,8})\b`)
	reSpokenWords = regexp.MustCompile(`(?i)\b(zero|oh|one|two|three|four|five|six|seven|eight|nine)\b`)
	reSpacedDigit = regexp.MustCompile(`(?:\d[\s,.-]*){4,8}`)
	reNonDigit    = regexp.MustCompile(`\D+`)
)

// ExtractOTP extracts a 4-8 digit/alphanumeric OTP code from an SMS body.
func ExtractOTP(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	if m := reQuotedOTP.FindStringSubmatch(text); len(m) > 1 {
		return m[1]
	}
	if m := reLabeledOTP.FindStringSubmatch(text); len(m) > 1 {
		return m[1]
	}
	if reOTPContext.MatchString(text) {
		if m := reDigits.FindStringSubmatch(text); len(m) > 1 {
			return m[1]
		}
	}
	return ""
}

// ExtractSpokenOTP extracts a spoken verification code from a call transcript (including English number words).
func ExtractSpokenOTP(text string) string {
	if direct := ExtractOTP(text); direct != "" {
		return direct
	}
	if strings.TrimSpace(text) == "" {
		return ""
	}
	wordMap := map[string]string{
		"zero": "0", "oh": "0", "one": "1", "two": "2", "three": "3",
		"four": "4", "five": "5", "six": "6", "seven": "7", "eight": "8", "nine": "9",
	}
	normalized := reSpokenWords.ReplaceAllStringFunc(strings.ToLower(text), func(w string) string {
		if d, ok := wordMap[w]; ok {
			return d
		}
		return w
	})
	if m := reSpacedDigit.FindString(normalized); m != "" {
		digits := reNonDigit.ReplaceAllString(m, "")
		if len(digits) >= 4 && len(digits) <= 8 {
			return digits
		}
	}
	return ""
}
