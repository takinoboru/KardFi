package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Config controls native desktop alerts, clipboard sync, Android local bridge, and iPhone push channels.
type Config struct {
	DesktopEnabled     bool
	AutoCopyOTP        bool
	OTPOnlyForRemote   bool
	BarkURL            string
	EmailTo            string
	SMTPHost           string
	SMTPUser           string
	SMTPPass           string
	SMTPFrom           string
	IMessageTo         string
	WebUIURL           string
	AndroidBridgeURL   string
	AndroidBridgeToken string
}

// Message is a merged SMS (or voice OTP) ready for notification dispatch.
type Message struct {
	ICCID     string
	CardLabel string
	Sender    string
	Content   string
	OTP       string
	At        string
	IsTest    bool
}

// ChannelResult reports the outcome of a single notification channel.
type ChannelResult struct {
	Channel string `json:"channel"`
	Enabled bool   `json:"enabled"`
	OK      bool   `json:"ok"`
	Detail  string `json:"detail,omitempty"`
	Error   string `json:"error,omitempty"`
}

// DispatchReport summarizes a multi-channel notification run.
type DispatchReport struct {
	OTP      string          `json:"otp,omitempty"`
	Channels []ChannelResult `json:"channels"`
}

var (
	reGoogleCode  = regexp.MustCompile(`\bG-(\d{4,8})\b`)
	reKeywordCode = regexp.MustCompile(`(?i)(?:验证码|校验码|动态码|动态密码|确认码|安全码|一次性密码|認証コード|確認コード|code|otp|pin|passcode|verification|security\s+code|login\s+code|auth(?:entication)?\s+code)[^\dA-Za-z]{0,16}(\d{4,8})\b`)
	reCodeKeyword = regexp.MustCompile(`(?i)\b(\d{4,8})\b[^\dA-Za-z]{0,16}(?:is\s+your|為您的|为您的|是您的|验证码|校验码|認証コード|verification|code|otp|pin)`)
	reHyphenCode  = regexp.MustCompile(`(?i)(?:code|otp|验证码|確認コード)[^\d]{0,12}(\d{3}-\d{3})\b`)
	rePlainDigits = regexp.MustCompile(`\b(\d{4,8})\b`)
)

// ExtractOTP extracts a numeric OTP code (4-8 digits) from an SMS body.
func ExtractOTP(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if m := reGoogleCode.FindStringSubmatch(text); len(m) > 1 {
		return m[1]
	}
	if m := reHyphenCode.FindStringSubmatch(text); len(m) > 1 {
		return strings.ReplaceAll(m[1], "-", "")
	}
	if m := reKeywordCode.FindStringSubmatch(text); len(m) > 1 {
		return m[1]
	}
	if m := reCodeKeyword.FindStringSubmatch(text); len(m) > 1 {
		return m[1]
	}
	// Fallback: standalone 4-8 digit number that does not look like a calendar year (19xx / 20xx).
	matches := rePlainDigits.FindAllStringSubmatch(text, -1)
	for _, m := range matches {
		if len(m) <= 1 {
			continue
		}
		cand := m[1]
		if len(cand) == 4 && (strings.HasPrefix(cand, "19") || strings.HasPrefix(cand, "20")) {
			continue
		}
		return cand
	}
	return ""
}

// Dispatcher coalesces multi-part concatenated SMS messages and dispatches notifications.
type Dispatcher struct {
	getConfig func() Config
	onLog     func(level, msg string)
	httpCli   *http.Client

	mu      sync.Mutex
	pending map[string]*concatBuffer
}

type concatBuffer struct {
	iccid     string
	cardLabel string
	sender    string
	total     int
	at        string
	parts     map[int]string
	timer     *time.Timer
}

// NewDispatcher creates a Dispatcher using a dynamic config getter and optional log hook.
func NewDispatcher(getConfig func() Config, onLog func(level, msg string)) *Dispatcher {
	return &Dispatcher{
		getConfig: getConfig,
		onLog:     onLog,
		httpCli:   &http.Client{Timeout: 10 * time.Second},
		pending:   map[string]*concatBuffer{},
	}
}

func (d *Dispatcher) log(level, msg string) {
	if d.onLog != nil {
		d.onLog(level, msg)
	}
}

// EnqueueRawSMS accepts an inbound SMS segment, waits for multi-part reassembly if needed,
// and dispatches notifications once the message is complete (or after a 2.5s safety timeout).
func (d *Dispatcher) EnqueueRawSMS(iccid, cardLabel, sender, content, at string, concatRef, concatSeq, concatTotal int) {
	if concatTotal <= 1 || concatSeq < 1 {
		go d.dispatchAndLog(Message{
			ICCID:     iccid,
			CardLabel: cardLabel,
			Sender:    sender,
			Content:   content,
			At:        at,
		})
		return
	}

	key := fmt.Sprintf("%s|%s|%d|%d", iccid, sender, concatRef, concatTotal)
	d.mu.Lock()
	buf, ok := d.pending[key]
	if !ok {
		buf = &concatBuffer{
			iccid:     iccid,
			cardLabel: cardLabel,
			sender:    sender,
			total:     concatTotal,
			at:        at,
			parts:     map[int]string{},
		}
		d.pending[key] = buf
	}
	buf.parts[concatSeq] = content
	if len(buf.parts) >= buf.total {
		if buf.timer != nil {
			buf.timer.Stop()
		}
		delete(d.pending, key)
		merged := joinParts(buf)
		d.mu.Unlock()
		go d.dispatchAndLog(merged)
		return
	}
	if buf.timer != nil {
		buf.timer.Stop()
	}
	buf.timer = time.AfterFunc(2500*time.Millisecond, func() {
		d.mu.Lock()
		cur, exists := d.pending[key]
		if !exists || cur != buf {
			d.mu.Unlock()
			return
		}
		delete(d.pending, key)
		merged := joinParts(cur)
		d.mu.Unlock()
		d.dispatchAndLog(merged)
	})
	d.mu.Unlock()
}

func joinParts(buf *concatBuffer) Message {
	var sb strings.Builder
	for i := 1; i <= buf.total; i++ {
		if part, ok := buf.parts[i]; ok {
			sb.WriteString(part)
		}
	}
	return Message{
		ICCID:     buf.iccid,
		CardLabel: buf.cardLabel,
		Sender:    buf.sender,
		Content:   sb.String(),
		At:        buf.at,
	}
}

func (d *Dispatcher) dispatchAndLog(msg Message) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	report := d.Dispatch(ctx, d.getConfig(), msg)
	var okCh, failCh []string
	for _, ch := range report.Channels {
		if !ch.Enabled {
			continue
		}
		if ch.OK {
			okCh = append(okCh, ch.Channel)
		} else if ch.Error != "" {
			failCh = append(failCh, fmt.Sprintf("%s(%s)", ch.Channel, ch.Error))
		}
	}
	if len(okCh) > 0 {
		extra := ""
		if report.OTP != "" {
			extra = fmt.Sprintf(" [OTP=%s]", report.OTP)
		}
		d.log("info", fmt.Sprintf("已推送通知 (%s)%s", strings.Join(okCh, ", "), extra))
	}
	if len(failCh) > 0 {
		d.log("error", "部分通知通道失败: "+strings.Join(failCh, "; "))
	}
}

// Dispatch executes all enabled notification channels concurrently and returns detailed results.
func (d *Dispatcher) Dispatch(ctx context.Context, cfg Config, msg Message) DispatchReport {
	if strings.TrimSpace(msg.OTP) == "" {
		msg.OTP = ExtractOTP(msg.Content)
	}
	if strings.TrimSpace(msg.Sender) == "" {
		msg.Sender = "Unknown"
	}
	if strings.TrimSpace(msg.At) == "" {
		msg.At = time.Now().Format("2006-01-02 15:04:05")
	}

	report := DispatchReport{OTP: msg.OTP}
	results := make([]ChannelResult, 5)
	var wg sync.WaitGroup

	// 1. Native Desktop / Android System Notification
	if cfg.DesktopEnabled {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			detail := runtime.GOOS + " native notification sent"
			if strings.TrimSpace(cfg.AndroidBridgeURL) != "" {
				err = d.sendAndroidNotify(ctx, cfg.AndroidBridgeURL, cfg.AndroidBridgeToken, msg)
				detail = "android notification sent"
			} else {
				err = SendDesktop(ctx, msg, cfg.WebUIURL)
			}
			res := ChannelResult{Channel: "desktop", Enabled: true, OK: err == nil}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.Detail = detail
			}
			results[0] = res
		}()
	} else {
		results[0] = ChannelResult{Channel: "desktop", Enabled: false}
	}

	// 2. Auto-Copy OTP to Clipboard (syncs to iPhone via Apple Universal Clipboard on macOS, or Android Clipboard via bridge)
	if cfg.AutoCopyOTP && msg.OTP != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var err error
			if strings.TrimSpace(cfg.AndroidBridgeURL) != "" {
				err = d.sendAndroidClipboard(ctx, cfg.AndroidBridgeURL, cfg.AndroidBridgeToken, msg.OTP)
			} else {
				err = CopyClipboard(ctx, msg.OTP)
			}
			res := ChannelResult{Channel: "clipboard", Enabled: true, OK: err == nil}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.Detail = "copied OTP " + msg.OTP
			}
			results[1] = res
		}()
	} else {
		results[1] = ChannelResult{Channel: "clipboard", Enabled: false}
	}

	remoteAllowed := !cfg.OTPOnlyForRemote || msg.OTP != "" || msg.IsTest

	// 3. Bark iPhone Push (with copy=<OTP>&autoCopy=1&level=timeSensitive)
	if strings.TrimSpace(cfg.BarkURL) != "" && remoteAllowed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := d.SendBark(ctx, cfg.BarkURL, msg)
			res := ChannelResult{Channel: "bark", Enabled: true, OK: err == nil}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.Detail = "iPhone Bark push sent"
			}
			results[2] = res
		}()
	} else {
		results[2] = ChannelResult{Channel: "bark", Enabled: false}
	}

	// 4. Email Push via SMTP (triggers iOS native "From Mail" 1-tap keyboard OTP AutoFill!)
	if strings.TrimSpace(cfg.EmailTo) != "" && strings.TrimSpace(cfg.SMTPHost) != "" && remoteAllowed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := SendEmail(ctx, cfg, msg)
			res := ChannelResult{Channel: "email", Enabled: true, OK: err == nil}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.Detail = "sent to " + strings.TrimSpace(cfg.EmailTo)
			}
			results[3] = res
		}()
	} else {
		results[3] = ChannelResult{Channel: "email", Enabled: false}
	}

	// 5. macOS Messages (iMessage) Relay
	if runtime.GOOS == "darwin" && strings.TrimSpace(cfg.IMessageTo) != "" && remoteAllowed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := SendIMessage(ctx, cfg.IMessageTo, msg)
			res := ChannelResult{Channel: "imessage", Enabled: true, OK: err == nil}
			if err != nil {
				res.Error = err.Error()
			} else {
				res.Detail = "sent via Messages.app to " + strings.TrimSpace(cfg.IMessageTo)
			}
			results[4] = res
		}()
	} else {
		results[4] = ChannelResult{Channel: "imessage", Enabled: false}
	}

	wg.Wait()
	report.Channels = results
	return report
}

func escapeAppleScript(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxLen {
		return string(r)
	}
	return string(r[:maxLen]) + "…"
}

// SendDesktop displays a native OS notification banner (macOS / Windows / Linux).
func SendDesktop(ctx context.Context, msg Message, webUIURL string) error {
	title := "KardFi · " + msg.Sender
	subtitle := msg.CardLabel
	if msg.OTP != "" {
		if subtitle != "" {
			subtitle = fmt.Sprintf("验证码 %s · %s", msg.OTP, subtitle)
		} else {
			subtitle = fmt.Sprintf("验证码 %s（已复制）", msg.OTP)
		}
	}
	body := truncateRunes(msg.Content, 180)

	switch runtime.GOOS {
	case "darwin":
		if bin, err := exec.LookPath("terminal-notifier"); err == nil && bin != "" {
			args := []string{"-title", title, "-message", body, "-sound", "Glass", "-group", "kardfi-sms"}
			if subtitle != "" {
				args = append(args, "-subtitle", subtitle)
			}
			if webUIURL != "" {
				args = append(args, "-open", webUIURL)
			}
			out, err := exec.CommandContext(ctx, bin, args...).CombinedOutput()
			if err == nil {
				return nil
			}
			_ = out
		}
		script := fmt.Sprintf(`display notification "%s" with title "%s"`, escapeAppleScript(body), escapeAppleScript(title))
		if subtitle != "" {
			script += fmt.Sprintf(` subtitle "%s"`, escapeAppleScript(subtitle))
		}
		script += ` sound name "Glass"`
		out, err := exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
		if err != nil {
			return fmt.Errorf("osascript notification failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil

	case "windows":
		psTitle := strings.ReplaceAll(title, "'", "''")
		psBody := strings.ReplaceAll(body, "'", "''")
		if subtitle != "" {
			psBody = strings.ReplaceAll(subtitle, "'", "''") + " - " + psBody
		}
		ps := fmt.Sprintf(`[void][System.Reflection.Assembly]::LoadWithPartialName('System.Windows.Forms'); $n=New-Object System.Windows.Forms.NotifyIcon; $n.Icon=[System.Drawing.SystemIcons]::Information; $n.BalloonTipTitle='%s'; $n.BalloonTipText='%s'; $n.Visible=$true; $n.ShowBalloonTip(5000); Start-Sleep -Milliseconds 300; $n.Dispose()`, psTitle, psBody)
		out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", ps).CombinedOutput()
		if err != nil {
			return fmt.Errorf("windows notification failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil

	default:
		bin, err := exec.LookPath("notify-send")
		if err != nil {
			return fmt.Errorf("notify-send not installed")
		}
		text := body
		if subtitle != "" {
			text = subtitle + "\n" + body
		}
		out, err := exec.CommandContext(ctx, bin, "-a", "KardFi", title, text).CombinedOutput()
		if err != nil {
			return fmt.Errorf("notify-send failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		return nil
	}
}

// CopyClipboard writes text into the OS clipboard (on macOS, Apple Universal Clipboard syncs it to iPhone).
func CopyClipboard(ctx context.Context, text string) error {
	if text == "" {
		return nil
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "pbcopy")
	case "windows":
		cmd = exec.CommandContext(ctx, "clip")
	default:
		if bin, err := exec.LookPath("wl-copy"); err == nil {
			cmd = exec.CommandContext(ctx, bin)
		} else if bin, err := exec.LookPath("xclip"); err == nil {
			cmd = exec.CommandContext(ctx, bin, "-selection", "clipboard")
		} else if bin, err := exec.LookPath("xsel"); err == nil {
			cmd = exec.CommandContext(ctx, bin, "--clipboard", "--input")
		} else {
			return fmt.Errorf("no clipboard tool found (wl-copy/xclip/xsel)")
		}
	}
	cmd.Stdin = strings.NewReader(text)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("clipboard copy failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ParseBarkEndpoint extracts the Bark /push endpoint URL and device_key from a user-provided Bark URL.
// Accepts e.g. "https://api.day.app/AbCdEf123", "https://bark.example.com/AbCdEf123/", or "https://api.day.app/push?device_key=AbCdEf123".
func ParseBarkEndpoint(raw string) (pushURL, deviceKey string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", fmt.Errorf("empty bark url")
	}
	if !strings.Contains(raw, "://") {
		// Allow pasting just a Bark device key directly -> default to official api.day.app
		if !strings.Contains(raw, "/") && !strings.Contains(raw, ".") {
			return "https://api.day.app/push", raw, nil
		}
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("invalid bark url: %q", raw)
	}
	if dk := strings.TrimSpace(u.Query().Get("device_key")); dk != "" {
		base := *u
		base.RawQuery = ""
		base.Fragment = ""
		if !strings.HasSuffix(base.Path, "/push") {
			base.Path = strings.TrimRight(base.Path, "/") + "/push"
		}
		return base.String(), dk, nil
	}
	segs := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(segs) == 0 || segs[0] == "" {
		return "", "", fmt.Errorf("missing device key in bark url (expected https://api.day.app/<your_key>)")
	}
	deviceKey = segs[len(segs)-1]
	prefix := ""
	if len(segs) > 1 {
		prefix = "/" + strings.Join(segs[:len(segs)-1], "/")
	}
	base := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   prefix + "/push",
	}
	return base.String(), deviceKey, nil
}

// SendBark pushes an instant time-sensitive iOS notification with 1-tap OTP copy via Bark.
func (d *Dispatcher) SendBark(ctx context.Context, barkURL string, msg Message) error {
	pushURL, deviceKey, err := ParseBarkEndpoint(barkURL)
	if err != nil {
		return err
	}
	title := msg.Sender
	if msg.OTP != "" {
		title = fmt.Sprintf("验证码 %s · %s", msg.OTP, msg.Sender)
	}
	copyVal := msg.Content
	if msg.OTP != "" {
		copyVal = msg.OTP
	}
	payload := map[string]any{
		"device_key": deviceKey,
		"title":      title,
		"body":       msg.Content,
		"copy":       copyVal,
		"autoCopy":   "1",
		"level":      "timeSensitive",
		"group":      "KardFi",
		"sound":      "minuet",
		"isArchive":  "1",
	}
	if msg.CardLabel != "" {
		payload["subtitle"] = msg.CardLabel
	}
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pushURL, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := d.httpCli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("bark HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	var barkResp struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if json.Unmarshal(respBody, &barkResp) == nil && barkResp.Code != 0 && barkResp.Code != 200 {
		return fmt.Errorf("bark error %d: %s", barkResp.Code, barkResp.Message)
	}
	return nil
}

// FormatAutoFillEmail builds an RFC 5322 email formatted to trigger Apple iOS "From Mail" 1-tap OTP AutoFill.
func FormatAutoFillEmail(from, to string, msg Message) []byte {
	var subject string
	var body strings.Builder
	if msg.OTP != "" {
		subject = fmt.Sprintf("[KardFi] %s Verification Code: %s", msg.Sender, msg.OTP)
		fmt.Fprintf(&body, "Your verification code is %s.\r\n\r\n", msg.OTP)
	} else {
		subject = fmt.Sprintf("[KardFi] SMS from %s", msg.Sender)
	}
	fmt.Fprintf(&body, "Sender: %s\r\n", msg.Sender)
	if msg.CardLabel != "" {
		fmt.Fprintf(&body, "Card: %s\r\n", msg.CardLabel)
	}
	fmt.Fprintf(&body, "Time: %s\r\n\r\n", msg.At)
	body.WriteString("Original SMS:\r\n")
	body.WriteString(strings.ReplaceAll(strings.ReplaceAll(msg.Content, "\r\n", "\n"), "\n", "\r\n"))
	body.WriteString("\r\n")

	var raw strings.Builder
	fmt.Fprintf(&raw, "From: %s\r\n", from)
	fmt.Fprintf(&raw, "To: %s\r\n", to)
	fmt.Fprintf(&raw, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&raw, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	raw.WriteString("MIME-Version: 1.0\r\n")
	raw.WriteString("Content-Type: text/plain; charset=UTF-8\r\n")
	raw.WriteString("Content-Transfer-Encoding: 8bit\r\n")
	raw.WriteString("\r\n")
	raw.WriteString(body.String())
	return []byte(raw.String())
}

// SendEmail delivers an SMS/OTP via pure-Go SMTP (supports both implicit TLS :465 and STARTTLS :587).
func SendEmail(ctx context.Context, cfg Config, msg Message) error {
	hostPort := strings.TrimSpace(cfg.SMTPHost)
	if !strings.Contains(hostPort, ":") {
		hostPort += ":587"
	}
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return fmt.Errorf("invalid smtp_host %q: %w", cfg.SMTPHost, err)
	}
	user := strings.TrimSpace(cfg.SMTPUser)
	from := strings.TrimSpace(cfg.SMTPFrom)
	if from == "" {
		from = user
	}
	to := strings.TrimSpace(cfg.EmailTo)
	if from == "" {
		return fmt.Errorf("smtp_user or smtp_from is required")
	}
	if to == "" {
		return fmt.Errorf("email_to is required")
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}

	var client *smtp.Client
	if port == "465" {
		conn, err := tls.DialWithDialer(dialer, "tcp", hostPort, tlsCfg)
		if err != nil {
			return fmt.Errorf("smtp tls dial failed: %w", err)
		}
		client, err = smtp.NewClient(conn, host)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client init failed: %w", err)
		}
	} else {
		conn, err := dialer.DialContext(ctx, "tcp", hostPort)
		if err != nil {
			return fmt.Errorf("smtp dial failed: %w", err)
		}
		client, err = smtp.NewClient(conn, host)
		if err != nil {
			_ = conn.Close()
			return fmt.Errorf("smtp client init failed: %w", err)
		}
		if ok, _ := client.Extension("STARTTLS"); ok {
			if err := client.StartTLS(tlsCfg); err != nil {
				_ = client.Close()
				return fmt.Errorf("smtp starttls failed: %w", err)
			}
		}
	}
	defer client.Close()

	if user != "" && cfg.SMTPPass != "" {
		auth := smtp.PlainAuth("", user, cfg.SMTPPass, host)
		if err := client.Auth(auth); err != nil {
			return fmt.Errorf("smtp auth failed: %w", err)
		}
	}
	if err := client.Mail(from); err != nil {
		return fmt.Errorf("smtp MAIL FROM failed: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("smtp RCPT TO failed: %w", err)
	}
	w, err := client.Data()
	if err != nil {
		return fmt.Errorf("smtp DATA failed: %w", err)
	}
	if _, err := w.Write(FormatAutoFillEmail(from, to, msg)); err != nil {
		_ = w.Close()
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	_ = client.Quit()
	return nil
}

// SendIMessage sends the full SMS/OTP via macOS Messages.app.
// When Mac uses a different Apple ID from the receiving iPhone, iPhone receives it as a
// genuine incoming iMessage and triggers native iOS "From Messages" 1-tap keyboard OTP AutoFill.
func SendIMessage(ctx context.Context, recipient string, msg Message) error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("iMessage relay is only supported on macOS")
	}
	recipient = strings.TrimSpace(recipient)
	if recipient == "" {
		return fmt.Errorf("empty iMessage recipient")
	}
	var text strings.Builder
	if msg.OTP != "" {
		fmt.Fprintf(&text, "【KardFi】验证码 %s\n", msg.OTP)
	} else {
		text.WriteString("【KardFi 短信转发】\n")
	}
	fmt.Fprintf(&text, "发件人: %s\n", msg.Sender)
	if msg.CardLabel != "" {
		fmt.Fprintf(&text, "卡片: %s\n", msg.CardLabel)
	}
	if msg.At != "" {
		fmt.Fprintf(&text, "时间: %s\n", msg.At)
	}
	text.WriteString("\n")
	text.WriteString(msg.Content)

	script := `on run argv
	set targetHandle to item 1 of argv
	set msgText to item 2 of argv
	tell application "Messages"
		set targetService to missing value
		repeat with a in accounts
			try
				if (service type of a) is iMessage and (enabled of a) is true then
					set targetService to a
					exit repeat
				end if
			end try
		end repeat
		if targetService is missing value then
			error "No enabled iMessage account found in Messages.app"
		end if
		set targetBuddy to participant targetHandle of targetService
		send msgText to targetBuddy
	end tell
end run`
	out, err := exec.CommandContext(ctx, "osascript", "-e", script, recipient, text.String()).CombinedOutput()
	if err != nil {
		return fmt.Errorf("iMessage send failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (d *Dispatcher) postBridge(ctx context.Context, baseURL, token, path string, payload any) error {
	b, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	if strings.TrimSpace(token) != "" {
		req.Header.Set("X-KardFi-Token", strings.TrimSpace(token))
	}
	cli := d.httpCli
	if cli == nil {
		cli = &http.Client{Timeout: 8 * time.Second}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return fmt.Errorf("android bridge %s HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

func (d *Dispatcher) sendAndroidNotify(ctx context.Context, baseURL, token string, msg Message) error {
	return d.postBridge(ctx, baseURL, token, "/notify", map[string]any{
		"sender":     msg.Sender,
		"card_label": msg.CardLabel,
		"content":    msg.Content,
		"otp":        msg.OTP,
		"at":         msg.At,
	})
}

func (d *Dispatcher) sendAndroidClipboard(ctx context.Context, baseURL, token, text string) error {
	return d.postBridge(ctx, baseURL, token, "/clipboard", map[string]any{
		"text": text,
	})
}
