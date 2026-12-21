package diag

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	xproxy "golang.org/x/net/proxy"
)

// Result contains the Wi-Fi Calling pre-flight network and ePDG diagnostics.
type Result struct {
	CheckedAt     string   `json:"checked_at"`
	ProxyUsed     string   `json:"proxy_used"`
	HTTPExitIP    string   `json:"http_exit_ip"`
	HTTPCountry   string   `json:"http_country"`
	HTTPISP       string   `json:"http_isp"`
	HTTPError     string   `json:"http_error,omitempty"`
	UDPExitIP     string   `json:"udp_exit_ip"`
	UDPReachable  bool     `json:"udp_reachable"`
	UDPError      string   `json:"udp_error,omitempty"`
	EPDGHost      string   `json:"epdg_host"`
	LocalDNS      []string `json:"local_dns"`
	RealDNS       []string `json:"real_dns"`
	FakeIPWarning bool     `json:"fake_ip_warning"`
	Advice        []string `json:"advice"`
}

// DeriveEPDG builds the standard 3GPP ePDG FQDN from MCC and MNC.
func DeriveEPDG(mcc, mnc string) string {
	mcc = strings.TrimSpace(mcc)
	mnc = strings.TrimSpace(mnc)
	if mcc == "" || mnc == "" {
		return ""
	}
	if len(mnc) == 2 {
		mnc = "0" + mnc
	}
	return fmt.Sprintf("epdg.epc.mnc%s.mcc%s.pub.3gppnetwork.org", mnc, mcc)
}

// Run executes HTTP exit IP check, STUN UDP exit IP check, and ePDG DNS check.
func Run(ctx context.Context, epdgHost, socksProxy string) Result {
	res := Result{
		CheckedAt: time.Now().Format("15:04:05"),
		ProxyUsed: strings.TrimSpace(socksProxy),
		EPDGHost:  strings.TrimSpace(epdgHost),
	}

	httpClient := buildHTTPClient(res.ProxyUsed)

	// 1. Check HTTP exit IP / country / ISP
	func() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://ip-api.com/json/", nil)
		resp, err := httpClient.Do(req)
		if err != nil {
			res.HTTPError = err.Error()
			return
		}
		defer resp.Body.Close()
		var info struct {
			Query       string `json:"query"`
			Country     string `json:"country"`
			CountryCode string `json:"countryCode"`
			City        string `json:"city"`
			ISP         string `json:"isp"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
			res.HTTPError = err.Error()
			return
		}
		res.HTTPExitIP = info.Query
		res.HTTPCountry = strings.TrimSpace(fmt.Sprintf("%s (%s) %s", info.Country, info.CountryCode, info.City))
		res.HTTPISP = info.ISP
	}()

	// 2. Check UDP via STUN (uses SOCKS5 UDP Associate when proxy is configured)
	udpIP, udpErr := checkStunUDP(res.ProxyUsed)
	if udpErr != nil {
		res.UDPError = udpErr.Error()
	} else {
		res.UDPExitIP = udpIP
		res.UDPReachable = true
	}

	// 3. Resolve ePDG DNS (OS resolver + DoH real A records)
	if res.EPDGHost != "" {
		ips, err := net.DefaultResolver.LookupHost(ctx, res.EPDGHost)
		if err == nil {
			res.LocalDNS = ips
			for _, ip := range ips {
				if isFakeIPString(ip) {
					res.FakeIPWarning = true
				}
			}
		}
		realIPs := resolveDoH(ctx, httpClient, res.EPDGHost)
		res.RealDNS = realIPs
	}

	// 4. Generate actionable Chinese advice
	if !res.UDPReachable && res.ProxyUsed == "" {
		res.Advice = append(res.Advice, "当前系统默认网络 UDP 不通：VoWiFi 依赖 UDP 500/4500（IKEv2/IPsec），请开启代理软件的 TUN 模式并确认节点支持 UDP，或在上方填写支持 UDP Associate 的 SOCKS5 代理。")
	} else if !res.UDPReachable && res.ProxyUsed != "" {
		res.Advice = append(res.Advice, fmt.Sprintf("经 SOCKS5 代理 (%s) 的 UDP 不通：请确认代理节点已开启 UDP 转发（udp: true）。", res.ProxyUsed))
	} else if res.UDPReachable && res.HTTPExitIP != "" && res.UDPExitIP != "" && res.HTTPExitIP != res.UDPExitIP {
		res.Advice = append(res.Advice, fmt.Sprintf("HTTP 出口 (%s) 与 UDP 出口 (%s) 不一致：说明 UDP 可能未走当前代理节点，请检查 TUN 分流/节点 UDP 开关或填写支持 UDP 的 SOCKS5 代理。", res.HTTPExitIP, res.UDPExitIP))
	} else if res.UDPReachable {
		res.Advice = append(res.Advice, fmt.Sprintf("UDP 隧道通路正常（出口 IP: %s），可以尝试直接连接 VoWiFi。", res.UDPExitIP))
	}

	if res.FakeIPWarning {
		res.Advice = append(res.Advice, "检测到系统 DNS 返回了 Fake-IP（198.18.x.x）；KardFi 连接时会自动通过 DoH 解析真实 ePDG IP，避免 NAT-T 从 UDP 500 切换到 4500 时丢包。")
	}
	if res.EPDGHost != "" && len(res.RealDNS) == 0 {
		res.Advice = append(res.Advice, "未能通过 DoH 解析到该运营商 ePDG 记录，请确认该运营商是否支持 VoWiFi 或手动填写自定义 ePDG 地址。")
	}
	return res
}

func buildHTTPClient(socksProxy string) *http.Client {
	tr := &http.Transport{
		DialContext: (&net.Dialer{Timeout: 6 * time.Second}).DialContext,
	}
	if socksProxy != "" {
		if d, err := xproxy.SOCKS5("tcp", socksProxy, nil, xproxy.Direct); err == nil {
			if cd, ok := d.(xproxy.ContextDialer); ok {
				tr.DialContext = cd.DialContext
			} else {
				tr.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
					return d.Dial(network, addr)
				}
			}
		}
	}
	return &http.Client{Transport: tr, Timeout: 8 * time.Second}
}

func isFakeIPString(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr)).To4()
	return ip != nil && ip[0] == 198 && (ip[1] == 18 || ip[1] == 19)
}

func checkStunUDP(socksProxy string) (string, error) {
	req := make([]byte, 20)
	binary.BigEndian.PutUint16(req[0:2], 0x0001)
	binary.BigEndian.PutUint16(req[2:4], 0)
	binary.BigEndian.PutUint32(req[4:8], 0x2112A442)
	_, _ = rand.Read(req[8:20])

	if strings.TrimSpace(socksProxy) != "" {
		return checkStunViaSOCKS5(strings.TrimSpace(socksProxy), "stun.l.google.com", 19302, req)
	}

	conn, err := net.DialTimeout("udp4", "stun.l.google.com:19302", 4*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	if _, err := conn.Write(req); err != nil {
		return "", err
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		return "", err
	}
	return parseStunXORMappedIP(buf[:n])
}

func checkStunViaSOCKS5(proxyAddr, targetHost string, targetPort uint16, stunReq []byte) (string, error) {
	tcp, err := net.DialTimeout("tcp", proxyAddr, 4*time.Second)
	if err != nil {
		return "", err
	}
	defer tcp.Close()
	_ = tcp.SetDeadline(time.Now().Add(5 * time.Second))

	// Greeting: NO AUTH
	if _, err := tcp.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return "", err
	}
	authResp := make([]byte, 2)
	if _, err := ioReadFull(tcp, authResp); err != nil || authResp[0] != 0x05 || authResp[1] != 0x00 {
		return "", fmt.Errorf("SOCKS5 auth failed")
	}

	// UDP ASSOCIATE
	if _, err := tcp.Write([]byte{0x05, 0x03, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return "", err
	}
	hdr := make([]byte, 4)
	if _, err := ioReadFull(tcp, hdr); err != nil || hdr[1] != 0x00 {
		return "", fmt.Errorf("SOCKS5 UDP ASSOCIATE rejected")
	}
	var relayIP net.IP
	switch hdr[3] {
	case 0x01:
		b := make([]byte, 4)
		if _, err := ioReadFull(tcp, b); err != nil {
			return "", err
		}
		relayIP = net.IP(b)
	case 0x04:
		b := make([]byte, 16)
		if _, err := ioReadFull(tcp, b); err != nil {
			return "", err
		}
		relayIP = net.IP(b)
	case 0x03:
		l := make([]byte, 1)
		if _, err := ioReadFull(tcp, l); err != nil {
			return "", err
		}
		b := make([]byte, int(l[0]))
		if _, err := ioReadFull(tcp, b); err != nil {
			return "", err
		}
		ips, err := net.LookupIP(string(b))
		if err != nil || len(ips) == 0 {
			return "", fmt.Errorf("cannot resolve SOCKS5 relay host")
		}
		relayIP = ips[0]
	default:
		return "", fmt.Errorf("unsupported SOCKS5 ATYP %d", hdr[3])
	}
	portBuf := make([]byte, 2)
	if _, err := ioReadFull(tcp, portBuf); err != nil {
		return "", err
	}
	relayPort := int(binary.BigEndian.Uint16(portBuf))
	if relayIP.IsUnspecified() {
		if h, _, err := net.SplitHostPort(proxyAddr); err == nil {
			if parsed := net.ParseIP(h); parsed != nil {
				relayIP = parsed
			}
		}
	}

	udp, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return "", err
	}
	defer udp.Close()
	_ = udp.SetDeadline(time.Now().Add(4 * time.Second))

	var pkt []byte
	pkt = append(pkt, 0x00, 0x00, 0x00, 0x03, byte(len(targetHost)))
	pkt = append(pkt, targetHost...)
	var tp [2]byte
	binary.BigEndian.PutUint16(tp[:], targetPort)
	pkt = append(pkt, tp[:]...)
	pkt = append(pkt, stunReq...)

	if _, err := udp.WriteToUDP(pkt, &net.UDPAddr{IP: relayIP, Port: relayPort}); err != nil {
		return "", err
	}
	buf := make([]byte, 1024)
	n, _, err := udp.ReadFromUDP(buf)
	if err != nil {
		return "", err
	}
	if n < 10 {
		return "", fmt.Errorf("short SOCKS5 UDP reply")
	}
	off := 0
	switch buf[3] {
	case 0x01:
		off = 10
	case 0x03:
		off = 7 + int(buf[4])
	case 0x04:
		off = 22
	default:
		return "", fmt.Errorf("unknown SOCKS5 UDP ATYP %d", buf[3])
	}
	if off >= n {
		return "", fmt.Errorf("truncated SOCKS5 UDP payload")
	}
	return parseStunXORMappedIP(buf[off:n])
}

func ioReadFull(c net.Conn, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := c.Read(buf[total:])
		if n > 0 {
			total += n
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func parseStunXORMappedIP(buf []byte) (string, error) {
	if len(buf) < 20 {
		return "", fmt.Errorf("short STUN reply")
	}
	pos := 20
	for pos+4 <= len(buf) {
		attrType := binary.BigEndian.Uint16(buf[pos : pos+2])
		attrLen := int(binary.BigEndian.Uint16(buf[pos+2 : pos+4]))
		if pos+4+attrLen > len(buf) {
			break
		}
		val := buf[pos+4 : pos+4+attrLen]
		if attrType == 0x0020 && len(val) >= 8 && val[1] == 0x01 {
			xip := binary.BigEndian.Uint32(val[4:8]) ^ 0x2112A442
			ip := make(net.IP, 4)
			binary.BigEndian.PutUint32(ip, xip)
			return ip.String(), nil
		}
		pos += 4 + ((attrLen + 3) &^ 3)
	}
	return "", fmt.Errorf("no XOR-MAPPED-ADDRESS in STUN reply")
}

func resolveDoH(ctx context.Context, client *http.Client, host string) []string {
	endpoints := []string{
		"https://1.1.1.1/dns-query?name=" + url.QueryEscape(host) + "&type=A",
		"https://dns.google/resolve?name=" + url.QueryEscape(host) + "&type=A",
	}
	for _, ep := range endpoints {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep, nil)
		if err != nil {
			continue
		}
		req.Header.Set("Accept", "application/dns-json")
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		var body struct {
			Answer []struct {
				Type int    `json:"type"`
				Data string `json:"data"`
			} `json:"Answer"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if err != nil {
			continue
		}
		var ips []string
		for _, a := range body.Answer {
			if a.Type == 1 && a.Data != "" && !isFakeIPString(a.Data) {
				ips = append(ips, a.Data)
			}
		}
		if len(ips) > 0 {
			return ips
		}
	}
	return nil
}
