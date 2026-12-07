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
	"sync"
	"time"
)

// CardProfile persists per-ICCID metadata and user overrides (proxy, ePDG, alias).
type CardProfile struct {
	ICCID      string `json:"iccid"`
	Alias      string `json:"alias,omitempty"`
	IMSI       string `json:"imsi,omitempty"`
	MCC        string `json:"mcc,omitempty"`
	MNC        string `json:"mnc,omitempty"`
	GID1       string `json:"gid1,omitempty"`
	SPN        string `json:"spn,omitempty"`
	SMSC       string `json:"smsc,omitempty"`
	MSISDN     string `json:"msisdn,omitempty"`
	Carrier    string `json:"carrier,omitempty"`
	EPDG       string `json:"epdg,omitempty"`
	Proxy      string `json:"proxy,omitempty"`
	CustomEPDG string `json:"custom_epdg,omitempty"`
	IMEI       string `json:"imei,omitempty"`
	LastSeen   string `json:"last_seen,omitempty"`
}

// AppSettings stores global KardFi preferences (e.g. UI language, notifications, webhook forwarding, lpac, STT).
type AppSettings struct {
	UILang                string `json:"ui_lang,omitempty"` // "zh-CN", "zh-TW", "en", "ja"
	WebhookURL            string `json:"webhook_url,omitempty"`
	NotifyDisableDesktop  bool   `json:"notify_disable_desktop,omitempty"`   // default false => native OS desktop notifications enabled
	NotifyDisableAutoCopy bool   `json:"notify_disable_auto_copy,omitempty"` // default false => auto-copy extracted OTP to clipboard (syncs via macOS Universal Clipboard)
	NotifyOTPOnly         bool   `json:"notify_otp_only,omitempty"`          // if true, only push OTP messages to remote iPhone channels
	BarkURL               string `json:"bark_url,omitempty"`                 // iPhone Bark push URL (https://api.day.app/<key>)
	EmailTo               string `json:"email_to,omitempty"`                 // Recipient email (e.g. @icloud.com / Gmail for iOS native "From Mail" OTP AutoFill)
	SMTPHost              string `json:"smtp_host,omitempty"`                // SMTP server host:port (e.g. smtp.mail.me.com:587)
	SMTPUser              string `json:"smtp_user,omitempty"`                // SMTP username
	SMTPPass              string `json:"smtp_pass,omitempty"`                // SMTP password / app-specific password
	SMTPFrom              string `json:"smtp_from,omitempty"`                // Optional sender address (defaults to smtp_user)
	IMessageTo            string `json:"imessage_to,omitempty"`              // macOS Messages.app iMessage recipient (Apple ID / phone)
	LpacPath              string `json:"lpac_path,omitempty"`
	STTProvider           string `json:"stt_provider,omitempty"`     // "auto", "local", "openai"
	STTLanguage           string `json:"stt_language,omitempty"`     // "auto", "en", "zh", "ja"
	STTDisableAuto        bool   `json:"stt_disable_auto,omitempty"` // default false => auto-transcribe when available
	STTWhisperBin         string `json:"stt_whisper_bin,omitempty"`
	STTModelPath          string `json:"stt_model_path,omitempty"`
	STTAPIBaseURL         string `json:"stt_api_base_url,omitempty"`
	STTAPIKey             string `json:"stt_api_key,omitempty"`
	STTAPIModel           string `json:"stt_api_model,omitempty"`
}

// RawSMSRecord is a single persisted SMS segment or outbound message.
type RawSMSRecord struct {
	Type            string `json:"type"`
	ICCID           string `json:"iccid,omitempty"`
	Direction       string `json:"direction,omitempty"` // "inbound" or "outbound"
	MessageID       string `json:"message_id"`
	Sender          string `json:"sender"`
	Content         string `json:"content"`
	At              string `json:"at"`
	Generation      int64  `json:"generation,omitempty"`
	SimID           string `json:"sim_id,omitempty"`
	ConcatReference int    `json:"concat_reference,omitempty"`
	ConcatSequence  int    `json:"concat_sequence,omitempty"`
	ConcatTotal     int    `json:"concat_total,omitempty"`
	Status          string `json:"status,omitempty"`
}

// MergedSMS is a reassembled SMS ready for UI rendering.
type MergedSMS struct {
	ID            string `json:"id"`
	ICCID         string `json:"iccid"`
	Direction     string `json:"direction"`
	Peer          string `json:"peer"`
	Content       string `json:"content"`
	At            string `json:"at"`
	PartsReceived int    `json:"parts_received"`
	PartsTotal    int    `json:"parts_total"`
	Status        string `json:"status,omitempty"`
}

type Store struct {
	mu       sync.Mutex
	dataDir  string
	cards    map[string]*CardProfile
	settings AppSettings
	records  map[string][]RawSMSRecord // keyed by ICCID (or "default")
	seenIDs  map[string]map[string]bool
	calls    []CallRecord
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dataDir, "messages"), 0755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "calls"), 0755); err != nil {
		return nil, err
	}
	s := &Store{
		dataDir: dataDir,
		cards:   map[string]*CardProfile{},
		records: map[string][]RawSMSRecord{},
		seenIDs: map[string]map[string]bool{},
	}
	s.loadCards()
	s.loadSettings()
	s.loadAllMessages()
	s.loadAllCalls()
	return s, nil
}

func (s *Store) DataDir() string {
	return s.dataDir
}

func sanitizeKey(iccid string) string {
	iccid = strings.TrimSpace(iccid)
	if iccid == "" {
		return "default"
	}
	var b strings.Builder
	for _, r := range iccid {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "default"
	}
	return b.String()
}

func (s *Store) loadCards() {
	b, err := os.ReadFile(filepath.Join(s.dataDir, "cards.json"))
	if err != nil {
		return
	}
	var list []*CardProfile
	if json.Unmarshal(b, &list) == nil {
		for _, c := range list {
			if c != nil && c.ICCID != "" {
				s.cards[c.ICCID] = c
			}
		}
	}
}

func (s *Store) saveCardsLocked() {
	list := make([]*CardProfile, 0, len(s.cards))
	for _, c := range s.cards {
		list = append(list, c)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].LastSeen > list[j].LastSeen
	})
	b, err := json.MarshalIndent(list, "", "  ")
	if err == nil {
		_ = os.WriteFile(filepath.Join(s.dataDir, "cards.json"), b, 0644)
	}
}

func (s *Store) loadSettings() {
	b, err := os.ReadFile(filepath.Join(s.dataDir, "settings.json"))
	if err != nil {
		return
	}
	_ = json.Unmarshal(b, &s.settings)
}

func (s *Store) GetSettings() AppSettings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

func (s *Store) SaveSettings(next AppSettings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settings = next
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.dataDir, "settings.json"), b, 0644)
}

func (s *Store) UpsertCard(update CardProfile) CardProfile {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sanitizeKey(update.ICCID)
	c, ok := s.cards[key]
	if !ok {
		c = &CardProfile{ICCID: key}
		s.cards[key] = c
	}
	if update.Alias != "" {
		c.Alias = update.Alias
	}
	if update.IMSI != "" {
		c.IMSI = update.IMSI
	}
	if update.MCC != "" {
		c.MCC = update.MCC
	}
	if update.MNC != "" {
		c.MNC = update.MNC
	}
	if update.GID1 != "" {
		c.GID1 = update.GID1
	}
	if update.SPN != "" {
		c.SPN = update.SPN
	}
	if update.SMSC != "" {
		c.SMSC = update.SMSC
	}
	if update.MSISDN != "" {
		c.MSISDN = update.MSISDN
	}
	if update.Carrier != "" {
		c.Carrier = update.Carrier
	}
	if update.EPDG != "" {
		c.EPDG = update.EPDG
	}
	if update.IMEI != "" {
		c.IMEI = update.IMEI
	}
	c.LastSeen = time.Now().UTC().Format(time.RFC3339)
	s.saveCardsLocked()
	return *c
}

// UpdateCardPreferences updates user-editable fields (including clearing them).
func (s *Store) UpdateCardPreferences(iccid, alias, proxy, customEPDG, imei string) CardProfile {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sanitizeKey(iccid)
	c, ok := s.cards[key]
	if !ok {
		c = &CardProfile{ICCID: key, LastSeen: time.Now().UTC().Format(time.RFC3339)}
		s.cards[key] = c
	}
	c.Alias = strings.TrimSpace(alias)
	c.Proxy = strings.TrimSpace(proxy)
	c.CustomEPDG = strings.TrimSpace(customEPDG)
	c.IMEI = strings.TrimSpace(imei)
	s.saveCardsLocked()
	return *c
}

func (s *Store) GetCard(iccid string) (CardProfile, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.cards[sanitizeKey(iccid)]
	if !ok {
		return CardProfile{}, false
	}
	return *c, true
}

func (s *Store) ListCards() []CardProfile {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CardProfile, 0, len(s.cards))
	for _, c := range s.cards {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastSeen > out[j].LastSeen
	})
	return out
}

func (s *Store) loadAllMessages() {
	entries, err := os.ReadDir(filepath.Join(s.dataDir, "messages"))
	if err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
				continue
			}
			iccid := strings.TrimSuffix(e.Name(), ".jsonl")
			s.loadMessageFile(iccid, filepath.Join(s.dataDir, "messages", e.Name()))
		}
	}
}

func (s *Store) loadMessageFile(iccid, path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	key := sanitizeKey(iccid)
	if s.seenIDs[key] == nil {
		s.seenIDs[key] = map[string]bool{}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var rec RawSMSRecord
		if json.Unmarshal([]byte(line), &rec) != nil {
			continue
		}
		if rec.Direction == "" {
			rec.Direction = "inbound"
		}
		if rec.ICCID == "" {
			rec.ICCID = key
		}
		if rec.MessageID == "" {
			h := sha256.Sum256([]byte(line))
			rec.MessageID = hex.EncodeToString(h[:])
		}
		if s.seenIDs[key][rec.MessageID] {
			continue
		}
		s.seenIDs[key][rec.MessageID] = true
		s.records[key] = append(s.records[key], rec)
	}
}

func (s *Store) AppendSMS(iccid string, rec RawSMSRecord, forwardWebhook bool) error {
	key := sanitizeKey(iccid)
	rec.ICCID = key
	if rec.Direction == "" {
		rec.Direction = "inbound"
	}
	if rec.At == "" {
		rec.At = time.Now().UTC().Format(time.RFC3339)
	}
	if rec.MessageID == "" {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s", key, rec.Direction, rec.Sender, rec.At, rec.Content)))
		rec.MessageID = hex.EncodeToString(h[:])
	}

	s.mu.Lock()
	if s.seenIDs[key] == nil {
		s.seenIDs[key] = map[string]bool{}
	}
	if s.seenIDs[key][rec.MessageID] {
		s.mu.Unlock()
		return nil
	}
	path := filepath.Join(s.dataDir, "messages", key+".jsonl")
	b, err := json.Marshal(rec)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	_, werr := fmt.Fprintln(f, string(b))
	cerr := f.Close()
	if werr != nil {
		s.mu.Unlock()
		return werr
	}
	if cerr != nil {
		s.mu.Unlock()
		return cerr
	}
	s.seenIDs[key][rec.MessageID] = true
	s.records[key] = append(s.records[key], rec)
	webhook := s.settings.WebhookURL
	s.mu.Unlock()

	if forwardWebhook && rec.Direction == "inbound" && strings.TrimSpace(webhook) != "" {
		go postWebhook(webhook, rec)
	}
	return nil
}

func postWebhook(url string, rec RawSMSRecord) {
	payload, _ := json.Marshal(map[string]any{
		"source":     "KardFi",
		"iccid":      rec.ICCID,
		"sender":     rec.Sender,
		"content":    rec.Content,
		"at":         rec.At,
		"message_id": rec.MessageID,
	})
	client := &http.Client{Timeout: 8 * time.Second}
	resp, err := client.Post(url, "application/json", bytes.NewReader(payload))
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

func parseTime(ts string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		t, err = time.Parse(time.RFC3339, ts)
	}
	if err != nil {
		return time.Time{}
	}
	return t
}

// MergedMessages returns reassembled SMS messages for a specific ICCID, or all ICCIDs if iccid == "" / "__ALL__".
func (s *Store) MergedMessages(iccid string) []MergedSMS {
	s.mu.Lock()
	var raw []RawSMSRecord
	if iccid == "" || iccid == "__ALL__" {
		for _, list := range s.records {
			raw = append(raw, list...)
		}
	} else {
		key := sanitizeKey(iccid)
		raw = append(raw, s.records[key]...)
	}
	s.mu.Unlock()

	return mergeRawRecords(raw)
}

func mergeRawRecords(raw []RawSMSRecord) []MergedSMS {
	type concatGroup struct {
		iccid     string
		peer      string
		direction string
		ref       int
		total     int
		firstTime time.Time
		firstAt   string
		parts     map[int]RawSMSRecord
	}

	sorted := make([]RawSMSRecord, len(raw))
	copy(sorted, raw)
	sort.SliceStable(sorted, func(i, j int) bool {
		ti, tj := parseTime(sorted[i].At), parseTime(sorted[j].At)
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return sorted[i].ConcatSequence < sorted[j].ConcatSequence
	})

	var singles []MergedSMS
	var groups []*concatGroup

	for _, rec := range sorted {
		dir := rec.Direction
		if dir == "" {
			dir = "inbound"
		}
		if rec.ConcatTotal > 1 && rec.ConcatSequence >= 1 {
			t := parseTime(rec.At)
			var matched *concatGroup
			for i := len(groups) - 1; i >= 0; i-- {
				g := groups[i]
				if g.iccid == rec.ICCID && g.peer == rec.Sender && g.direction == dir &&
					g.ref == rec.ConcatReference && g.total == rec.ConcatTotal {
					diff := t.Sub(g.firstTime)
					if diff < 0 {
						diff = -diff
					}
					if diff <= 2*time.Minute {
						if _, exists := g.parts[rec.ConcatSequence]; !exists {
							matched = g
							break
						}
					}
				}
			}
			if matched == nil {
				matched = &concatGroup{
					iccid:     rec.ICCID,
					peer:      rec.Sender,
					direction: dir,
					ref:       rec.ConcatReference,
					total:     rec.ConcatTotal,
					firstTime: t,
					firstAt:   rec.At,
					parts:     map[int]RawSMSRecord{},
				}
				groups = append(groups, matched)
			}
			matched.parts[rec.ConcatSequence] = rec
		} else {
			singles = append(singles, MergedSMS{
				ID:            rec.MessageID,
				ICCID:         rec.ICCID,
				Direction:     dir,
				Peer:          rec.Sender,
				Content:       rec.Content,
				At:            rec.At,
				PartsReceived: 1,
				PartsTotal:    1,
				Status:        rec.Status,
			})
		}
	}

	out := make([]MergedSMS, 0, len(singles)+len(groups))
	out = append(out, singles...)
	for _, g := range groups {
		var sb strings.Builder
		var firstID string
		for seq := 1; seq <= g.total; seq++ {
			if p, ok := g.parts[seq]; ok {
				if firstID == "" {
					firstID = p.MessageID
				}
				sb.WriteString(p.Content)
			}
		}
		out = append(out, MergedSMS{
			ID:            firstID,
			ICCID:         g.iccid,
			Direction:     g.direction,
			Peer:          g.peer,
			Content:       sb.String(),
			At:            g.firstAt,
			PartsReceived: len(g.parts),
			PartsTotal:    g.total,
		})
	}

	sort.SliceStable(out, func(i, j int) bool {
		return parseTime(out[i].At).Before(parseTime(out[j].At))
	})
	return out
}
