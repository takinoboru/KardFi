package ts43

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

type fakeUSIM struct {
	res []byte
	ck  []byte
	ik  []byte
}

func (f *fakeUSIM) Authenticate(rand, autn []byte) ([]byte, []byte, []byte, []byte, error) {
	return f.res, f.ck, f.ik, nil, nil
}

func buildMockAKAChallenge(id byte, rand16, autn16, kaut []byte) []byte {
	pkt := make([]byte, 8+20+20+20)
	pkt[0] = eapCodeRequest
	pkt[1] = id
	binary.BigEndian.PutUint16(pkt[2:4], uint16(len(pkt)))
	pkt[4] = eapTypeAKA
	pkt[5] = akaSubtypeChallenge

	// AT_RAND (20 bytes)
	pkt[8] = attrRAND
	pkt[9] = 5
	copy(pkt[12:28], rand16)
	// AT_AUTN (20 bytes)
	pkt[28] = attrAUTN
	pkt[29] = 5
	copy(pkt[32:48], autn16)
	// AT_MAC (20 bytes)
	pkt[48] = attrMAC
	pkt[49] = 5

	mac := hmac.New(sha1.New, kaut)
	mac.Write(pkt)
	copy(pkt[52:68], mac.Sum(nil)[:16])
	return pkt
}

func TestEAPAKAChallengeResponseAndMACVerification(t *testing.T) {
	identity := "0310260123456789@nai.epc.mnc260.mcc310.3gppnetwork.org"
	rand16 := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	autn16 := []byte{16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5, 4, 3, 2, 1}
	res8 := []byte{0xAA, 0xBB, 0xCC, 0xDD, 0x11, 0x22, 0x33, 0x44}
	ck16 := []byte{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1A, 0x1B, 0x1C, 0x1D, 0x1E, 0x1F}
	ik16 := []byte{0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x29, 0x2A, 0x2B, 0x2C, 0x2D, 0x2E, 0x2F}

	kaut := DeriveKaut(identity, ik16, ck16)
	if len(kaut) != 16 {
		t.Fatalf("expected 16-byte K_aut, got %d", len(kaut))
	}

	rawChallenge := buildMockAKAChallenge(7, rand16, autn16, kaut)
	ch, err := ParseEAPAKAChallenge(rawChallenge)
	if err != nil {
		t.Fatalf("ParseEAPAKAChallenge failed: %v", err)
	}
	if !VerifyEAPMAC(ch, kaut) {
		t.Fatal("expected valid AT_MAC verification")
	}

	respPkt := BuildEAPAKAResponse(ch.ID, res8, kaut)
	if respPkt[0] != eapCodeResponse || respPkt[1] != 7 || respPkt[4] != eapTypeAKA || respPkt[5] != akaSubtypeChallenge {
		t.Fatalf("unexpected EAP response header: %x", respPkt[:8])
	}
	// Verify AT_MAC inside our response packet!
	verifyCopy := append([]byte(nil), respPkt...)
	macOffset := len(verifyCopy) - 16
	gotMAC := append([]byte(nil), verifyCopy[macOffset:]...)
	for i := macOffset; i < len(verifyCopy); i++ {
		verifyCopy[i] = 0
	}
	m := hmac.New(sha1.New, kaut)
	m.Write(verifyCopy)
	wantMAC := m.Sum(nil)[:16]
	for i := range wantMAC {
		if gotMAC[i] != wantMAC[i] {
			t.Fatalf("response AT_MAC mismatch: got %x want %x", gotMAC, wantMAC)
		}
	}
}

func TestValidatePublicHTTPSURL(t *testing.T) {
	if err := ValidatePublicHTTPSURL("https://eas3.msg.t-mobile.com/entitlement"); err != nil {
		t.Fatalf("expected valid public https URL, got %v", err)
	}
	for _, bad := range []string{
		"http://eas3.msg.t-mobile.com",
		"https://127.0.0.1/e911",
		"https://localhost/e911",
		"https://192.168.1.1/e911",
		"javascript:alert(1)",
	} {
		if err := ValidatePublicHTTPSURL(bad); err == nil {
			t.Fatalf("expected URL %q to be rejected", bad)
		}
	}
}

func TestTS43PayloadWebSheetParsing(t *testing.T) {
	payload := `{
		"VERS": {"version": "1", "validity": "86400"},
		"TOKEN": {"token": "abc123"},
		"APPLICATION": {
			"ap2004": {
				"EntitlementStatus": 4,
				"ProvStatus": 0,
				"TC_Status": 0,
				"AddrStatus": 0,
				"ServiceFlow_URL": "https://e911.t-mobile.com/websheet",
				"ServiceFlow_UserData": "entitlement_token=xyz"
			}
		}
	}`
	res := &CheckResult{EntitlementStatus: -1, ProvStatus: -1, TCStatus: -1, AddrStatus: -1}
	parseTS43Payload([]byte(payload), "ap2004", res)
	if !res.NeedsWebSheet {
		t.Fatal("expected NeedsWebSheet=true")
	}
	if res.ServiceFlowURL != "https://e911.t-mobile.com/websheet" || res.ServiceFlowUserData != "entitlement_token=xyz" {
		t.Fatalf("unexpected websheet fields: url=%q data=%q", res.ServiceFlowURL, res.ServiceFlowUserData)
	}
	if !res.TokenPresent || res.AddrStatus != 0 || res.TCStatus != 0 {
		t.Fatalf("unexpected status parse: %+v", res)
	}
}

func TestTS43EndToEndMockServer(t *testing.T) {
	identity := "0310260123456789@nai.epc.mnc260.mcc310.3gppnetwork.org"
	rand16 := make([]byte, 16)
	autn16 := make([]byte, 16)
	res8 := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	ck16 := make([]byte, 16)
	ik16 := make([]byte, 16)
	kaut := DeriveKaut(identity, ik16, ck16)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("eap-relay-packet") == "" {
			ch := buildMockAKAChallenge(1, rand16, autn16, kaut)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"eap-relay-packet": base64.StdEncoding.EncodeToString(ch),
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"TOKEN": map[string]any{"token": "tok"},
			"APPLICATION": map[string]any{
				"ap2004": map[string]any{
					"EntitlementStatus": 1,
					"ProvStatus":        1,
					"TC_Status":         1,
					"AddrStatus":        1,
				},
			},
		})
	}))
	defer srv.Close()

	// Exercise the EAP relay parsing + response round trip directly via client helpers.
	status, body, err := doTS43GET(context.Background(), srv.Client(), srv.URL, nil)
	if err != nil || status != 200 {
		t.Fatalf("initial GET failed: status=%d err=%v", status, err)
	}
	b64 := extractEAPRelayPacket(body)
	if b64 == "" {
		t.Fatal("expected eap-relay-packet in challenge")
	}
	raw, _ := base64.StdEncoding.DecodeString(b64)
	ch, err := ParseEAPAKAChallenge(raw)
	if err != nil || !VerifyEAPMAC(ch, kaut) {
		t.Fatalf("challenge verify failed: err=%v", err)
	}
	f := &fakeUSIM{res: res8, ck: ck16, ik: ik16}
	rBytes, ck, ik, _, _ := f.Authenticate(ch.RAND, ch.AUTN)
	reply := BuildEAPAKAResponse(ch.ID, rBytes, DeriveKaut(identity, ik, ck))
	if len(reply) == 0 {
		t.Fatal("empty AKA reply")
	}
}
