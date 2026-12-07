package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/takinoboru/KardFi/internal/diag"
	"github.com/takinoboru/KardFi/internal/lpac"
	"github.com/takinoboru/KardFi/internal/mcp"
	"github.com/takinoboru/KardFi/internal/qr"
	"github.com/takinoboru/KardFi/internal/store"
	"github.com/takinoboru/KardFi/internal/stt"
	"github.com/takinoboru/KardFi/internal/ts43"
)

type mcpBackend struct {
	srv *Server
}

func (b *mcpBackend) AppVersion() string {
	return appVersion
}

func (b *mcpBackend) GetStatusSummary() map[string]any {
	snap := b.srv.snapshot()
	msgs, _ := snap["messages"].([]store.MergedSMS)
	calls, _ := snap["calls"].([]store.CallRecord)
	logs, _ := snap["logs"].([]LogEntry)
	recentLogs := logs
	if len(recentLogs) > 10 {
		recentLogs = recentLogs[len(recentLogs)-10:]
	}
	return map[string]any{
		"version":          snap["version"],
		"os":               snap["os"],
		"arch":             snap["arch"],
		"readers":          snap["readers"],
		"active_reader":    snap["active_reader"],
		"active_iccid":     snap["active_iccid"],
		"status":           snap["status"],
		"card":             snap["card"],
		"cards":            snap["cards"],
		"sms_count":        len(msgs),
		"calls_count":      len(calls),
		"stt_status":       snap["stt_status"],
		"entitlement_meta": snap["entitlement_meta"],
		"lpac_available":   snap["lpac_available"],
		"connecting":       snap["connecting"],
		"last_error":       snap["last_error"],
		"recent_logs":      recentLogs,
	}
}

func (b *mcpBackend) Connect(ctx context.Context, reader, proxy, epdg string, waitReady bool, timeout time.Duration) (map[string]any, error) {
	go func() {
		_ = b.srv.Connect(reader, proxy, epdg)
	}()
	if !waitReady {
		return map[string]any{
			"ok":      true,
			"message": "Connection started asynchronously; poll kardfi_get_status or pass wait_ready=true to wait for IMS registration.",
		}, nil
	}

	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(350 * time.Millisecond)
	defer ticker.Stop()

	// Brief delay so Connect goroutine transitions state cleanly
	time.Sleep(250 * time.Millisecond)
	for {
		b.srv.mu.Lock()
		phase, _ := b.srv.status["phase"].(string)
		reg, _ := b.srv.status["registered"].(bool)
		msgReady, _ := b.srv.status["messaging_ready"].(bool)
		errStr, _ := b.srv.status["error"].(string)
		if errStr == "" {
			errStr = b.srv.lastError
		}
		b.srv.mu.Unlock()

		if reg && msgReady {
			return b.GetStatusSummary(), nil
		}
		if phase == "failed" && errStr != "" {
			return b.GetStatusSummary(), fmt.Errorf("VoWiFi connection failed: %s", errStr)
		}

		select {
		case <-ctx.Done():
			return b.GetStatusSummary(), ctx.Err()
		case <-deadline.C:
			return b.GetStatusSummary(), fmt.Errorf("timed out after %s waiting for VoWiFi registration (phase=%s)", timeout, phase)
		case <-ticker.C:
		}
	}
}

func (b *mcpBackend) Disconnect() error {
	return b.srv.Disconnect()
}

func (b *mcpBackend) Diagnose(ctx context.Context, epdg, proxy string) diag.Result {
	epdgHost := strings.TrimSpace(epdg)
	if epdgHost == "" {
		b.srv.mu.Lock()
		epdgHost, _ = b.srv.status["epdg"].(string)
		if epdgHost == "" {
			epdgHost = diag.DeriveEPDG(strVal(b.srv.activeCard, "mcc"), strVal(b.srv.activeCard, "mnc"))
		}
		b.srv.mu.Unlock()
	}
	return diag.Run(ctx, epdgHost, strings.TrimSpace(proxy))
}

func (b *mcpBackend) ListSMS(iccid, peer, query, direction string, limit int) []store.MergedSMS {
	iccidFilter := strings.TrimSpace(iccid)
	if strings.EqualFold(iccidFilter, "active") {
		b.srv.mu.Lock()
		iccidFilter = b.srv.activeICCID
		b.srv.mu.Unlock()
	}
	if iccidFilter == "" {
		iccidFilter = "__ALL__"
	}
	all := b.srv.store.MergedMessages(iccidFilter)

	peerQ := strings.ToLower(strings.TrimSpace(peer))
	textQ := strings.ToLower(strings.TrimSpace(query))
	dirQ := strings.ToLower(strings.TrimSpace(direction))

	filtered := make([]store.MergedSMS, 0, len(all))
	for _, m := range all {
		if dirQ != "" && strings.ToLower(m.Direction) != dirQ {
			continue
		}
		if peerQ != "" && !strings.Contains(strings.ToLower(m.Peer), peerQ) {
			continue
		}
		if textQ != "" && !strings.Contains(strings.ToLower(m.Content), textQ) && !strings.Contains(strings.ToLower(m.Peer), textQ) {
			continue
		}
		filtered = append(filtered, m)
	}
	if limit > 0 && len(filtered) > limit {
		filtered = filtered[len(filtered)-limit:]
	}
	return filtered
}

func (b *mcpBackend) WaitForSMS(ctx context.Context, senderContains string, requireOTP bool, lookback time.Duration) (*store.MergedSMS, string, error) {
	senderQ := strings.ToLower(strings.TrimSpace(senderContains))
	now := time.Now()
	cutoff := now.Add(-lookback)

	matches := func(m store.MergedSMS) (string, bool) {
		if m.Direction == "outbound" {
			return "", false
		}
		if senderQ != "" && !strings.Contains(strings.ToLower(m.Peer), senderQ) {
			return "", false
		}
		otp := mcp.ExtractOTP(m.Content)
		if requireOTP && otp == "" {
			return "", false
		}
		return otp, true
	}

	// Snapshot existing IDs and check lookback window
	existing := b.srv.store.MergedMessages("__ALL__")
	seen := make(map[string]struct{}, len(existing))
	for i := len(existing) - 1; i >= 0; i-- {
		m := existing[i]
		seen[m.ID] = struct{}{}
		if lookback > 0 {
			if ts, err := time.Parse(time.RFC3339, m.At); err == nil && !ts.Before(cutoff) {
				if otp, ok := matches(m); ok {
					cp := m
					return &cp, otp, nil
				}
			}
		}
	}

	// Subscribe to Server state broadcasts for immediate wakeup on inbound SMS
	ch := make(chan string, 32)
	b.srv.sseMu.Lock()
	b.srv.clients[ch] = struct{}{}
	b.srv.sseMu.Unlock()
	defer func() {
		b.srv.sseMu.Lock()
		delete(b.srv.clients, ch)
		b.srv.sseMu.Unlock()
	}()

	checkNew := func() (*store.MergedSMS, string, bool) {
		cur := b.srv.store.MergedMessages("__ALL__")
		for i := len(cur) - 1; i >= 0; i-- {
			m := cur[i]
			if _, ok := seen[m.ID]; ok {
				continue
			}
			seen[m.ID] = struct{}{}
			if otp, ok := matches(m); ok {
				cp := m
				return &cp, otp, true
			}
		}
		return nil, "", false
	}

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, "", fmt.Errorf("timed out waiting for matching inbound SMS")
		case <-ch:
			if msg, otp, ok := checkNew(); ok {
				return msg, otp, nil
			}
		case <-ticker.C:
			if msg, otp, ok := checkNew(); ok {
				return msg, otp, nil
			}
		}
	}
}

func (b *mcpBackend) SendSMS(recipient, text string) (map[string]any, error) {
	return b.srv.SendSMS(recipient, text)
}

func (b *mcpBackend) ListCalls(limit int) []store.CallRecord {
	all := b.srv.store.ListCalls("__ALL__")
	if limit > 0 && len(all) > limit {
		return all[:limit]
	}
	return all
}

func (b *mcpBackend) CallCommand(action, peer, digit string) (map[string]any, error) {
	return b.srv.ExecuteCallCommand(action, peer, digit)
}

func (b *mcpBackend) TranscribeCall(callID, recordingFile string) (*store.CallRecord, *stt.Result, error) {
	if strings.TrimSpace(callID) == "" && strings.TrimSpace(recordingFile) == "" {
		calls := b.srv.store.ListCalls("__ALL__")
		for _, c := range calls {
			if c.RecordingFile != "" {
				callID = c.ID
				recordingFile = c.RecordingFile
				break
			}
		}
		if recordingFile == "" {
			return nil, nil, fmt.Errorf("no recorded calls found to transcribe")
		}
	}
	rec, tr, err := b.srv.TranscribeCall(callID, recordingFile)
	if err != nil {
		return nil, tr, err
	}
	return &rec, tr, nil
}

func (b *mcpBackend) USSDCommand(action, sessionID, text string) (map[string]any, error) {
	return b.srv.ExecuteUSSDCommand(action, sessionID, text)
}

func (b *mcpBackend) ListESIMProfiles(reader string, release bool) ([]lpac.Profile, error) {
	bin := lpac.FindBinary(b.srv.store.GetSettings().LpacPath)
	if bin == "" {
		return nil, fmt.Errorf("lpac binary not found; install lpac or configure lpac_path in Settings")
	}
	if release {
		_ = b.srv.Disconnect()
	}
	return lpac.ListProfiles(bin, reader)
}

func (b *mcpBackend) SwitchESIM(reader, iccid string, reconnect bool) error {
	bin := lpac.FindBinary(b.srv.store.GetSettings().LpacPath)
	if bin == "" {
		return fmt.Errorf("lpac binary not found; install lpac or configure lpac_path in Settings")
	}
	_ = b.srv.Disconnect()
	if err := lpac.EnableProfile(bin, reader, iccid); err != nil {
		return err
	}
	b.srv.addLog("info", "已通过 MCP / lpac 切换 eSIM 到 ICCID="+iccid)
	if reconnect {
		go func() {
			time.Sleep(800 * time.Millisecond)
			_ = b.srv.Connect(reader, "", "")
		}()
	}
	return nil
}

func (b *mcpBackend) CheckEntitlement(ctx context.Context, entitlementURL, proxy, reader string) (*ts43.CheckResult, error) {
	return b.srv.CheckEntitlement(ctx, entitlementURL, proxy, reader)
}

func (b *mcpBackend) DecodeQRFile(imagePath string) (qr.Result, error) {
	p := strings.TrimSpace(imagePath)
	st, err := os.Stat(p)
	if err != nil {
		return qr.Result{}, err
	}
	if st.Size() > 10<<20 {
		return qr.Result{}, fmt.Errorf("image file too large (max 10 MB)")
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return qr.Result{}, err
	}
	return qr.DecodeImageBytes(raw)
}
