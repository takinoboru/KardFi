package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/takinoboru/KardFi/internal/diag"
	"github.com/takinoboru/KardFi/internal/lpac"
	"github.com/takinoboru/KardFi/internal/qr"
	"github.com/takinoboru/KardFi/internal/store"
	"github.com/takinoboru/KardFi/internal/stt"
	"github.com/takinoboru/KardFi/internal/ts43"
)

// Backend defines the KardFi runtime operations exposed over MCP.
type Backend interface {
	AppVersion() string
	GetStatusSummary() map[string]any
	Connect(ctx context.Context, reader, proxy, epdg string, waitReady bool, timeout time.Duration) (map[string]any, error)
	Disconnect() error
	Diagnose(ctx context.Context, epdg, proxy string) diag.Result

	ListSMS(iccid, peer, query, direction string, limit int) []store.MergedSMS
	WaitForSMS(ctx context.Context, senderContains string, requireOTP bool, lookback time.Duration) (*store.MergedSMS, string, error)
	SendSMS(recipient, text string) (map[string]any, error)

	ListCalls(limit int) []store.CallRecord
	CallCommand(action, peer, digit string) (map[string]any, error)
	TranscribeCall(callID, recordingFile string) (*store.CallRecord, *stt.Result, error)

	USSDCommand(action, sessionID, text string) (map[string]any, error)

	ListESIMProfiles(reader string, release bool) ([]lpac.Profile, error)
	SwitchESIM(reader, iccid string, reconnect bool) error
	CheckEntitlement(ctx context.Context, entitlementURL, proxy, reader string) (*ts43.CheckResult, error)
	DecodeQRFile(imagePath string) (qr.Result, error)
}

// Server serves Model Context Protocol (JSON-RPC 2.0) over Streamable HTTP and direct invocation.
type Server struct {
	backend Backend
}

func NewServer(b Backend) *Server {
	return &Server{backend: b}
}

func okResp(id json.RawMessage, result any) *Response {
	return &Response{JSONRPC: "2.0", ID: id, Result: result}
}

func errResp(id json.RawMessage, code int, msg string) *Response {
	return &Response{JSONRPC: "2.0", ID: id, Error: &RPCError{Code: code, Message: msg}}
}

func toolJSON(v any) CallToolResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return toolErr(err.Error())
	}
	return CallToolResult{
		Content: []ContentItem{{Type: "text", Text: string(b)}},
	}
}

func toolErr(msg string) CallToolResult {
	return CallToolResult{
		Content: []ContentItem{{Type: "text", Text: msg}},
		IsError: true,
	}
}

func isNotification(req Request) bool {
	return len(bytes.TrimSpace(req.ID)) == 0 || string(bytes.TrimSpace(req.ID)) == "null"
}

// HandleRequest processes a single JSON-RPC 2.0 MCP request.
// Returns nil for notifications (requests without an ID).
func (s *Server) HandleRequest(ctx context.Context, req Request) *Response {
	if isNotification(req) {
		// Handle notifications silently per JSON-RPC 2.0 & MCP spec
		return nil
	}
	switch req.Method {
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		ver := ProtocolVersion
		if params.ProtocolVersion == "2024-11-05" || params.ProtocolVersion == "2025-03-26" || params.ProtocolVersion == "2025-06-18" {
			ver = params.ProtocolVersion
		}
		return okResp(req.ID, map[string]any{
			"protocolVersion": ver,
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{"subscribe": false, "listChanged": false},
			},
			"serverInfo": map[string]any{
				"name":    ServerName,
				"version": s.backend.AppVersion(),
			},
			"instructions": "KardFi controls a local USB PC/SC SIM/eSIM VoWiFi client. Use kardfi_get_status first to inspect connection and SIM state, kardfi_wait_for_otp to receive verification SMS codes without polling, kardfi_send_sms / kardfi_send_ussd for carrier actions, and kardfi_answer_call + kardfi_transcribe_call for voice OTPs.",
		})
	case "ping":
		return okResp(req.ID, map[string]any{})
	case "tools/list":
		return okResp(req.ID, map[string]any{"tools": ToolCatalog()})
	case "tools/call":
		return s.handleToolCall(ctx, req)
	case "resources/list":
		return okResp(req.ID, map[string]any{"resources": ResourceCatalog()})
	case "resources/read":
		return s.handleResourceRead(req)
	default:
		return errResp(req.ID, -32601, fmt.Sprintf("method not found: %s", req.Method))
	}
}

func (s *Server) handleResourceRead(req Request) *Response {
	var params struct {
		URI string `json:"uri"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.URI) == "" {
		return errResp(req.ID, -32602, "invalid params: uri required")
	}
	var payload any
	switch params.URI {
	case "kardfi://status":
		payload = s.backend.GetStatusSummary()
	case "kardfi://sms/recent":
		payload = enrichSMSList(s.backend.ListSMS("", "", "", "", 50))
	case "kardfi://calls/recent":
		payload = enrichCallList(s.backend.ListCalls(30))
	default:
		return errResp(req.ID, -32002, fmt.Sprintf("resource not found: %s", params.URI))
	}
	b, _ := json.MarshalIndent(payload, "", "  ")
	return okResp(req.ID, map[string]any{
		"contents": []ResourceContent{
			{URI: params.URI, MimeType: "application/json", Text: string(b)},
		},
	})
}

type smsItem struct {
	store.MergedSMS
	OTP string `json:"otp,omitempty"`
}

func enrichSMSList(in []store.MergedSMS) []smsItem {
	out := make([]smsItem, 0, len(in))
	for _, m := range in {
		item := smsItem{MergedSMS: m}
		if m.Direction != "outbound" {
			item.OTP = ExtractOTP(m.Content)
		}
		out = append(out, item)
	}
	return out
}

type callItem struct {
	store.CallRecord
	SpokenOTP string `json:"spoken_otp,omitempty"`
}

func enrichCallList(in []store.CallRecord) []callItem {
	out := make([]callItem, 0, len(in))
	for _, c := range in {
		item := callItem{CallRecord: c}
		if c.Transcript != "" {
			item.SpokenOTP = ExtractSpokenOTP(c.Transcript)
		}
		out = append(out, item)
	}
	return out
}

func (s *Server) handleToolCall(ctx context.Context, req Request) *Response {
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &params); err != nil || strings.TrimSpace(params.Name) == "" {
		return errResp(req.ID, -32602, "invalid params: name required")
	}
	argsRaw := params.Arguments
	if len(bytes.TrimSpace(argsRaw)) == 0 {
		argsRaw = json.RawMessage(`{}`)
	}

	switch params.Name {
	case "kardfi_get_status":
		return okResp(req.ID, toolJSON(s.backend.GetStatusSummary()))

	case "kardfi_connect":
		var a struct {
			Reader     string `json:"reader"`
			Proxy      string `json:"proxy"`
			EPDG       string `json:"epdg"`
			WaitReady  bool   `json:"wait_ready"`
			TimeoutSec int    `json:"timeout_sec"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		if a.TimeoutSec <= 0 {
			a.TimeoutSec = 35
		}
		if a.TimeoutSec > 120 {
			a.TimeoutSec = 120
		}
		res, err := s.backend.Connect(ctx, a.Reader, a.Proxy, a.EPDG, a.WaitReady, time.Duration(a.TimeoutSec)*time.Second)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(res))

	case "kardfi_disconnect":
		if err := s.backend.Disconnect(); err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "message": "VoWiFi disconnected and card reader released"}))

	case "kardfi_diagnose_network":
		var a struct {
			EPDG  string `json:"epdg"`
			Proxy string `json:"proxy"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		dCtx, cancel := context.WithTimeout(ctx, 14*time.Second)
		defer cancel()
		return okResp(req.ID, toolJSON(s.backend.Diagnose(dCtx, a.EPDG, a.Proxy)))

	case "kardfi_list_sms":
		var a struct {
			ICCID     string `json:"iccid"`
			Peer      string `json:"peer"`
			Query     string `json:"query"`
			Direction string `json:"direction"`
			Limit     int    `json:"limit"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		if a.Limit <= 0 {
			a.Limit = 20
		}
		if a.Limit > 200 {
			a.Limit = 200
		}
		msgs := enrichSMSList(s.backend.ListSMS(a.ICCID, a.Peer, a.Query, a.Direction, a.Limit))
		return okResp(req.ID, toolJSON(map[string]any{
			"count":    len(msgs),
			"messages": msgs,
		}))

	case "kardfi_wait_for_otp":
		var a struct {
			TimeoutSec     int    `json:"timeout_sec"`
			SenderContains string `json:"sender_contains"`
			RequireOTP     *bool  `json:"require_otp"`
			LookbackSec    *int   `json:"lookback_sec"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		if a.TimeoutSec <= 0 {
			a.TimeoutSec = 60
		}
		if a.TimeoutSec > 300 {
			a.TimeoutSec = 300
		}
		requireOTP := true
		if a.RequireOTP != nil {
			requireOTP = *a.RequireOTP
		}
		lookbackSec := 15
		if a.LookbackSec != nil {
			lookbackSec = *a.LookbackSec
		}
		if lookbackSec < 0 {
			lookbackSec = 0
		}
		if lookbackSec > 300 {
			lookbackSec = 300
		}
		wCtx, cancel := context.WithTimeout(ctx, time.Duration(a.TimeoutSec)*time.Second)
		defer cancel()
		msg, otp, err := s.backend.WaitForSMS(wCtx, a.SenderContains, requireOTP, time.Duration(lookbackSec)*time.Second)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{
			"matched": true,
			"otp":     otp,
			"message": msg,
		}))

	case "kardfi_send_sms":
		var a struct {
			Recipient string `json:"recipient"`
			Text      string `json:"text"`
		}
		if err := json.Unmarshal(argsRaw, &a); err != nil || strings.TrimSpace(a.Recipient) == "" || strings.TrimSpace(a.Text) == "" {
			return okResp(req.ID, toolErr("recipient and text are required"))
		}
		res, err := s.backend.SendSMS(a.Recipient, a.Text)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "result": res}))

	case "kardfi_list_calls":
		var a struct {
			Limit int `json:"limit"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		if a.Limit <= 0 {
			a.Limit = 20
		}
		if a.Limit > 100 {
			a.Limit = 100
		}
		calls := enrichCallList(s.backend.ListCalls(a.Limit))
		return okResp(req.ID, toolJSON(map[string]any{
			"count": len(calls),
			"calls": calls,
		}))

	case "kardfi_dial_call":
		var a struct {
			Peer string `json:"peer"`
		}
		if err := json.Unmarshal(argsRaw, &a); err != nil || strings.TrimSpace(a.Peer) == "" {
			return okResp(req.ID, toolErr("peer is required"))
		}
		res, err := s.backend.CallCommand("dial", a.Peer, "")
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "status": res}))

	case "kardfi_answer_call":
		res, err := s.backend.CallCommand("answer", "", "")
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "status": res}))

	case "kardfi_reject_call":
		res, err := s.backend.CallCommand("reject", "", "")
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "status": res}))

	case "kardfi_hangup_call":
		res, err := s.backend.CallCommand("hangup", "", "")
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "status": res}))

	case "kardfi_send_dtmf":
		var a struct {
			Digit string `json:"digit"`
		}
		if err := json.Unmarshal(argsRaw, &a); err != nil || strings.TrimSpace(a.Digit) == "" {
			return okResp(req.ID, toolErr("digit is required (0-9, *, #)"))
		}
		res, err := s.backend.CallCommand("dtmf", "", a.Digit)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "status": res}))

	case "kardfi_transcribe_call":
		var a struct {
			CallID        string `json:"call_id"`
			RecordingFile string `json:"recording_file"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		rec, tr, err := s.backend.TranscribeCall(a.CallID, a.RecordingFile)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		text := ""
		if tr != nil {
			text = tr.Text
		} else if rec != nil {
			text = rec.Transcript
		}
		return okResp(req.ID, toolJSON(map[string]any{
			"ok":         true,
			"transcript": text,
			"spoken_otp": ExtractSpokenOTP(text),
			"result":     tr,
			"call":       rec,
		}))

	case "kardfi_send_ussd":
		var a struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(argsRaw, &a); err != nil || strings.TrimSpace(a.Command) == "" {
			return okResp(req.ID, toolErr("command is required (e.g. *123#)"))
		}
		res, err := s.backend.USSDCommand("ussd", "", a.Command)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "result": res}))

	case "kardfi_reply_ussd":
		var a struct {
			SessionID string `json:"session_id"`
			Input     string `json:"input"`
		}
		if err := json.Unmarshal(argsRaw, &a); err != nil || strings.TrimSpace(a.Input) == "" {
			return okResp(req.ID, toolErr("input is required"))
		}
		res, err := s.backend.USSDCommand("ussd_reply", a.SessionID, a.Input)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "result": res}))

	case "kardfi_cancel_ussd":
		var a struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		res, err := s.backend.USSDCommand("ussd_cancel", a.SessionID, "")
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "result": res}))

	case "kardfi_list_esim_profiles":
		var a struct {
			Reader  string `json:"reader"`
			Release *bool  `json:"release"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		release := true
		if a.Release != nil {
			release = *a.Release
		}
		profiles, err := s.backend.ListESIMProfiles(a.Reader, release)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"count": len(profiles), "profiles": profiles}))

	case "kardfi_switch_esim":
		var a struct {
			ICCID     string `json:"iccid"`
			Reader    string `json:"reader"`
			Reconnect *bool  `json:"reconnect"`
		}
		if err := json.Unmarshal(argsRaw, &a); err != nil || strings.TrimSpace(a.ICCID) == "" {
			return okResp(req.ID, toolErr("iccid is required"))
		}
		reconnect := true
		if a.Reconnect != nil {
			reconnect = *a.Reconnect
		}
		if err := s.backend.SwitchESIM(a.Reader, a.ICCID, reconnect); err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{
			"ok":        true,
			"iccid":     a.ICCID,
			"reconnect": reconnect,
		}))

	case "kardfi_check_entitlement":
		var a struct {
			EntitlementURL string `json:"entitlement_url"`
			Proxy          string `json:"proxy"`
			Reader         string `json:"reader"`
		}
		_ = json.Unmarshal(argsRaw, &a)
		eCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
		defer cancel()
		res, err := s.backend.CheckEntitlement(eCtx, a.EntitlementURL, a.Proxy, a.Reader)
		if err != nil {
			if res != nil {
				return okResp(req.ID, toolJSON(map[string]any{"ok": false, "error": err.Error(), "result": res}))
			}
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "result": res}))

	case "kardfi_decode_qr":
		var a struct {
			ImagePath string `json:"image_path"`
		}
		if err := json.Unmarshal(argsRaw, &a); err != nil || strings.TrimSpace(a.ImagePath) == "" {
			return okResp(req.ID, toolErr("image_path is required"))
		}
		res, err := s.backend.DecodeQRFile(a.ImagePath)
		if err != nil {
			return okResp(req.ID, toolErr(err.Error()))
		}
		return okResp(req.ID, toolJSON(map[string]any{"ok": true, "result": res}))

	default:
		return errResp(req.ID, -32602, fmt.Sprintf("unknown tool: %s", params.Name))
	}
}

func isAllowedLocalOrigin(origin string) bool {
	if strings.TrimSpace(origin) == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

// ServeHTTP implements the MCP 2025-03-26 Streamable HTTP endpoint at /mcp.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isAllowedLocalOrigin(r.Header.Get("Origin")) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Accept, MCP-Protocol-Version, Mcp-Session-Id")
	}

	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodGet:
		w.Header().Set("Allow", "POST, DELETE, OPTIONS")
		http.Error(w, "Method Not Allowed: use POST for Streamable HTTP MCP requests", http.StatusMethodNotAllowed)
		return
	case http.MethodPost:
		// handled below
	default:
		w.Header().Set("Allow", "POST, DELETE, OPTIONS")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errResp(nil, -32700, "failed to read body"))
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errResp(nil, -32700, "empty request body"))
		return
	}

	w.Header().Set("MCP-Protocol-Version", ProtocolVersion)

	// Support JSON-RPC batch arrays as well as single objects
	if trimmed[0] == '[' {
		var reqs []Request
		if err := json.Unmarshal(trimmed, &reqs); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(errResp(nil, -32700, "invalid JSON-RPC batch"))
			return
		}
		var resps []*Response
		for _, req := range reqs {
			if resp := s.HandleRequest(r.Context(), req); resp != nil {
				resps = append(resps, resp)
			}
		}
		if len(resps) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(resps)
		return
	}

	var req Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(errResp(nil, -32700, "parse error: "+err.Error()))
		return
	}
	resp := s.HandleRequest(r.Context(), req)
	if resp == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// ServeStdioProxy runs an MCP JSON-RPC 2.0 server over stdin/stdout that bridges
// live tool/resource execution to a running KardFi HTTP daemon (<baseURL>/mcp).
// Metadata calls (initialize, ping, tools/list, resources/list) are answered locally
// so MCP clients can register KardFi tools cleanly even before the KardFi daemon starts.
func ServeStdioProxy(ctx context.Context, baseURL, version string, in io.Reader, out io.Writer) error {
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/mcp"
	client := &http.Client{Timeout: 320 * time.Second}

	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 10*1024*1024)
	enc := json.NewEncoder(out)

	writeResp := func(resp *Response) error {
		if resp == nil {
			return nil
		}
		return enc.Encode(resp)
	}

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req Request
		if err := json.Unmarshal(line, &req); err != nil {
			_ = writeResp(errResp(nil, -32700, "parse error: "+err.Error()))
			continue
		}
		if isNotification(req) {
			continue
		}

		// Answer static lifecycle/catalog requests locally so IDE startup never fails
		// even if KardFi daemon hasn't been launched yet.
		switch req.Method {
		case "initialize":
			var params struct {
				ProtocolVersion string `json:"protocolVersion"`
			}
			_ = json.Unmarshal(req.Params, &params)
			ver := ProtocolVersion
			if params.ProtocolVersion == "2024-11-05" || params.ProtocolVersion == "2025-03-26" || params.ProtocolVersion == "2025-06-18" {
				ver = params.ProtocolVersion
			}
			_ = writeResp(okResp(req.ID, map[string]any{
				"protocolVersion": ver,
				"capabilities": map[string]any{
					"tools":     map[string]any{"listChanged": false},
					"resources": map[string]any{"subscribe": false, "listChanged": false},
				},
				"serverInfo": map[string]any{
					"name":    ServerName,
					"version": version,
				},
				"instructions": "KardFi controls a local USB PC/SC SIM/eSIM VoWiFi client. Use kardfi_get_status first to inspect connection and SIM state, kardfi_wait_for_otp to receive verification SMS codes without polling, kardfi_send_sms / kardfi_send_ussd for carrier actions, and kardfi_answer_call + kardfi_transcribe_call for voice OTPs.",
			}))
			continue
		case "ping":
			_ = writeResp(okResp(req.ID, map[string]any{}))
			continue
		case "tools/list":
			_ = writeResp(okResp(req.ID, map[string]any{"tools": ToolCatalog()}))
			continue
		case "resources/list":
			_ = writeResp(okResp(req.ID, map[string]any{"resources": ResourceCatalog()}))
			continue
		}

		// Forward tools/call, resources/read, etc. to the running KardFi HTTP daemon
		resp, err := forwardJSONRPC(ctx, client, endpoint, line)
		if err != nil {
			msg := fmt.Sprintf("Cannot reach KardFi daemon at %s (%v). Please start KardFi first (e.g. double-click KardFi.app or run `kardfi`).", baseURL, err)
			if req.Method == "tools/call" {
				_ = writeResp(okResp(req.ID, toolErr(msg)))
			} else {
				_ = writeResp(errResp(req.ID, -32000, msg))
			}
			continue
		}
		_ = writeResp(resp)
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func forwardJSONRPC(ctx context.Context, client *http.Client, endpoint string, payload []byte) (*Response, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("MCP-Protocol-Version", ProtocolVersion)

	httpResp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer httpResp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if httpResp.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	var rpcResp Response
	if err := json.Unmarshal(body, &rpcResp); err != nil {
		return nil, fmt.Errorf("HTTP %d invalid JSON-RPC reply: %s", httpResp.StatusCode, strings.TrimSpace(string(body)))
	}
	return &rpcResp, nil
}
