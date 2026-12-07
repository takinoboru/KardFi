package store

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// CallRecord persists a single completed VoWiFi voice call and optional local WAV recording.
type CallRecord struct {
	ID               string `json:"id"`
	ICCID            string `json:"iccid"`
	Direction        string `json:"direction"` // "incoming" or "outgoing"
	Peer             string `json:"peer"`
	Outcome          string `json:"outcome"` // "answered", "missed", "rejected", "ended", "failed"
	Codec            string `json:"codec,omitempty"`
	StartedAt        string `json:"started_at"`
	EndedAt          string `json:"ended_at,omitempty"`
	DurationSec      int    `json:"duration_sec"`
	RecordingFile    string `json:"recording_file,omitempty"`
	Transcript       string `json:"transcript,omitempty"`
	TranscriptEngine string `json:"transcript_engine,omitempty"`
	Error            string `json:"error,omitempty"`
}

func (s *Store) CallsDir() string {
	return filepath.Join(s.dataDir, "calls")
}

func (s *Store) loadAllCalls() {
	path := filepath.Join(s.CallsDir(), "history.jsonl")
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 512*1024), 512*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec CallRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec.ID == "" {
			h := sha256.Sum256([]byte(line))
			rec.ID = hex.EncodeToString(h[:8])
		}
		if seen[rec.ID] {
			continue
		}
		seen[rec.ID] = true
		s.calls = append(s.calls, rec)
	}
}

func (s *Store) AppendCall(rec CallRecord) error {
	rec.ICCID = sanitizeKey(rec.ICCID)
	if rec.StartedAt == "" {
		rec.StartedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if rec.EndedAt == "" {
		rec.EndedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if rec.ID == "" {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s", rec.ICCID, rec.Direction, rec.Peer, rec.StartedAt)))
		rec.ID = hex.EncodeToString(h[:8])
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := os.MkdirAll(s.CallsDir(), 0755); err != nil {
		return err
	}
	path := filepath.Join(s.CallsDir(), "history.jsonl")
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, werr := fmt.Fprintln(f, string(b))
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	if cerr != nil {
		return cerr
	}
	s.calls = append(s.calls, rec)
	return nil
}

// UpdateCallTranscript saves a transcription result onto an existing call record and persists history.jsonl.
func (s *Store) UpdateCallTranscript(callID, recordingFile, transcript, engine string) (CallRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i := len(s.calls) - 1; i >= 0; i-- {
		if (callID != "" && s.calls[i].ID == callID) || (recordingFile != "" && s.calls[i].RecordingFile == recordingFile) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return CallRecord{}, false
	}
	s.calls[idx].Transcript = strings.TrimSpace(transcript)
	s.calls[idx].TranscriptEngine = strings.TrimSpace(engine)
	updated := s.calls[idx]
	s.rewriteCallsLocked()
	return updated, true
}

func (s *Store) rewriteCallsLocked() {
	if err := os.MkdirAll(s.CallsDir(), 0755); err != nil {
		return
	}
	var buf bytes.Buffer
	for _, rec := range s.calls {
		if b, err := json.Marshal(rec); err == nil {
			buf.Write(b)
			buf.WriteByte('\n')
		}
	}
	tmpPath := filepath.Join(s.CallsDir(), "history.jsonl.tmp")
	finalPath := filepath.Join(s.CallsDir(), "history.jsonl")
	if err := os.WriteFile(tmpPath, buf.Bytes(), 0644); err == nil {
		_ = os.Rename(tmpPath, finalPath)
	}
}

// ListCalls returns call history sorted newest-first.
func (s *Store) ListCalls(iccid string) []CallRecord {
	s.mu.Lock()
	out := make([]CallRecord, 0, len(s.calls))
	filterAll := iccid == "" || iccid == "__ALL__"
	key := sanitizeKey(iccid)
	for _, c := range s.calls {
		if filterAll || c.ICCID == key {
			out = append(out, c)
		}
	}
	s.mu.Unlock()

	sort.SliceStable(out, func(i, j int) bool {
		return parseTime(out[i].StartedAt).After(parseTime(out[j].StartedAt))
	})
	return out
}

// RecordingPath safely resolves a .wav filename under data/calls/.
func (s *Store) RecordingPath(filename string) (string, bool) {
	name := strings.TrimSpace(filename)
	if name == "" || !strings.HasSuffix(strings.ToLower(name), ".wav") {
		return "", false
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", false
	}
	for _, r := range name {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || r == '-' || r == '.') {
			return "", false
		}
	}
	full := filepath.Join(s.CallsDir(), name)
	st, err := os.Stat(full)
	if err != nil || st.IsDir() {
		return "", false
	}
	return full, true
}

// NotifyIncomingCallWebhook optionally forwards an incoming call alert to the user's webhook.
func (s *Store) NotifyIncomingCallWebhook(iccid, peer string) {
	s.mu.Lock()
	webhook := strings.TrimSpace(s.settings.WebhookURL)
	s.mu.Unlock()
	if webhook == "" {
		return
	}
	go func() {
		payload, _ := json.Marshal(map[string]any{
			"source": "KardFi",
			"type":   "incoming_call",
			"iccid":  sanitizeKey(iccid),
			"peer":   peer,
			"at":     time.Now().UTC().Format(time.RFC3339),
		})
		client := &http.Client{Timeout: 8 * time.Second}
		resp, err := client.Post(webhook, "application/json", bytes.NewReader(payload))
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()
}
