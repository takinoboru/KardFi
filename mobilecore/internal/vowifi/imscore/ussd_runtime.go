package imscore

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo/sip"
	"github.com/google/uuid"

	"proletarius.local/core/internal/vowifi/messaging"
)

const (
	imsUSSDContentType = "application/vnd.3gpp.ussd+xml"
	imsUSSDInfoPackage = "g.3gpp.ussd"
)

type ussdInboundEvent struct {
	method    string
	text      string
	language  string
	errorCode string
	closed    bool
}

type ussdDialog struct {
	callID       string
	localTag     string
	remoteTag    string
	targetURI    string
	remoteTarget string
	routeSet     []string
	cseq         uint32
	active       bool
	inbound      chan ussdInboundEvent
}

// ussdRuntime implements 3GPP TS 24.390 USSD over IMS (USSI) on top of the
// service's authenticated SIP transport runtime.
type ussdRuntime struct {
	mu      sync.Mutex
	service *Service
	dialog  *ussdDialog
}

func newUSSDRuntime(service *Service) *ussdRuntime {
	return &ussdRuntime{service: service}
}

func (u *ussdRuntime) close() {
	if u == nil {
		return
	}
	u.mu.Lock()
	dlg := u.dialog
	u.dialog = nil
	if dlg != nil {
		dlg.active = false
	}
	u.mu.Unlock()
}

func encodeUSSIXML(language, text string) []byte {
	lang := strings.TrimSpace(language)
	if lang == "" {
		lang = "en"
	}
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	buf.WriteString(`<ussd-data><language>`)
	_ = xml.EscapeText(&buf, []byte(lang))
	buf.WriteString(`</language><ussd-string>`)
	_ = xml.EscapeText(&buf, []byte(text))
	buf.WriteString(`</ussd-string></ussd-data>`)
	return buf.Bytes()
}

func parseUSSIXML(body []byte) (text, language, errorCode string, ok bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return "", "", "", false
	}
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	var current string
	var sawUSSD bool
	for {
		tok, err := dec.Token()
		if err != nil {
			if err == io.EOF {
				break
			}
			return "", "", "", sawUSSD
		}
		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if local == "ussd-data" || local == "ussd-string" || local == "error-code" {
				sawUSSD = true
			}
			current = local
		case xml.EndElement:
			current = ""
		case xml.CharData:
			val := string(t)
			switch current {
			case "ussd-string":
				text += val
			case "language":
				language += strings.TrimSpace(val)
			case "error-code":
				errorCode += strings.TrimSpace(val)
			}
		}
	}
	text = strings.TrimSpace(text)
	if text != "" || errorCode != "" {
		sawUSSD = true
	}
	return text, strings.TrimSpace(language), strings.TrimSpace(errorCode), sawUSSD
}

func buildUSSITargetURI(command, domain string) (string, error) {
	code := strings.TrimSpace(command)
	if code == "" {
		return "", fmt.Errorf("imscore: USSD command is required")
	}
	domain = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(domain), "sip:"), "SIP:")
	if domain == "" {
		return "", fmt.Errorf("imscore: IMS home domain is required for USSI")
	}
	// RFC 4967 dialstring URI: escape '#' as %23 in userinfo.
	escaped := strings.ReplaceAll(code, "#", "%23")
	return fmt.Sprintf("sip:%s;phone-context=%s@%s;user=dialstring", escaped, domain, domain), nil
}

func (u *ussdRuntime) handleRequest(req *sip.Request, responder SIPResponder) bool {
	if u == nil || req == nil {
		return false
	}
	callIDHdr := req.CallID()
	if callIDHdr == nil {
		return false
	}
	callID := strings.TrimSpace(callIDHdr.Value())

	u.mu.Lock()
	dlg := u.dialog
	matched := dlg != nil && dlg.callID == callID
	u.mu.Unlock()
	if !matched {
		return false
	}

	method := strings.ToUpper(string(req.Method))
	text, lang, errCode, _ := parseUSSIXML(req.Body())

	if responder != nil && method != "ACK" {
		_ = responder(newIncomingDialogResponse(req, 200, "OK", nil, dlg.localTag))
	}

	switch method {
	case "INFO":
		ev := ussdInboundEvent{method: "INFO", text: text, language: lang, errorCode: errCode, closed: false}
		select {
		case dlg.inbound <- ev:
		default:
		}
	case "BYE":
		u.mu.Lock()
		if u.dialog == dlg {
			dlg.active = false
			u.dialog = nil
		}
		u.mu.Unlock()
		ev := ussdInboundEvent{method: "BYE", text: text, language: lang, errorCode: errCode, closed: true}
		select {
		case dlg.inbound <- ev:
		default:
		}
	}
	return true
}

type ussdInviteProfile struct {
	name          string
	method        sip.RequestMethod
	uriMode       string // "dialstring_ctx", "dialstring_plain", "tel_ctx"
	withSDP       bool
	noDisposition bool
	xmlMode       string // "default", "no_lang", "xmlns_3gpp"
	noICSIRef     bool
}

func (u *ussdRuntime) send(ctx context.Context, command string) (*messaging.USSDResult, error) {
	if u == nil || u.service == nil || u.service.transportRuntime == nil {
		return nil, fmt.Errorf("imscore: IMS transport is not ready")
	}
	// Gracefully close any lingering previous USSD dialog before starting a new one.
	_ = u.cancel(ctx, "")

	profiles := []ussdInviteProfile{
		{name: "multipart_sdp", method: sip.INVITE, uriMode: "dialstring_ctx", withSDP: true, noDisposition: true, xmlMode: "default"},
		{name: "no_lang", method: sip.INVITE, uriMode: "dialstring_ctx", noDisposition: true, xmlMode: "no_lang"},
		{name: "no_icsi", method: sip.INVITE, uriMode: "dialstring_ctx", noDisposition: true, xmlMode: "default", noICSIRef: true},
		{name: "xmlns_3gpp", method: sip.INVITE, uriMode: "dialstring_ctx", noDisposition: true, xmlMode: "xmlns_3gpp"},
		{name: "sip_message", method: sip.MESSAGE, uriMode: "dialstring_ctx", noDisposition: true, xmlMode: "default"},
	}

	var lastErr error
	var diagTrail []string
	for _, prof := range profiles {
		res, retryable, err := u.sendWithProfile(ctx, command, prof)
		if err == nil {
			return res, nil
		}
		lastErr = err
		diagTrail = append(diagTrail, fmt.Sprintf("[%s] %s", prof.name, err.Error()))
		if !retryable || ctx.Err() != nil {
			break
		}
	}
	if len(diagTrail) > 1 {
		return nil, fmt.Errorf("%v (尝试了 %d 种 USSI 格式: %s)", lastErr, len(diagTrail), strings.Join(diagTrail, " ; "))
	}
	return nil, lastErr
}

func encodeUSSIXMLWithMode(language, text, mode string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	switch mode {
	case "no_lang":
		buf.WriteString(`<ussd-data><ussd-string>`)
		_ = xml.EscapeText(&buf, []byte(text))
		buf.WriteString(`</ussd-string></ussd-data>`)
	case "xmlns_3gpp":
		lang := strings.TrimSpace(language)
		if lang == "" {
			lang = "en"
		}
		buf.WriteString(`<ussd-data xmlns="http://www.3gpp.org/ftp/specs/archive/24_series/24.390/schema/24390"><language>`)
		_ = xml.EscapeText(&buf, []byte(lang))
		buf.WriteString(`</language><ussd-string>`)
		_ = xml.EscapeText(&buf, []byte(text))
		buf.WriteString(`</ussd-string></ussd-data>`)
	default:
		return encodeUSSIXML(language, text)
	}
	return buf.Bytes()
}

func (u *ussdRuntime) sendWithProfile(ctx context.Context, command string, prof ussdInviteProfile) (*messaging.USSDResult, bool, error) {
	domain := strings.TrimSpace(u.service.cfg.HomeDomain)
	if domain == "" {
		domain = strings.TrimSpace(u.service.cfg.Realm)
	}
	targetURI, err := buildUSSITargetURIWithMode(command, domain, prof.uriMode, u.service.registeredMSISDN)
	if err != nil {
		return nil, false, err
	}

	dlg := &ussdDialog{
		callID:    uuid.NewString(),
		localTag:  sip.GenerateTagN(16),
		targetURI: targetURI,
		cseq:      1,
		active:    true,
		inbound:   make(chan ussdInboundEvent, 8),
	}

	u.mu.Lock()
	u.dialog = dlg
	u.mu.Unlock()

	responses, unsubscribe, err := u.service.transportRuntime.subscribeResponses(dlg.callID)
	if err != nil {
		u.clearDialog(dlg)
		return nil, false, err
	}
	defer unsubscribe()

	body := encodeUSSIXMLWithMode("en", command, prof.xmlMode)
	contentType := imsUSSDContentType
	if prof.withSDP {
		body, contentType = encodeMultipartUSSISDP(u.service.cfg.LocalIP.String(), body)
	}
	method := prof.method
	if method == "" {
		method = sip.INVITE
	}
	inviteBytes, err := u.buildUSSIRequestEx(method, dlg, dlg.cseq, body, contentType, prof.noDisposition, prof.noICSIRef)
	if err != nil {
		u.clearDialog(dlg)
		return nil, false, err
	}
	if err := u.service.transportRuntime.enqueueWrite(ctx, inviteBytes); err != nil {
		u.clearDialog(dlg)
		return nil, false, fmt.Errorf("imscore: send USSI %s: %w", method, err)
	}

	resp, err := waitFinalSIPResponseObj(ctx, responses, 10*time.Second)
	if err != nil {
		u.clearDialog(dlg)
		return nil, false, fmt.Errorf("imscore: USSI %s response: %w", method, err)
	}

	u.updateDialogFromResponse(dlg, resp)

	if method == sip.INVITE {
		ackBytes, ackErr := u.buildUSSIRequest(sip.ACK, dlg, dlg.cseq, nil)
		if ackErr == nil {
			_ = u.service.transportRuntime.enqueueWrite(ctx, ackBytes)
		}
	}

	respText, respLang, respErrCode, hasXML := parseUSSIXML(resp.Body())

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		u.clearDialog(dlg)
		if hasXML && (respText != "" || respErrCode != "") {
			return &messaging.USSDResult{
				SessionID:     dlg.callID,
				Text:          respText,
				Language:      respLang,
				SessionActive: false,
				ErrorCode:     respErrCode,
			}, false, nil
		}
		rej := formatSIPRejection(resp)
		retryable := resp.StatusCode == 400 || resp.StatusCode == 403 || resp.StatusCode == 404 || resp.StatusCode == 405 || resp.StatusCode == 415 || resp.StatusCode == 480 || resp.StatusCode == 488 || resp.StatusCode == 500
		return nil, retryable, fmt.Errorf("USSI 呼叫被拒收: %s", rej)
	}

	// 200 OK established the USSI dialog!
	if hasXML && (respText != "" || respErrCode != "") {
		select {
		case ev := <-dlg.inbound:
			text := respText
			if ev.text != "" {
				if text != "" && text != ev.text {
					text = text + "\n" + ev.text
				} else {
					text = ev.text
				}
			}
			return &messaging.USSDResult{
				SessionID:     dlg.callID,
				Text:          text,
				Language:      firstNonEmpty(ev.language, respLang),
				SessionActive: !ev.closed,
				ErrorCode:     firstNonEmpty(ev.errorCode, respErrCode),
			}, false, nil
		case <-time.After(250 * time.Millisecond):
			return &messaging.USSDResult{
				SessionID:     dlg.callID,
				Text:          respText,
				Language:      respLang,
				SessionActive: method == sip.INVITE,
				ErrorCode:     respErrCode,
			}, false, nil
		}
	}

	// Empty 200 OK: wait for the network's inbound SIP INFO or BYE carrying the menu XML.
	res, err := u.waitInboundUSSDEvent(ctx, dlg, 15*time.Second)
	return res, false, err
}

func buildUSSITargetURIWithMode(command, domain, mode, registeredMSISDN string) (string, error) {
	code := strings.TrimSpace(command)
	if code == "" {
		return "", fmt.Errorf("imscore: USSD command is required")
	}
	domain = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(domain), "sip:"), "SIP:")
	if domain == "" {
		return "", fmt.Errorf("imscore: IMS home domain is required for USSI")
	}
	escaped := strings.ReplaceAll(code, "#", "%23")
	switch mode {
	case "dialstring_plain":
		return fmt.Sprintf("sip:%s@%s;user=dialstring", escaped, domain), nil
	case "tel_ctx":
		return fmt.Sprintf("tel:%s;phone-context=%s", code, domain), nil
	case "own_impu":
		num := strings.TrimSpace(registeredMSISDN)
		if strings.HasPrefix(num, "+") {
			return fmt.Sprintf("sip:%s@%s", num, domain), nil
		}
		return fmt.Sprintf("sip:%s;phone-context=%s@%s;user=dialstring", escaped, domain, domain), nil
	default:
		return fmt.Sprintf("sip:%s;phone-context=%s@%s;user=dialstring", escaped, domain, domain), nil
	}
}

func encodeMultipartUSSISDP(localIP string, ussdXML []byte) ([]byte, string) {
	boundary := "kardfi-ussi-boundary-3gpp"
	family := "IP4"
	if strings.Contains(localIP, ":") {
		family = "IP6"
	}
	sdp := fmt.Sprintf("v=0\r\no=- 1 1 IN %s %s\r\ns=-\r\nc=IN %s %s\r\nt=0 0\r\nm=audio 0 RTP/AVP 8\r\n", family, localIP, family, localIP)
	var b bytes.Buffer
	fmt.Fprintf(&b, "--%s\r\nContent-Type: application/sdp\r\n\r\n%s\r\n", boundary, sdp)
	fmt.Fprintf(&b, "--%s\r\nContent-Type: %s\r\n\r\n%s\r\n--%s--\r\n", boundary, imsUSSDContentType, string(ussdXML), boundary)
	return b.Bytes(), fmt.Sprintf("multipart/mixed;boundary=%s", boundary)
}

func (u *ussdRuntime) continueSession(ctx context.Context, sessionID, input string) (*messaging.USSDResult, error) {
	if u == nil || u.service == nil || u.service.transportRuntime == nil {
		return nil, fmt.Errorf("imscore: IMS transport is not ready")
	}
	u.mu.Lock()
	dlg := u.dialog
	if dlg == nil || !dlg.active || (sessionID != "" && dlg.callID != sessionID) {
		u.mu.Unlock()
		return nil, fmt.Errorf("当前没有进行中的 USSD 会话，请重新发送 *123#")
	}
	dlg.cseq++
	cseq := dlg.cseq
	u.mu.Unlock()

	responses, unsubscribe, err := u.service.transportRuntime.subscribeResponses(dlg.callID)
	if err != nil {
		return nil, err
	}
	defer unsubscribe()

	body := encodeUSSIXML("en", strings.TrimSpace(input))
	infoBytes, err := u.buildUSSIRequest(sip.INFO, dlg, cseq, body)
	if err != nil {
		return nil, err
	}
	if err := u.service.transportRuntime.enqueueWrite(ctx, infoBytes); err != nil {
		return nil, fmt.Errorf("imscore: send USSI INFO: %w", err)
	}

	resp, err := waitFinalSIPResponseObj(ctx, responses, 15*time.Second)
	if err != nil {
		return nil, fmt.Errorf("imscore: USSI INFO response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		u.clearDialog(dlg)
		return nil, fmt.Errorf("USSI 回复被拒收: SIP %d %s", resp.StatusCode, strings.TrimSpace(resp.Reason))
	}

	respText, respLang, respErrCode, hasXML := parseUSSIXML(resp.Body())
	if hasXML && (respText != "" || respErrCode != "") {
		select {
		case ev := <-dlg.inbound:
			return &messaging.USSDResult{
				SessionID:     dlg.callID,
				Text:          firstNonEmpty(ev.text, respText),
				Language:      firstNonEmpty(ev.language, respLang),
				SessionActive: !ev.closed,
				ErrorCode:     firstNonEmpty(ev.errorCode, respErrCode),
			}, nil
		case <-time.After(250 * time.Millisecond):
			return &messaging.USSDResult{
				SessionID:     dlg.callID,
				Text:          respText,
				Language:      respLang,
				SessionActive: true,
				ErrorCode:     respErrCode,
			}, nil
		}
	}

	return u.waitInboundUSSDEvent(ctx, dlg, 15*time.Second)
}

func (u *ussdRuntime) cancel(ctx context.Context, sessionID string) error {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	dlg := u.dialog
	if dlg == nil || (sessionID != "" && dlg.callID != sessionID) {
		u.mu.Unlock()
		return nil
	}
	dlg.active = false
	u.dialog = nil
	dlg.cseq++
	cseq := dlg.cseq
	u.mu.Unlock()

	if u.service == nil || u.service.transportRuntime == nil || dlg.remoteTag == "" {
		return nil
	}
	byeBytes, err := u.buildUSSIRequest(sip.BYE, dlg, cseq, nil)
	if err != nil {
		return nil
	}
	return u.service.transportRuntime.enqueueWrite(ctx, byeBytes)
}

func (u *ussdRuntime) clearDialog(dlg *ussdDialog) {
	u.mu.Lock()
	if u.dialog == dlg {
		dlg.active = false
		u.dialog = nil
	}
	u.mu.Unlock()
}

func (u *ussdRuntime) waitInboundUSSDEvent(ctx context.Context, dlg *ussdDialog, timeout time.Duration) (*messaging.USSDResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("等待运营商 USSD 菜单响应超时")
	case ev := <-dlg.inbound:
		return &messaging.USSDResult{
			SessionID:     dlg.callID,
			Text:          ev.text,
			Language:      ev.language,
			SessionActive: !ev.closed,
			ErrorCode:     ev.errorCode,
		}, nil
	}
}

func (u *ussdRuntime) updateDialogFromResponse(dlg *ussdDialog, resp *sip.Response) {
	if dlg == nil || resp == nil {
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if to := resp.To(); to != nil {
		if tag, ok := to.Params.Get("tag"); ok && strings.TrimSpace(tag) != "" {
			dlg.remoteTag = strings.TrimSpace(tag)
		}
	}
	if contact := resp.Contact(); contact != nil {
		if target := strings.TrimSpace(contact.Address.String()); target != "" {
			dlg.remoteTarget = target
		}
	}
	if headers := resp.GetHeaders("Record-Route"); len(headers) > 0 {
		routes := make([]string, 0, len(headers))
		for i := len(headers) - 1; i >= 0; i-- {
			if val := strings.TrimSpace(headers[i].Value()); val != "" {
				routes = append(routes, val)
			}
		}
		if len(routes) > 0 {
			dlg.routeSet = routes
		}
	}
}

func (u *ussdRuntime) buildUSSIRequest(method sip.RequestMethod, dlg *ussdDialog, cseq uint32, body []byte) ([]byte, error) {
	return u.buildUSSIRequestEx(method, dlg, cseq, body, imsUSSDContentType, false, false)
}

func (u *ussdRuntime) buildUSSIRequestEx(method sip.RequestMethod, dlg *ussdDialog, cseq uint32, body []byte, contentType string, noDisposition, noICSIRef bool) ([]byte, error) {
	u.mu.Lock()
	target := dlg.targetURI
	toTarget := dlg.targetURI
	localTag := dlg.localTag
	remoteTag := dlg.remoteTag
	remoteTarget := dlg.remoteTarget
	routeSet := append([]string(nil), dlg.routeSet...)
	callID := dlg.callID
	u.mu.Unlock()

	if method != sip.INVITE && remoteTarget != "" {
		target = remoteTarget
	}
	uri := sip.Uri{}
	if err := sip.ParseUri(target, &uri); err != nil {
		return nil, fmt.Errorf("imscore: invalid USSI target %q: %w", target, err)
	}

	localPort := u.service.transportRuntime.policy.LocalPortC
	fromURI, preferredIdentity := u.service.originatingSMSIdentities()
	req := sip.NewRequest(method, uri)
	req.AppendHeader(sip.NewHeader("Via", fmt.Sprintf("SIP/2.0/%s %s;branch=%s;rport", strings.ToUpper(registerTransportName(u.service.cfg, "")), formatRegisterViaHost(u.service.cfg.LocalIP, localPort), sip.GenerateBranchN(16))))
	req.AppendHeader(sip.NewHeader("From", "<"+fromURI+">;tag="+localTag))
	toVal := "<" + toTarget + ">"
	if remoteTag != "" {
		toVal += ";tag=" + remoteTag
	}
	req.AppendHeader(sip.NewHeader("To", toVal))
	req.AppendHeader(sip.NewHeader("Call-ID", callID))
	req.AppendHeader(sip.NewHeader("CSeq", fmt.Sprintf("%d %s", cseq, method)))
	req.AppendHeader(sip.NewHeader("Max-Forwards", "70"))

	if method != sip.INVITE && len(routeSet) > 0 {
		for _, r := range routeSet {
			req.AppendHeader(sip.NewHeader("Route", r))
		}
	} else {
		req.AppendHeader(sip.NewHeader("Route", "<sip:"+effectiveRouteAddr(u.service.cfg)+";lr>"))
	}

	if method == sip.INVITE {
		contactState := registerState{sipInstance: strings.TrimSpace(u.service.cfg.SIPInstanceURN)}
		req.AppendHeader(sip.NewHeader("Contact", buildIMSCoreContact(u.service.cfg, contactState, u.service.transportRuntime.policy.LocalPortS)))
		req.AppendHeader(sip.NewHeader("P-Preferred-Identity", "<"+preferredIdentity+">"))
		if !noICSIRef {
			req.AppendHeader(sip.NewHeader("P-Preferred-Service", "urn:urn-7:3gpp-service.ims.icsi.mmtel"))
			req.AppendHeader(sip.NewHeader("Accept-Contact", "*;+g.3gpp.icsi-ref=\""+encodedICSIRef(u.service.cfg.Template)+"\""))
		}
		req.AppendHeader(sip.NewHeader("Accept", imsUSSDContentType))
		req.AppendHeader(sip.NewHeader("Recv-Info", imsUSSDInfoPackage))
		req.AppendHeader(sip.NewHeader("Supported", "100rel,timer"))
		req.AppendHeader(sip.NewHeader("Allow", "INVITE,ACK,CANCEL,BYE,INFO,OPTIONS,UPDATE,PRACK"))
	} else if method == sip.MESSAGE {
		req.AppendHeader(sip.NewHeader("P-Preferred-Identity", "<"+preferredIdentity+">"))
		req.AppendHeader(sip.NewHeader("Accept", imsUSSDContentType))
	} else if method == sip.INFO {
		req.AppendHeader(sip.NewHeader("Info-Package", imsUSSDInfoPackage))
		req.AppendHeader(sip.NewHeader("Recv-Info", imsUSSDInfoPackage))
		req.AppendHeader(sip.NewHeader("Accept", imsUSSDContentType))
	}

	if userAgent := strings.TrimSpace(u.service.cfg.UserAgent); userAgent != "" {
		req.AppendHeader(sip.NewHeader("User-Agent", userAgent))
	}
	if pani := effectivePANI(u.service.cfg.Template); pani != "" {
		req.AppendHeader(sip.NewHeader("P-Access-Network-Info", pani))
	}
	if u.service.verifyHeader != "" {
		req.AppendHeader(sip.NewHeader("Security-Verify", u.service.verifyHeader))
	}
	if len(body) > 0 {
		if contentType == "" {
			contentType = imsUSSDContentType
		}
		req.AppendHeader(sip.NewHeader("Content-Type", contentType))
		if method == sip.INFO {
			req.AppendHeader(sip.NewHeader("Content-Disposition", "Info-Package"))
		} else if !noDisposition {
			req.AppendHeader(sip.NewHeader("Content-Disposition", "render;handling=optional"))
		}
		req.SetBody(body)
	}
	req.SetDestination(effectiveTransportAddr(u.service.cfg))
	req.SetTransport(strings.ToUpper(registerTransportName(u.service.cfg, "")))
	ensureSIPStreamFraming(req)
	return []byte(req.String()), nil
}

func waitFinalSIPResponseObj(ctx context.Context, responses <-chan *sip.Response, timeout time.Duration) (*sip.Response, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return nil, fmt.Errorf("timeout")
		case response, ok := <-responses:
			if !ok {
				return nil, fmt.Errorf("transport closed")
			}
			if response != nil && response.StatusCode >= 200 {
				return response, nil
			}
		}
	}
}

func formatSIPRejection(resp *sip.Response) string {
	if resp == nil {
		return "no response"
	}
	parts := []string{fmt.Sprintf("SIP %d %s", resp.StatusCode, strings.TrimSpace(resp.Reason))}
	if hdr := resp.GetHeader("Reason"); hdr != nil && strings.TrimSpace(hdr.Value()) != "" {
		parts = append(parts, "Reason: "+strings.TrimSpace(hdr.Value()))
	}
	if hdr := resp.GetHeader("Warning"); hdr != nil && strings.TrimSpace(hdr.Value()) != "" {
		parts = append(parts, "Warning: "+strings.TrimSpace(hdr.Value()))
	}
	if body := strings.TrimSpace(string(resp.Body())); body != "" {
		if len(body) > 200 {
			body = body[:200] + "..."
		}
		parts = append(parts, "Body: "+body)
	}
	return strings.Join(parts, " | ")
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
