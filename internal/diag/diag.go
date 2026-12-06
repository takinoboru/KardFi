package diag

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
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

	// 2. Check UDP via STUN (proves OS/TUN UDP path works and shows UDP exit IP)
	udpIP, udpErr := checkStunUDP()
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
				if strings.HasPrefix(ip, "198.18.") || strings.HasPrefix(ip, "198.19.") {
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
	} else if res.UDPReachable && res.HTTPExitIP != "" && res.UDPExitIP != "" && res.HTTPExitIP != res.UDPExitIP {
		res.Advice = append(res.Advice, fmt.Sprintf("HTTP 出口 (%s) 与 UDP 出口 (%s) 不一致：说明 UDP 可能未走当前代理节点，请检查 TUN 分流或填写单卡 SOCKS5 代理。", res.HTTPExitIP, res.UDPExitIP))
	} else if res.UDPReachable {
		res.Advice = append(res.Advice, fmt.Sprintf("UDP 隧道通路正常（出口 IP: %s），可以尝试直接连接 VoWiFi。", res.UDPExitIP))
	}

	if res.FakeIPWarning {
		res.Advice = append(res.Advice, "检测到系统 DNS 返回了 Fake-IP（198.18.x.x），说明 Clash/Mihomo TUN 正在接管域名流量，通常可正常路由到目标国家节点。")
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

func checkStunUDP() (string, error) {
	conn, err := net.DialTimeout("udp4", "stun.l.google.com:19302", 4*time.Second)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(4 * time.Second))

	req := make([]byte, 20)
	binary.BigEndian.PutUint16(req[0:2], 0x0001)
	binary.BigEndian.PutUint16(req[2:4], 0)
	binary.BigEndian.PutUint32(req[4:8], 0x2112A442)
	_, _ = rand.Read(req[8:20])

	if _, err := conn.Write(req); err != nil {
		return "", err
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		return "", err
	}
	if n < 20 {
		return "", fmt.Errorf("short STUN reply")
	}
	pos := 20
	for pos+4 <= n {
		attrType := binary.BigEndian.Uint16(buf[pos : pos+2])
		attrLen := int(binary.BigEndian.Uint16(buf[pos+2 : pos+4]))
		if pos+4+attrLen > n {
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://1.1.1.1/dns-query?name="+host+"&type=A", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/dns-json")
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var body struct {
		Answer []struct {
			Type int    `json:"type"`
			Data string `json:"data"`
		} `json:"Answer"`
	}
	if json.NewDecoder(resp.Body).Decode(&body) != nil {
		return nil
	}
	var ips []string
	for _, a := range body.Answer {
		if a.Type == 1 && a.Data != "" {
			ips = append(ips, a.Data)
		}
	}
	return ips
}
