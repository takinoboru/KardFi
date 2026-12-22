package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/takinoboru/KardFi/internal/diag"
	"github.com/takinoboru/KardFi/internal/lpac"
	"github.com/takinoboru/KardFi/internal/mcp"
	"github.com/takinoboru/KardFi/internal/notify"
	"github.com/takinoboru/KardFi/internal/pcsc"
	"github.com/takinoboru/KardFi/internal/qr"
	"github.com/takinoboru/KardFi/internal/store"
	"github.com/takinoboru/KardFi/internal/stt"
	"github.com/takinoboru/KardFi/internal/ts43"
	mobilecore "proletarius.local/core"
)

//go:embed web/*
var webFS embed.FS

const appVersion = "0.5.3"

type LogEntry struct {
	Time    string `json:"time"`
	Level   string `json:"level"`
	Message string `json:"message"`
}

type Server struct {
	mu                 sync.Mutex
	store              *store.Store
	calls              *CallHub
	notifier           *notify.Dispatcher
	webUIURL           string
	androidBridgeURL   string
	androidBridgeToken string
	pcscMgr            *pcsc.Manager
	engine      *mobilecore.Engine
	generation  int64
	readerName  string
	activeICCID string
	activeCard  map[string]any
	status      map[string]any
	lastError       string
	connecting      bool
	userStopped     bool
	lastReader      string
	lastProxy       string
	lastEPDG        string
	reconnectAttempts int
	reconnectTimer    *time.Timer
	logs            []LogEntry
	lastEntitlement *ts43.CheckResult

	sseMu   sync.Mutex
	clients map[chan string]struct{}
}

func NewServer(st *store.Store) *Server {
	s := &Server{
		store:    st,
		webUIURL: "http://127.0.0.1:8765",
		status: map[string]any{
			"phase":           "idle",
			"registered":      false,
			"messaging_ready": false,
			"call_ready":      false,
		},
		activeCard: map[string]any{},
		clients:    map[chan string]struct{}{},
	}
	s.calls = NewCallHub(s)
	s.notifier = notify.NewDispatcher(s.notifyConfig, s.addLog)
	return s
}

func (s *Server) notifyConfig() notify.Config {
	st := s.store.GetSettings()
	s.mu.Lock()
	webURL := s.webUIURL
	bridgeURL := s.androidBridgeURL
	bridgeTok := s.androidBridgeToken
	s.mu.Unlock()
	return notify.Config{
		DesktopEnabled:     !st.NotifyDisableDesktop,
		AutoCopyOTP:        !st.NotifyDisableAutoCopy,
		OTPOnlyForRemote:   st.NotifyOTPOnly,
		BarkURL:            st.BarkURL,
		EmailTo:            st.EmailTo,
		SMTPHost:           st.SMTPHost,
		SMTPUser:         st.SMTPUser,
		SMTPPass:           st.SMTPPass,
		SMTPFrom:           st.SMTPFrom,
		IMessageTo:         st.IMessageTo,
		WebUIURL:           webURL,
		AndroidBridgeURL:   bridgeURL,
		AndroidBridgeToken: bridgeTok,
	}
}

func (s *Server) cardLabel(iccid string) string {
	if c, ok := s.store.GetCard(iccid); ok {
		parts := []string{}
		if strings.TrimSpace(c.Alias) != "" {
			parts = append(parts, strings.TrimSpace(c.Alias))
		} else if strings.TrimSpace(c.SPN) != "" {
			parts = append(parts, strings.TrimSpace(c.SPN))
		} else if strings.TrimSpace(c.Carrier) != "" {
			parts = append(parts, strings.TrimSpace(c.Carrier))
		}
		if strings.TrimSpace(c.MSISDN) != "" {
			parts = append(parts, strings.TrimSpace(c.MSISDN))
		}
		if len(parts) > 0 {
			return strings.Join(parts, " · ")
		}
	}
	if len(iccid) > 6 {
		return "SIM …" + iccid[len(iccid)-6:]
	}
	return iccid
}

func (s *Server) addLog(level, msg string) {
	entry := LogEntry{
		Time:    time.Now().Format("15:04:05"),
		Level:   level,
		Message: msg,
	}
	s.mu.Lock()
	s.logs = append(s.logs, entry)
	if len(s.logs) > 250 {
		s.logs = s.logs[len(s.logs)-250:]
	}
	s.mu.Unlock()
	s.broadcast("log", entry)
}

func (s *Server) broadcast(eventName string, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	frame := fmt.Sprintf("event: %s\ndata: %s\n\n", eventName, string(b))
	s.sseMu.Lock()
	for ch := range s.clients {
		select {
		case ch <- frame:
		default:
		}
	}
	s.sseMu.Unlock()
}

func (s *Server) snapshot() map[string]any {
	readers, _ := pcsc.ListReaders()
	settings := s.store.GetSettings()
	lpacBin := lpac.EngineLabel(settings.LpacPath)

	s.mu.Lock()
	statusCopy := map[string]any{}
	for k, v := range s.status {
		statusCopy[k] = v
	}
	cardCopy := map[string]any{}
	for k, v := range s.activeCard {
		cardCopy[k] = v
	}
	logsCopy := make([]LogEntry, len(s.logs))
	copy(logsCopy, s.logs)
	readerName := s.readerName
	activeICCID := s.activeICCID
	lastError := s.lastError
	connecting := s.connecting
	entitlementMeta := s.lookupEntitlementMetaLocked()
	lastEntitlement := s.lastEntitlement
	s.mu.Unlock()

	exePath, _ := os.Executable()
	return map[string]any{
		"version":          appVersion,
		"os":               runtime.GOOS,
		"arch":             runtime.GOARCH,
		"executable_path":  exePath,
		"readers":          readers,
		"active_reader":    readerName,
		"active_iccid":     activeICCID,
		"status":           statusCopy,
		"card":             cardCopy,
		"cards":            s.store.ListCards(),
		"messages":         s.store.MergedMessages("__ALL__"),
		"calls":            s.store.ListCalls("__ALL__"),
		"stt_status":       stt.Inspect(s.sttConfig()),
		"entitlement_meta": entitlementMeta,
		"entitlement_last": lastEntitlement,
		"settings":         settings,
		"lpac_available": lpacBin != "",
		"lpac_bin":       lpacBin,
		"last_error":     lastError,
		"connecting":     connecting,
		"logs":           logsCopy,
	}
}

func (s *Server) broadcastState() {
	s.broadcast("state", s.snapshot())
}

// engineHost bridges mobilecore callbacks to KardFi's native PC/SC manager and store.
type engineHost struct {
	server *Server
	mgr    *pcsc.Manager
	gen    int64
}

func (h *engineHost) ExchangeAPDUs(requestJSON string) (string, error) {
	return h.mgr.ExchangeBatchJSON(requestJSON)
}

func (h *engineHost) OnEvent(eventJSON string) {
	var m map[string]any
	if json.Unmarshal([]byte(eventJSON), &m) != nil {
		return
	}
	if evType, _ := m["type"].(string); evType != "status" {
		return
	}
	h.server.mu.Lock()
	if h.gen != h.server.generation {
		h.server.mu.Unlock()
		return
	}
	prevPhase, _ := h.server.status["phase"].(string)
	prevReg, _ := h.server.status["registered"].(bool)
	h.server.status = m
	if errStr, ok := m["error"].(string); ok && errStr != "" {
		h.server.lastError = errStr
	} else if reg, _ := m["registered"].(bool); reg {
		h.server.lastError = ""
		h.server.connecting = false
		h.server.reconnectAttempts = 0
		if h.server.reconnectTimer != nil {
			h.server.reconnectTimer.Stop()
			h.server.reconnectTimer = nil
		}
	}
	newPhase, _ := m["phase"].(string)
	newReg, _ := m["registered"].(bool)
	isTerminal, _ := m["terminal"].(bool)
	if isTerminal || newPhase == "failed" || newPhase == "stopped" || newPhase == "ready" {
		h.server.connecting = false
	}
	errStr, _ := m["error"].(string)
	shouldScheduleReconnect := isTerminal && newPhase == "failed" && !h.server.userStopped && isAutoReconnectableError(errStr)
	var reconnectDelay time.Duration
	var reconnectAttempt int
	if shouldScheduleReconnect {
		if h.server.reconnectTimer != nil {
			h.server.reconnectTimer.Stop()
		}
		h.server.reconnectAttempts++
		reconnectAttempt = h.server.reconnectAttempts
		reconnectDelay = reconnectBackoff(reconnectAttempt)
		expectedGen := h.gen
		h.server.reconnectTimer = time.AfterFunc(reconnectDelay, func() {
			h.server.mu.Lock()
			if h.server.userStopped || h.server.generation != expectedGen || h.server.connecting {
				h.server.mu.Unlock()
				return
			}
			if reg, _ := h.server.status["registered"].(bool); reg {
				h.server.mu.Unlock()
				return
			}
			reader, proxy, epdg := h.server.lastReader, h.server.lastProxy, h.server.lastEPDG
			h.server.reconnectTimer = nil
			h.server.mu.Unlock()
			_ = h.server.Connect(reader, proxy, epdg)
		})
	}
	msisdn, _ := m["msisdn"].(string)
	carrier, _ := m["carrier"].(string)
	epdg, _ := m["epdg"].(string)
	iccid := h.server.activeICCID
	h.server.mu.Unlock()

	if shouldScheduleReconnect {
		h.server.addLog("info", fmt.Sprintf("检测到连接中断，将在 %s 后自动重连（第 %d 次后台保活重连）...", reconnectDelay, reconnectAttempt))
	}

	if iccid != "" && (msisdn != "" || carrier != "" || epdg != "") {
		h.server.store.UpsertCard(store.CardProfile{
			ICCID:   iccid,
			MSISDN:  msisdn,
			Carrier: carrier,
			EPDG:    epdg,
		})
	}

	h.server.calls.ObserveStatus(iccid, m)

	if newPhase != prevPhase || newReg != prevReg {
		msg := fmt.Sprintf("VoWiFi 状态: phase=%s registered=%v", newPhase, newReg)
		if msisdn != "" {
			msg += " msisdn=" + msisdn
		}
		if carrier != "" {
			msg += " carrier=" + carrier
		}
		if errStr, ok := m["error"].(string); ok && errStr != "" {
			msg += " error=" + errStr
		}
		h.server.addLog("info", msg)
	}
	h.server.broadcastState()
}

func (h *engineHost) StoreSMS(eventJSON string) error {
	var rec store.RawSMSRecord
	if err := json.Unmarshal([]byte(eventJSON), &rec); err != nil {
		return err
	}
	h.server.mu.Lock()
	iccid := h.server.activeICCID
	h.server.mu.Unlock()

	rec.Direction = "inbound"
	if err := h.server.store.AppendSMS(iccid, rec, true); err != nil {
		h.server.addLog("error", "保存短信失败: "+err.Error())
		return err
	}
	h.server.addLog("sms", fmt.Sprintf("收到来自 %s 的短信 (%d/%d)", rec.Sender, max(rec.ConcatSequence, 1), max(rec.ConcatTotal, 1)))
	if h.server.notifier != nil {
		h.server.notifier.EnqueueRawSMS(
			iccid,
			h.server.cardLabel(iccid),
			rec.Sender,
			rec.Content,
			rec.At,
			rec.ConcatReference,
			rec.ConcatSequence,
			rec.ConcatTotal,
		)
	}
	h.server.broadcastState()
	return nil
}

func strVal(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return strings.TrimSpace(v)
}

func (s *Server) Connect(readerName, proxyOverride, epdgOverride string) error {
	_ = s.Disconnect()

	s.mu.Lock()
	s.userStopped = false
	s.lastReader = strings.TrimSpace(readerName)
	s.lastProxy = strings.TrimSpace(proxyOverride)
	s.lastEPDG = strings.TrimSpace(epdgOverride)
	if s.reconnectTimer != nil {
		s.reconnectTimer.Stop()
		s.reconnectTimer = nil
	}
	s.connecting = true
	s.lastError = ""
	s.generation++
	gen := s.generation
	s.status = map[string]any{
		"phase":           "sim",
		"registered":      false,
		"messaging_ready": false,
		"call_ready":      false,
	}
	s.mu.Unlock()
	s.addLog("info", "正在打开原生 PC/SC 读卡器...")
	s.broadcastState()

	mgr, err := pcsc.NewManager(readerName)
	if err != nil {
		s.failConnect(err.Error())
		return err
	}

	host := &engineHost{server: s, mgr: mgr, gen: gen}
	eng := mobilecore.NewEngine(host)

	readReq := fmt.Sprintf(`{"action":"readCard","generation":%d}`, gen)
	cardJSON, err := eng.Command(readReq)
	if err != nil {
		_ = mgr.Close()
		s.failConnect("读取 SIM 卡失败（请确认已插好 SIM 卡且未被 EasyLPAC/NekokoLPA 独占）: " + err.Error())
		return err
	}

	var cardWrap map[string]any
	if err := json.Unmarshal([]byte(cardJSON), &cardWrap); err != nil {
		_ = mgr.Close()
		s.failConnect("解析卡片信息失败: " + err.Error())
		return err
	}
	cfg := map[string]any{}
	if inner, ok := cardWrap["card"].(map[string]any); ok {
		for k, v := range inner {
			cfg[k] = v
		}
	} else {
		for k, v := range cardWrap {
			cfg[k] = v
		}
	}

	iccid := strVal(cfg, "iccid")
	mcc := strVal(cfg, "mcc")
	mnc := strVal(cfg, "mnc")
	derivedEPDG := diag.DeriveEPDG(mcc, mnc)

	// Upsert card info and apply saved per-card preferences (proxy / custom_epdg / imei)
	savedCard := s.store.UpsertCard(store.CardProfile{
		ICCID: iccid,
		IMSI:  strVal(cfg, "imsi"),
		MCC:   mcc,
		MNC:   mnc,
		GID1:  strVal(cfg, "gid1"),
		SPN:   strVal(cfg, "spn"),
		SMSC:  strVal(cfg, "smsc"),
		EPDG:  derivedEPDG,
	})

	useProxy := strings.TrimSpace(proxyOverride)
	if useProxy == "" {
		useProxy = savedCard.Proxy
	}
	useEPDG := strings.TrimSpace(epdgOverride)
	if useEPDG == "" {
		useEPDG = savedCard.CustomEPDG
	}
	if useProxy != "" {
		cfg["proxy"] = useProxy
	}
	if useEPDG != "" {
		cfg["epdg"] = useEPDG
	}
	if savedCard.IMEI != "" {
		cfg["imei"] = savedCard.IMEI
	}
	cfg["generation"] = gen
	cfgBytes, _ := json.Marshal(cfg)

	s.mu.Lock()
	s.pcscMgr = mgr
	s.engine = eng
	s.readerName = mgr.ReaderName()
	s.activeICCID = iccid
	s.activeCard = cfg
	s.mu.Unlock()

	s.addLog("info", fmt.Sprintf("读卡器 [%s] 读卡成功: ICCID=%s MCC/MNC=%s/%s，正在连接 VoWiFi...", mgr.ReaderName(), iccid, mcc, mnc))
	s.broadcastState()

	if err := eng.Start(string(cfgBytes)); err != nil {
		_ = s.Disconnect()
		s.failConnect("启动 VoWiFi 引擎失败: " + err.Error())
		return err
	}
	s.calls.StartWorkers(eng)
	return nil
}

func (s *Server) failConnect(msg string) {
	s.mu.Lock()
	s.connecting = false
	s.lastError = msg
	s.status = map[string]any{
		"phase":           "failed",
		"registered":      false,
		"messaging_ready": false,
		"call_ready":      false,
		"error":           msg,
	}
	s.mu.Unlock()
	s.addLog("error", msg)
	s.broadcastState()
}

func (s *Server) Disconnect() error {
	s.calls.StopWorkers()

	s.mu.Lock()
	s.userStopped = true
	if s.reconnectTimer != nil {
		s.reconnectTimer.Stop()
		s.reconnectTimer = nil
	}
	eng := s.engine
	mgr := s.pcscMgr
	s.engine = nil
	s.pcscMgr = nil
	s.connecting = false
	s.mu.Unlock()

	if eng != nil {
		s.addLog("info", "正在断开 VoWiFi 并释放 PC/SC 读卡器...")
		_ = eng.Stop()
	}
	if mgr != nil {
		_ = mgr.Close()
	}

	s.mu.Lock()
	s.status = map[string]any{
		"phase":           "stopped",
		"registered":      false,
		"messaging_ready": false,
		"call_ready":      false,
	}
	s.mu.Unlock()
	s.broadcastState()
	return nil
}

func (s *Server) SendSMS(recipient, text string) (map[string]any, error) {
	recipient = strings.TrimSpace(recipient)
	text = strings.TrimSpace(text)
	if recipient == "" || text == "" {
		return nil, fmt.Errorf("收件人和短信内容不能为空")
	}

	s.mu.Lock()
	eng := s.engine
	gen := s.generation
	iccid := s.activeICCID
	s.mu.Unlock()
	if eng == nil {
		return nil, fmt.Errorf("VoWiFi 未连接")
	}

	reqMap := map[string]any{
		"action":     "sms",
		"generation": gen,
		"recipient":  recipient,
		"text":       text,
	}
	b, _ := json.Marshal(reqMap)
	respStr, err := eng.Command(string(b))
	if err != nil {
		s.addLog("error", fmt.Sprintf("发送短信到 %s 失败: %v", recipient, err))
		return nil, err
	}

	var resp map[string]any
	_ = json.Unmarshal([]byte(respStr), &resp)
	msgID, _ := resp["message_id"].(string)
	state, _ := resp["state"].(string)

	_ = s.store.AppendSMS(iccid, store.RawSMSRecord{
		Type:      "sms",
		Direction: "outbound",
		MessageID: msgID,
		Sender:    recipient,
		Content:   text,
		At:        time.Now().UTC().Format(time.RFC3339),
		Status:    state,
	}, false)
	s.addLog("sms", fmt.Sprintf("已发送短信到 %s (state=%s)", recipient, state))
	s.broadcastState()
	return resp, nil
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func defaultDataDir() string {
	// If ./data already exists (dev / portable mode), keep using it.
	if st, err := os.Stat("./data"); err == nil && st.IsDir() {
		return "./data"
	}
	if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
		return cfgDir + string(os.PathSeparator) + "KardFi"
	}
	return "./data"
}

func isAlreadyRunning(addr string) bool {
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get("http://" + addr + "/api/state")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == 200
}

func configureFallbackDNS(dnsCSV string) {
	dnsCSV = strings.TrimSpace(dnsCSV)
	if dnsCSV == "" {
		if _, err := os.Stat("/etc/resolv.conf"); err == nil {
			return
		}
		dnsCSV = strings.TrimSpace(os.Getenv("KARDFI_DNS"))
	}
	var servers []string
	for _, raw := range strings.Split(dnsCSV, ",") {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, _, err := net.SplitHostPort(s); err != nil {
			s = net.JoinHostPort(s, "53")
		}
		servers = append(servers, s)
	}
	if len(servers) == 0 {
		servers = []string{"223.5.5.5:53", "8.8.8.8:53", "1.1.1.1:53"}
	}
	net.DefaultResolver = &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			d := net.Dialer{Timeout: 4 * time.Second}
			var lastErr error
			for _, srv := range servers {
				conn, err := d.DialContext(ctx, network, srv)
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return d.DialContext(ctx, network, address)
		},
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8765", "HTTP listen address")
	dataDir := flag.String("data", "", "Directory for persistent card & SMS data (default: ./data if present, else OS app data dir)")
	readerFlag := flag.String("reader", "", "Optional PC/SC reader name")
	proxyFlag := flag.String("proxy", "", "Optional SOCKS5 proxy host:port")
	autoConnect := flag.Bool("auto-connect", true, "Automatically connect VoWiFi on startup")
	autoOpen := flag.Bool("open", true, "Open Web UI in default browser on startup")
	mcpMode := flag.Bool("mcp", false, "Run as a Model Context Protocol (MCP) stdio server bridging to a running KardFi instance")
	mcpURL := flag.String("mcp-url", "", "Target KardFi HTTP base URL for --mcp mode (default: http://<addr> or $KARDFI_URL)")
	apduBridge := flag.String("apdu-bridge", "", "Optional Android local HTTP APDU/notification bridge base URL")
	bridgeToken := flag.String("bridge-token", "", "Optional auth token for --apdu-bridge")
	dnsFlag := flag.String("dns", "", "Optional comma-separated DNS servers (used on Android where /etc/resolv.conf is absent)")
	flag.Parse()

	configureFallbackDNS(*dnsFlag)
	bridgeURLVal := strings.TrimSpace(*apduBridge)
	if bridgeURLVal == "" {
		bridgeURLVal = strings.TrimSpace(os.Getenv("KARDFI_APDU_BRIDGE"))
	}
	bridgeTokenVal := strings.TrimSpace(*bridgeToken)
	if bridgeTokenVal == "" {
		bridgeTokenVal = strings.TrimSpace(os.Getenv("KARDFI_BRIDGE_TOKEN"))
	}
	pcsc.ConfigureBridge(bridgeURLVal, bridgeTokenVal)

	if *mcpMode {
		target := strings.TrimSpace(*mcpURL)
		if target == "" {
			target = strings.TrimSpace(os.Getenv("KARDFI_URL"))
		}
		if target == "" {
			target = "http://" + *addr
		}
		if err := mcp.ServeStdioProxy(context.Background(), target, appVersion, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "KardFi MCP stdio error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	url := "http://" + *addr
	if isAlreadyRunning(*addr) {
		fmt.Printf("KardFi is already running at %s\n", url)
		if *autoOpen {
			openBrowser(url)
		}
		return
	}

	resolvedDataDir := strings.TrimSpace(*dataDir)
	if resolvedDataDir == "" {
		resolvedDataDir = defaultDataDir()
	}

	st, err := store.Open(resolvedDataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Failed to open data store: %v\n", err)
		os.Exit(1)
	}
	srv := NewServer(st)
	srv.webUIURL = url
	srv.androidBridgeURL = strings.TrimRight(bridgeURLVal, "/")
	srv.androidBridgeToken = bridgeTokenVal

	mux := http.NewServeMux()
	subWeb, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	mux.Handle("/", http.FileServer(http.FS(subWeb)))
	mux.Handle("/mcp", mcp.NewServer(&mcpBackend{srv: srv}))

	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, srv.snapshot())
	})

	mux.HandleFunc("/api/readers", func(w http.ResponseWriter, r *http.Request) {
		readers, err := pcsc.ListReaders()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"readers": readers})
	})

	mux.HandleFunc("/api/connect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			Reader string `json:"reader"`
			Proxy  string `json:"proxy"`
			EPDG   string `json:"epdg"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		go func() {
			_ = srv.Connect(body.Reader, body.Proxy, body.EPDG)
		}()
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/disconnect", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		_ = srv.Disconnect()
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		go func() {
			time.Sleep(250 * time.Millisecond)
			fmt.Println("[KardFi] Quit requested from Web UI, releasing PC/SC reader...")
			_ = srv.Disconnect()
			os.Exit(0)
		}()
	})

	mux.HandleFunc("/api/sms", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			Recipient string `json:"recipient"`
			Text      string `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		resp, err := srv.SendSMS(body.Recipient, body.Text)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "result": resp})
	})

	mux.HandleFunc("/api/call/dial", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			Peer string `json:"peer"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		res, err := srv.ExecuteCallCommand("dial", body.Peer, "")
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "status": res})
	})

	mux.HandleFunc("/api/call/answer", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		res, err := srv.ExecuteCallCommand("answer", "", "")
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "status": res})
	})

	mux.HandleFunc("/api/call/reject", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		res, err := srv.ExecuteCallCommand("reject", "", "")
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "status": res})
	})

	mux.HandleFunc("/api/call/hangup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		res, err := srv.ExecuteCallCommand("hangup", "", "")
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "status": res})
	})

	mux.HandleFunc("/api/call/dtmf", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			Digit string `json:"digit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		res, err := srv.ExecuteCallCommand("dtmf", "", body.Digit)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "status": res})
	})

	mux.HandleFunc("/api/call/audio", func(w http.ResponseWriter, r *http.Request) {
		srv.calls.ServeAudioStream(w, r)
	})

	mux.HandleFunc("/api/call/uplink", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		n := srv.calls.PushUplinkPCM(raw)
		writeJSON(w, 200, map[string]any{"ok": true, "frames": n})
	})

	mux.HandleFunc("/api/call/recordings/", func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/api/call/recordings/")
		full, ok := srv.store.RecordingPath(name)
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeFile(w, r, full)
	})

	mux.HandleFunc("/api/call/transcribe", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			ID            string `json:"id"`
			RecordingFile string `json:"recording_file"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		updated, res, err := srv.TranscribeCall(body.ID, body.RecordingFile)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "call": updated, "result": res})
	})

	mux.HandleFunc("/api/ussd/send", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			Command string `json:"command"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Command) == "" {
			writeJSON(w, 400, map[string]string{"error": "请输入 USSD 指令（如 *123#）"})
			return
		}
		res, err := srv.ExecuteUSSDCommand("ussd", "", body.Command)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "result": res})
	})

	mux.HandleFunc("/api/ussd/reply", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			SessionID string `json:"session_id"`
			Input     string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Input) == "" {
			writeJSON(w, 400, map[string]string{"error": "请输入菜单选项内容"})
			return
		}
		res, err := srv.ExecuteUSSDCommand("ussd_reply", body.SessionID, body.Input)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "result": res})
	})

	mux.HandleFunc("/api/ussd/cancel", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			SessionID string `json:"session_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, err := srv.ExecuteUSSDCommand("ussd_cancel", body.SessionID, "")
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/card/prefs", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			ICCID      string `json:"iccid"`
			Alias      string `json:"alias"`
			Proxy      string `json:"proxy"`
			CustomEPDG string `json:"custom_epdg"`
			IMEI       string `json:"imei"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ICCID) == "" {
			writeJSON(w, 400, map[string]string{"error": "iccid required"})
			return
		}
		updated := srv.store.UpdateCardPreferences(body.ICCID, body.Alias, body.Proxy, body.CustomEPDG, body.IMEI)
		srv.addLog("info", fmt.Sprintf("已保存卡片 %s 配置 (proxy=%q epdg=%q)", updated.ICCID, updated.Proxy, updated.CustomEPDG))
		srv.broadcastState()
		writeJSON(w, 200, map[string]any{"ok": true, "card": updated})
	})

	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body store.AppSettings
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		if err := srv.store.SaveSettings(body); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		srv.broadcastState()
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/notify/test", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		cfg := srv.notifyConfig()
		var body struct {
			Settings *store.AppSettings `json:"settings"`
			Sender   string             `json:"sender"`
			Content  string             `json:"content"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		if body.Settings != nil {
			st := *body.Settings
			cfg = notify.Config{
				DesktopEnabled:   !st.NotifyDisableDesktop,
				AutoCopyOTP:      !st.NotifyDisableAutoCopy,
				OTPOnlyForRemote: st.NotifyOTPOnly,
				BarkURL:          st.BarkURL,
				EmailTo:          st.EmailTo,
				SMTPHost:         st.SMTPHost,
				SMTPUser:         st.SMTPUser,
				SMTPPass:         st.SMTPPass,
				SMTPFrom:         st.SMTPFrom,
				IMessageTo:       st.IMessageTo,
				WebUIURL:         cfg.WebUIURL,
			}
		}
		sender := strings.TrimSpace(body.Sender)
		if sender == "" {
			sender = "KardFi Test"
		}
		content := strings.TrimSpace(body.Content)
		if content == "" {
			content = "Your KardFi verification code is 482916. Tap to copy or AutoFill on iPhone."
		}
		srv.mu.Lock()
		iccid := srv.activeICCID
		srv.mu.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		report := srv.notifier.Dispatch(ctx, cfg, notify.Message{
			ICCID:     iccid,
			CardLabel: srv.cardLabel(iccid),
			Sender:    sender,
			Content:   content,
			At:        time.Now().Format("2006-01-02 15:04:05"),
			IsTest:    true,
		})
		writeJSON(w, 200, map[string]any{"ok": true, "report": report})
	})

	mux.HandleFunc("/api/diagnose", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			EPDG  string `json:"epdg"`
			Proxy string `json:"proxy"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		epdgHost := strings.TrimSpace(body.EPDG)
		if epdgHost == "" {
			srv.mu.Lock()
			epdgHost, _ = srv.status["epdg"].(string)
			if epdgHost == "" {
				epdgHost = diag.DeriveEPDG(strVal(srv.activeCard, "mcc"), strVal(srv.activeCard, "mnc"))
			}
			srv.mu.Unlock()
		}
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		res := diag.Run(ctx, epdgHost, body.Proxy)
		writeJSON(w, 200, res)
	})

	mux.HandleFunc("/api/entitlement/check", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			EntitlementURL string `json:"entitlement_url"`
			Proxy          string `json:"proxy"`
			Reader         string `json:"reader"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		res, err := srv.CheckEntitlement(ctx, body.EntitlementURL, body.Proxy, body.Reader)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error(), "result": res})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "result": res})
	})

	mux.HandleFunc("/api/entitlement/websheet", func(w http.ResponseWriter, r *http.Request) {
		srv.ServeWebSheetLauncher(w, r)
	})

	mux.HandleFunc("/api/esim/profiles", func(w http.ResponseWriter, r *http.Request) {
		settings := srv.store.GetSettings()
		bin := lpac.EngineLabel(settings.LpacPath)
		reader := r.URL.Query().Get("reader")
		// Release active VoWiFi session cleanly if requested via ?release=1
		if r.URL.Query().Get("release") == "1" {
			_ = srv.Disconnect()
		}
		profiles, err := lpac.ListProfiles(bin, reader)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"profiles": profiles})
	})

	mux.HandleFunc("/api/esim/enable", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			Reader    string `json:"reader"`
			ICCID     string `json:"iccid"`
			Reconnect bool   `json:"reconnect"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.ICCID) == "" {
			writeJSON(w, 400, map[string]string{"error": "iccid required"})
			return
		}
		bin := lpac.EngineLabel(srv.store.GetSettings().LpacPath)
		_ = srv.Disconnect()
		if err := lpac.EnableProfile(bin, body.Reader, body.ICCID); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		srv.addLog("info", "已切换 eSIM 到 ICCID="+body.ICCID)
		if body.Reconnect {
			go func() {
				time.Sleep(800 * time.Millisecond)
				_ = srv.Connect(body.Reader, "", "")
			}()
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/esim/download", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var body struct {
			Reader         string `json:"reader"`
			ActivationCode string `json:"activation_code"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid json"})
			return
		}
		bin := lpac.EngineLabel(srv.store.GetSettings().LpacPath)
		_ = srv.Disconnect()
		if err := lpac.DownloadProfile(bin, body.Reader, body.ActivationCode); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		srv.addLog("info", "eSIM 下载写入成功！")
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("/api/qr/decode", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, 405, map[string]string{"error": "POST required"})
			return
		}
		var imgBytes []byte
		ct := strings.ToLower(r.Header.Get("Content-Type"))
		if strings.HasPrefix(ct, "multipart/form-data") {
			if err := r.ParseMultipartForm(12 << 20); err != nil {
				writeJSON(w, 400, map[string]string{"error": "invalid multipart form: " + err.Error()})
				return
			}
			f, _, err := r.FormFile("file")
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": "missing file field"})
				return
			}
			defer f.Close()
			imgBytes, err = io.ReadAll(io.LimitReader(f, 10<<20))
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
		} else {
			var err error
			imgBytes, err = io.ReadAll(io.LimitReader(r.Body, 10<<20))
			if err != nil {
				writeJSON(w, 400, map[string]string{"error": err.Error()})
				return
			}
		}
		res, err := qr.DecodeImageBytes(imgBytes)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "result": res})
	})

	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "SSE unsupported", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		ch := make(chan string, 32)
		srv.sseMu.Lock()
		srv.clients[ch] = struct{}{}
		srv.sseMu.Unlock()
		defer func() {
			srv.sseMu.Lock()
			delete(srv.clients, ch)
			srv.sseMu.Unlock()
		}()

		if b, err := json.Marshal(srv.snapshot()); err == nil {
			fmt.Fprintf(w, "event: state\ndata: %s\n\n", string(b))
			flusher.Flush()
		}

		keepalive := time.NewTicker(20 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case msg := <-ch:
				fmt.Fprint(w, msg)
				flusher.Flush()
			case <-keepalive.C:
				fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
			}
		}
	})

	httpSrv := &http.Server{
		Addr:    *addr,
		Handler: mux,
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		fmt.Println("\n[KardFi] Shutting down and releasing PC/SC reader...")
		_ = srv.Disconnect()
		_ = httpSrv.Close()
		os.Exit(0)
	}()

	if *autoConnect {
		go func() {
			_ = srv.Connect(*readerFlag, *proxyFlag, "")
		}()
	}

	if *autoOpen {
		go func() {
			time.Sleep(600 * time.Millisecond)
			openBrowser(url)
		}()
	}

	fmt.Printf("KardFi v%s (%s/%s) running at %s (data: %s)\n", appVersion, runtime.GOOS, runtime.GOARCH, url, resolvedDataDir)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "HTTP server error: %v\n", err)
		os.Exit(1)
	}
}
