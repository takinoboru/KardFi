package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/takinoboru/KardFi/internal/pcsc"
	"github.com/takinoboru/KardFi/internal/ts43"
	mobilecore "proletarius.local/core"
)

func (s *Server) lookupEntitlementMetaLocked() mobilecore.EntitlementMetadata {
	var meta mobilecore.EntitlementMetadata
	if len(s.activeCard) == 0 {
		return meta
	}
	b, _ := json.Marshal(s.activeCard)
	raw := mobilecore.LookupCarrierEntitlement(string(b))
	_ = json.Unmarshal([]byte(raw), &meta)
	return meta
}

func (s *Server) CheckEntitlement(ctx context.Context, customURL, proxyOverride, readerName string) (*ts43.CheckResult, error) {
	s.mu.Lock()
	card := map[string]any{}
	for k, v := range s.activeCard {
		card[k] = v
	}
	mgr := s.pcscMgr
	iccid := s.activeICCID
	meta := s.lookupEntitlementMetaLocked()
	s.mu.Unlock()

	endpoint := strings.TrimSpace(customURL)
	if endpoint == "" {
		endpoint = meta.EntitlementURL
	}
	if endpoint == "" {
		return nil, fmt.Errorf("当前运营商未内置 TS.43 Entitlement 地址，请在输入框手动填写（如 T-Mobile: https://eas3.msg.t-mobile.com）")
	}

	imsi := strVal(card, "imsi")
	mcc := strVal(card, "mcc")
	mnc := strVal(card, "mnc")
	usimAID := strVal(card, "usim_aid")
	imei := strVal(card, "imei")
	if imsi == "" || mcc == "" || mnc == "" {
		return nil, fmt.Errorf("请先点击「连接并读取 SIM 卡」读取当前卡片的 IMSI / PLMN 信息")
	}

	useProxy := strings.TrimSpace(proxyOverride)
	if useProxy == "" && iccid != "" {
		if saved, ok := s.store.GetCard(iccid); ok {
			useProxy = saved.Proxy
			if imei == "" {
				imei = saved.IMEI
			}
		}
	}

	var tempMgr *pcsc.Manager
	if mgr == nil {
		var err error
		tempMgr, err = pcsc.NewManager(readerName)
		if err != nil {
			return nil, fmt.Errorf("打开 PC/SC 读卡器失败（TS.43 EAP-AKA 需要读取 SIM 卡鉴权）: %w", err)
		}
		defer tempMgr.Close()
		mgr = tempMgr
	}

	s.addLog("info", fmt.Sprintf("开始 GSMA TS.43 Entitlement / E911 检测: %s", endpoint))
	res, err := ts43.Check(ctx, ts43.CheckRequest{
		EntitlementURL: endpoint,
		IMSI:           imsi,
		MCC:            mcc,
		MNC:            mnc,
		IMEI:           imei,
		AppID:          "ap2004",
		Proxy:          useProxy,
		Auth: &ts43.PCSCUSIMAuthenticator{
			Mgr:     mgr,
			USIMAID: usimAID,
		},
	})
	if res != nil {
		s.mu.Lock()
		s.lastEntitlement = res
		s.mu.Unlock()
	}
	if err != nil {
		s.addLog("error", "TS.43 检测失败: "+err.Error())
		s.broadcastState()
		return res, err
	}

	s.addLog("sms", fmt.Sprintf("TS.43 检测完成: status=%d addr=%d tc=%d websheet=%v", res.EntitlementStatus, res.AddrStatus, res.TCStatus, res.NeedsWebSheet))
	s.broadcastState()
	return res, nil
}

// ServeWebSheetLauncher opens the carrier's E911 / Terms WebSheet via auto-submitting POST form
// carrying ServiceFlow_UserData (required by GSMA TS.43 carriers like T-Mobile / AT&T).
func (s *Server) ServeWebSheetLauncher(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	last := s.lastEntitlement
	s.mu.Unlock()
	if last == nil || strings.TrimSpace(last.ServiceFlowURL) == "" {
		http.Error(w, "当前没有可用的运营商 E911 WebSheet 链接，请先在 KardFi 向导中执行 TS.43 检测。", http.StatusNotFound)
		return
	}
	if err := ts43.ValidatePublicHTTPSURL(last.ServiceFlowURL); err != nil {
		http.Error(w, "拒绝打开非公网 HTTPS WebSheet 链接: "+err.Error(), http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(last.ServiceFlowUserData) == "" {
		http.Redirect(w, r, last.ServiceFlowURL, http.StatusFound)
		return
	}

	var hiddenInputs strings.Builder
	if parsed, err := url.ParseQuery(last.ServiceFlowUserData); err == nil && len(parsed) > 0 {
		for k, vals := range parsed {
			for _, v := range vals {
				fmt.Fprintf(&hiddenInputs, `<input type="hidden" name="%s" value="%s" />`+"\n",
					html.EscapeString(k), html.EscapeString(v))
			}
		}
	} else {
		fmt.Fprintf(&hiddenInputs, `<input type="hidden" name="PostData" value="%s" />`+"\n",
			html.EscapeString(last.ServiceFlowUserData))
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	fmt.Fprintf(w, `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="UTF-8">
<title>正在跳转到运营商 E911 WebSheet — KardFi</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, sans-serif; padding: 40px; text-align: center; color: #1d1d1f; }
  button { padding: 10px 20px; border-radius: 8px; border: none; background: #007aff; color: #fff; font-size: 14px; cursor: pointer; }
</style>
</head>
<body>
  <h3>正在以 GSMA TS.43 POST 方式打开运营商 E911 / 条款登记页面...</h3>
  <p style="color:#6e6e73;font-size:13px;">目标地址: <code>%s</code></p>
  <form id="wsForm" method="POST" action="%s">
    %s
    <button type="submit">若未自动跳转，请点击此处继续</button>
  </form>
  <script>document.getElementById('wsForm').submit();</script>
</body>
</html>`,
		html.EscapeString(last.ServiceFlowURL),
		html.EscapeString(last.ServiceFlowURL),
		hiddenInputs.String(),
	)
}
