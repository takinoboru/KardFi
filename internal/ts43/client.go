package ts43

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/proxy"
)

// CheckRequest configures a GSMA TS.43 VoWiFi (ap2004) entitlement check.
type CheckRequest struct {
	EntitlementURL string
	IMSI           string
	MCC            string
	MNC            string
	IMEI           string
	AppID          string // default "ap2004" (VoWiFi)
	Proxy          string // optional SOCKS5 host:port
	Auth           USIMAuthenticator
}

// CheckResult is the structured GSMA TS.43 entitlement & E911 WebSheet outcome.
type CheckResult struct {
	CheckedAt           string `json:"checked_at"`
	Endpoint            string `json:"endpoint"`
	AppID               string `json:"app_id"`
	HTTPStatus          int    `json:"http_status"`
	AKARounds           int    `json:"aka_rounds"`
	EntitlementStatus   int    `json:"entitlement_status"`
	EntitlementLabel    string `json:"entitlement_label"`
	ProvStatus          int    `json:"prov_status"`
	ProvLabel           string `json:"prov_label"`
	TCStatus            int    `json:"tc_status"`
	TCLabel             string `json:"tc_label"`
	AddrStatus          int    `json:"addr_status"`
	AddrLabel           string `json:"addr_label"`
	NeedsWebSheet       bool   `json:"needs_websheet"`
	ServiceFlowURL      string `json:"service_flow_url,omitempty"`
	ServiceFlowUserData string `json:"service_flow_user_data,omitempty"`
	TokenPresent        bool   `json:"token_present"`
	Validity            int    `json:"validity,omitempty"`
	Message             string `json:"message,omitempty"`
	Summary             string `json:"summary"`
	RawPreview          string `json:"raw_preview,omitempty"`
}

// ValidatePublicHTTPSURL enforces that a carrier entitlement or WebSheet URL is a public HTTPS endpoint.
func ValidatePublicHTTPSURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return errors.New("URL 不能为空")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("无效 URL: %w", err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return errors.New("仅允许 HTTPS 协议的运营商地址")
	}
	if u.Host == "" || u.User != nil {
		return errors.New("URL 缺少有效主机名或包含不允许的用户信息")
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errors.New("拒绝访问本机/内网域名")
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() {
			return errors.New("拒绝访问回环或私网 IP 地址")
		}
	}
	return nil
}

// Check executes a full GSMA TS.43 EAP-AKA VoWiFi entitlement & E911 check.
func Check(ctx context.Context, req CheckRequest) (*CheckResult, error) {
	endpoint := strings.TrimSpace(req.EntitlementURL)
	if err := ValidatePublicHTTPSURL(endpoint); err != nil {
		return nil, fmt.Errorf("Entitlement URL 校验失败: %w", err)
	}
	imsi := strings.TrimSpace(req.IMSI)
	if imsi == "" {
		return nil, errors.New("缺少 SIM 卡 IMSI，请先连接或读取 SIM 卡")
	}
	appID := strings.TrimSpace(req.AppID)
	if appID == "" {
		appID = "ap2004"
	}
	imei := strings.TrimSpace(req.IMEI)
	if imei == "" {
		imei = "353915100000019"
	}
	mcc := strings.TrimSpace(req.MCC)
	mnc := strings.TrimSpace(req.MNC)
	if len(mnc) == 2 {
		mnc = "0" + mnc
	}
	eapIdentity := fmt.Sprintf("0%s@nai.epc.mnc%s.mcc%s.3gppnetwork.org", imsi, mnc, mcc)

	client, err := newHTTPClient(req.Proxy)
	if err != nil {
		return nil, err
	}

	params := url.Values{}
	params.Set("vers", "0")
	params.Set("entitlement_version", "2.0")
	params.Set("terminal_id", imei)
	params.Set("terminal_vendor", "Apple")
	params.Set("terminal_model", "iPhone15,2")
	params.Set("terminal_sw_version", "18.0")
	params.Set("app", appID)
	params.Set("IMSI", imsi)
	params.Set("EAP_ID", eapIdentity)

	res := &CheckResult{
		CheckedAt:         time.Now().UTC().Format(time.RFC3339),
		Endpoint:          endpoint,
		AppID:             appID,
		EntitlementStatus: -1,
		ProvStatus:        -1,
		TCStatus:          -1,
		AddrStatus:        -1,
	}

	usePostJSON := false
	statusCode, bodyBytes, err := doTS43GET(ctx, client, endpoint, params)
	if err != nil {
		return nil, fmt.Errorf("连接运营商 Entitlement 服务器失败: %w", err)
	}
	// Some TS.43 servers require POST JSON instead of GET query parameters.
	if statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusBadRequest {
		postBody := map[string]any{
			"vers":                "0",
			"entitlement_version": "2.0",
			"terminal_id":         imei,
			"terminal_vendor":     "Apple",
			"terminal_model":      "iPhone15,2",
			"terminal_sw_version": "18.0",
			"app":                 appID,
			"IMSI":                imsi,
			"EAP_ID":              eapIdentity,
		}
		if sc2, b2, err2 := doTS43POST(ctx, client, endpoint, postBody); err2 == nil && sc2 >= 200 && sc2 < 400 {
			statusCode, bodyBytes = sc2, b2
			usePostJSON = true
		}
	}

	// Execute up to 3 EAP-AKA challenge-response rounds (supports AUTS resync).
	for round := 0; round < 3; round++ {
		res.HTTPStatus = statusCode
		if statusCode < 200 || statusCode >= 300 {
			res.RawPreview = truncatePreview(bodyBytes)
			return res, fmt.Errorf("运营商 Entitlement 服务器返回 HTTP %d: %s", statusCode, res.RawPreview)
		}

		eapB64 := extractEAPRelayPacket(bodyBytes)
		if eapB64 == "" {
			break
		}
		if req.Auth == nil {
			return res, errors.New("运营商发起了 EAP-AKA 鉴权挑战，但当前未连接 PC/SC SIM 读卡器")
		}
		eapRaw, decErr := base64.StdEncoding.DecodeString(strings.TrimSpace(eapB64))
		if decErr != nil {
			return res, fmt.Errorf("解码运营商 eap-relay-packet 失败: %w", decErr)
		}
		ch, parseErr := ParseEAPAKAChallenge(eapRaw)
		if parseErr != nil {
			return res, fmt.Errorf("解析 EAP-AKA 挑战包失败: %w", parseErr)
		}
		simRes, ck, ik, auts, authErr := req.Auth.Authenticate(ch.RAND, ch.AUTN)
		if authErr != nil {
			return res, fmt.Errorf("SIM 卡 EAP-AKA 鉴权失败: %w", authErr)
		}

		var replyPkt []byte
		if len(auts) > 0 {
			replyPkt = BuildEAPAKASyncFailure(ch.ID, auts)
		} else {
			kaut := DeriveKaut(eapIdentity, ik, ck)
			if len(ch.MAC) == 16 && !VerifyEAPMAC(ch, kaut) {
				// Retry verification with bare IMSI identity if server used raw IMSI instead of 3GPP NAI.
				altKaut := DeriveKaut(imsi, ik, ck)
				if VerifyEAPMAC(ch, altKaut) {
					kaut = altKaut
				}
			}
			replyPkt = BuildEAPAKAResponse(ch.ID, simRes, kaut)
		}

		res.AKARounds++
		replyB64 := base64.StdEncoding.EncodeToString(replyPkt)
		if usePostJSON {
			statusCode, bodyBytes, err = doTS43POST(ctx, client, endpoint, map[string]any{
				"eap-relay-packet": replyB64,
			})
		} else {
			relayParams := url.Values{}
			relayParams.Set("eap-relay-packet", replyB64)
			statusCode, bodyBytes, err = doTS43GET(ctx, client, endpoint, relayParams)
			if err == nil && (statusCode == http.StatusMethodNotAllowed || statusCode == http.StatusBadRequest) {
				usePostJSON = true
				statusCode, bodyBytes, err = doTS43POST(ctx, client, endpoint, map[string]any{
					"eap-relay-packet": replyB64,
				})
			}
		}
		if err != nil {
			return res, fmt.Errorf("回传 EAP-AKA 响应失败: %w", err)
		}
	}

	res.HTTPStatus = statusCode
	res.RawPreview = truncatePreview(bodyBytes)
	if statusCode < 200 || statusCode >= 300 {
		return res, fmt.Errorf("Entitlement 鉴权后返回 HTTP %d: %s", statusCode, res.RawPreview)
	}

	parseTS43Payload(bodyBytes, appID, res)
	return res, nil
}

func newHTTPClient(socksProxy string) (*http.Client, error) {
	jar, _ := cookiejar.New(nil)
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   12 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if p := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(socksProxy), "socks5://")); p != "" {
		dialer, err := proxy.SOCKS5("tcp", p, nil, proxy.Direct)
		if err != nil {
			return nil, fmt.Errorf("无效 SOCKS5 代理 %q: %w", p, err)
		}
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.Dial(network, addr)
		}
	}
	return &http.Client{
		Transport: tr,
		Jar:       jar,
		Timeout:   20 * time.Second,
	}, nil
}

func doTS43GET(ctx context.Context, client *http.Client, endpoint string, params url.Values) (int, []byte, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return 0, nil, err
	}
	q := u.Query()
	for k, vals := range params {
		for _, v := range vals {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", "KardFi-TS43/0.4 (Apple iOS 18.0)")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	return resp.StatusCode, b, nil
}

func doTS43POST(ctx context.Context, client *http.Client, endpoint string, payload map[string]any) (int, []byte, error) {
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", "KardFi-TS43/0.4 (Apple iOS 18.0)")
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	return resp.StatusCode, b, nil
}

func extractEAPRelayPacket(body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		if v := findStringRecursive(m, "eap-relay-packet"); v != "" {
			return v
		}
	}
	var arr []map[string]any
	if json.Unmarshal(body, &arr) == nil {
		for _, item := range arr {
			if v := findStringRecursive(item, "eap-relay-packet"); v != "" {
				return v
			}
		}
	}
	return ""
}

func parseTS43Payload(body []byte, appID string, res *CheckResult) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		// Some carriers return JSON array of objects
		var arr []map[string]any
		if json.Unmarshal(body, &arr) == nil {
			root = map[string]any{}
			for _, item := range arr {
				for k, v := range item {
					root[k] = v
				}
			}
		}
	}
	if root == nil {
		res.Summary = "运营商返回了非标准 JSON 响应，请查看下方原始返回片段"
		return
	}

	if tok := findStringRecursive(root, "token"); tok != "" {
		res.TokenPresent = true
	}
	if v, ok := findIntRecursive(root, "validity"); ok {
		res.Validity = v
	}

	// Narrow to app-specific section if present (e.g., APPLICATION -> ap2004, or top-level ap2004).
	scope := root
	if appNode, ok := findMapRecursive(root, appID); ok {
		scope = appNode
	}

	if v, ok := findIntRecursive(scope, "EntitlementStatus"); ok {
		res.EntitlementStatus = v
	} else if v, ok := findIntRecursive(scope, "entitlement-status"); ok {
		res.EntitlementStatus = v
	}
	if v, ok := findIntRecursive(scope, "ProvStatus"); ok {
		res.ProvStatus = v
	} else if v, ok := findIntRecursive(scope, "prov-status"); ok {
		res.ProvStatus = v
	}
	if v, ok := findIntRecursive(scope, "TC_Status"); ok {
		res.TCStatus = v
	} else if v, ok := findIntRecursive(scope, "tc-status"); ok {
		res.TCStatus = v
	}
	if v, ok := findIntRecursive(scope, "AddrStatus"); ok {
		res.AddrStatus = v
	} else if v, ok := findIntRecursive(scope, "addr-status"); ok {
		res.AddrStatus = v
	}

	flowURL := firstNonEmptyStr(
		findStringRecursive(scope, "ServiceFlow_URL"),
		findStringRecursive(scope, "service-flow-url"),
		findStringRecursive(root, "ServiceFlow_URL"),
	)
	if flowURL != "" && ValidatePublicHTTPSURL(flowURL) == nil {
		res.ServiceFlowURL = flowURL
	}
	res.ServiceFlowUserData = firstNonEmptyStr(
		findStringRecursive(scope, "ServiceFlow_UserData"),
		findStringRecursive(scope, "service-flow-user-data"),
		findStringRecursive(root, "ServiceFlow_UserData"),
	)
	res.Message = firstNonEmptyStr(
		findStringRecursive(scope, "MessageForIncompatible"),
		findStringRecursive(scope, "message"),
		findStringRecursive(root, "MessageForIncompatible"),
	)

	res.EntitlementLabel = entitlementStatusLabel(res.EntitlementStatus)
	res.ProvLabel = provStatusLabel(res.ProvStatus)
	res.TCLabel = tcAddrStatusLabel(res.TCStatus, "服务条款")
	res.AddrLabel = tcAddrStatusLabel(res.AddrStatus, "E911 紧急地址")

	res.NeedsWebSheet = res.ServiceFlowURL != "" && (res.EntitlementStatus != 1 || res.AddrStatus == 0 || res.TCStatus == 0)

	switch {
	case res.EntitlementStatus == 1 && res.AddrStatus != 0 && res.TCStatus != 0:
		res.Summary = "✅ VoWiFi 运营商授权（TS.43）已激活就绪，可直接连接 VoWiFi！"
	case res.NeedsWebSheet:
		res.Summary = "⚠️ 运营商要求先在 E911 / 条款页面完成登记，请点击下方「打开运营商 E911 WebSheet 页面」提交后再重新检测。"
	case res.EntitlementStatus == 0 || res.EntitlementStatus == 2:
		res.Summary = "❌ 运营商返回该号码/套餐暂不支持或未开启 VoWiFi 权限。"
	case res.EntitlementStatus == 3:
		res.Summary = "⏳ 运营商正在后台开通 VoWiFi 权限（Provisioning），请稍候 1–2 分钟后重测。"
	default:
		res.Summary = "已完成 TS.43 查询，请查看下方详细字段与原始返回。"
	}
}

func entitlementStatusLabel(v int) string {
	switch v {
	case 0:
		return "0 · 未开启 / 禁用 (Disabled)"
	case 1:
		return "1 · 已激活可用 (Enabled)"
	case 2:
		return "2 · 不兼容 / 套餐不支持 (Incompatible)"
	case 3:
		return "3 · 开通处理中 (Provisioning)"
	case 4:
		return "4 · 需登记 E911 地址或同意条款"
	default:
		return "未知"
	}
}

func provStatusLabel(v int) string {
	switch v {
	case 0:
		return "0 · 未开通 (Not Provisioned)"
	case 1:
		return "1 · 已开通 (Provisioned)"
	case 2:
		return "2 · 不可用 (Not Available)"
	case 3:
		return "3 · 开通中 (In Progress)"
	default:
		return "未返回"
	}
}

func tcAddrStatusLabel(v int, kind string) string {
	switch v {
	case 0:
		return "0 · 未登记（需要填写 " + kind + "）"
	case 1:
		return "1 · 已完成登记"
	case 2:
		return "2 · 运营商不要求"
	case 3:
		return "3 · 审核处理中"
	default:
		return "未返回"
	}
}

func findMapRecursive(m map[string]any, targetKey string) (map[string]any, bool) {
	for k, v := range m {
		if strings.EqualFold(k, targetKey) {
			if sub, ok := v.(map[string]any); ok {
				return sub, true
			}
		}
		if sub, ok := v.(map[string]any); ok {
			if found, ok2 := findMapRecursive(sub, targetKey); ok2 {
				return found, true
			}
		}
	}
	return nil, false
}

func findStringRecursive(m map[string]any, targetKey string) string {
	for k, v := range m {
		if strings.EqualFold(k, targetKey) {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
		if sub, ok := v.(map[string]any); ok {
			if found := findStringRecursive(sub, targetKey); found != "" {
				return found
			}
		}
	}
	return ""
}

func findIntRecursive(m map[string]any, targetKey string) (int, bool) {
	for k, v := range m {
		if strings.EqualFold(k, targetKey) {
			switch n := v.(type) {
			case float64:
				return int(n), true
			case int:
				return n, true
			case string:
				if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
					return parsed, true
				}
			}
		}
		if sub, ok := v.(map[string]any); ok {
			if found, ok2 := findIntRecursive(sub, targetKey); ok2 {
				return found, true
			}
		}
	}
	return 0, false
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func truncatePreview(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}
