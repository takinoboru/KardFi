package lpac

import (
	"bytes"
	"errors"
	"testing"
)

type fakeCardSession struct {
	reader string
	cmds   [][]byte
	resps  [][]byte
	closed bool
}

func (f *fakeCardSession) ReaderName() string { return f.reader }

func (f *fakeCardSession) TransmitRaw(apdu []byte) ([]byte, error) {
	idx := len(f.cmds)
	f.cmds = append(f.cmds, append([]byte(nil), apdu...))
	if idx >= len(f.resps) {
		return nil, errors.New("unexpected APDU")
	}
	return f.resps[idx], nil
}

func (f *fakeCardSession) Close() error {
	f.closed = true
	return nil
}

func TestParseActivationCode(t *testing.T) {
	ac, err := parseActivationCode("  LPA:1$smdp.example.com$MATCH-123\n ")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ac.SMDP.Host != "smdp.example.com" {
		t.Fatalf("got SMDP host %q, want smdp.example.com", ac.SMDP.Host)
	}
	if ac.MatchingID != "MATCH-123" {
		t.Fatalf("got MatchingID %q, want MATCH-123", ac.MatchingID)
	}
	if ac.IMEI == "" {
		t.Fatal("expected non-empty default IMEI")
	}

	ac2, err := parseActivationCode("LPA:1$rsp.truphone.com$QRCODE$1.3.6.1.4.1$SECRET99")
	if err != nil {
		t.Fatalf("unexpected error for OID+CC code: %v", err)
	}
	if ac2.OID != "1.3.6.1.4.1" || ac2.ConfirmationCode != "SECRET99" {
		t.Fatalf("got OID=%q CC=%q, want 1.3.6.1.4.1 / SECRET99", ac2.OID, ac2.ConfirmationCode)
	}

	for _, bad := range []string{"", "1$smdp$match", "LPA:1$$match", "LPA:1$smdp"} {
		if _, err := parseActivationCode(bad); err == nil {
			t.Fatalf("expected error for invalid code %q", bad)
		}
	}
}

func TestEngineLabel(t *testing.T) {
	if got := EngineLabel(""); got != NativeEngineLabel {
		t.Fatalf("got %q, want %q", got, NativeEngineLabel)
	}
	if got := EngineLabel("/nonexistent/path/to/lpac"); got != NativeEngineLabel {
		t.Fatalf("missing custom binary should fall back to native engine, got %q", got)
	}
	if !useNativeEngine("") || !useNativeEngine(NativeEngineLabel) {
		t.Fatal("expected empty and native label to select native engine")
	}
	if useNativeEngine("/usr/local/bin/lpac") {
		t.Fatal("explicit external path should not use native engine")
	}
}

func TestPCSCSmartCardChannelOpenClose(t *testing.T) {
	aid := []byte{0xA0, 0x00, 0x00, 0x05, 0x59, 0x10, 0x10}
	sess := &fakeCardSession{
		reader: "OMAPI: SIM1",
		resps: [][]byte{
			{0x01, 0x90, 0x00},             // MANAGE CHANNEL OPEN -> ch 1
			{0x6F, 0x02, 0x90, 0x00},       // SELECT AID
			{0xBF, 0x20, 0x00, 0x90, 0x00}, // STORE DATA
			{0x90, 0x00},                   // MANAGE CHANNEL CLOSE
		},
	}
	ch := newPCSCSmartCardChannel("OMAPI: SIM1")
	ch.sess = sess

	chID, err := ch.OpenLogicalChannel(aid)
	if err != nil {
		t.Fatalf("OpenLogicalChannel failed: %v", err)
	}
	if chID != 1 {
		t.Fatalf("got channel %d, want 1", chID)
	}

	wantOpen := []byte{0x00, 0x70, 0x00, 0x00, 0x01}
	if !bytes.Equal(sess.cmds[0], wantOpen) {
		t.Fatalf("cmd 0 = %X, want %X", sess.cmds[0], wantOpen)
	}
	wantSelect := append([]byte{0x01, 0xA4, 0x04, 0x00, byte(len(aid))}, aid...)
	if !bytes.Equal(sess.cmds[1], wantSelect) {
		t.Fatalf("cmd 1 = %X, want %X", sess.cmds[1], wantSelect)
	}

	resp, err := ch.Transmit([]byte{0x81, 0xE2, 0x91, 0x00, 0x00})
	if err != nil || !swOK(resp) {
		t.Fatalf("Transmit failed: resp=%X err=%v", resp, err)
	}

	if err := ch.CloseLogicalChannel(chID); err != nil {
		t.Fatalf("CloseLogicalChannel failed: %v", err)
	}
	wantClose := []byte{0x00, 0x70, 0x80, 0x01, 0x00}
	if !bytes.Equal(sess.cmds[3], wantClose) {
		t.Fatalf("cmd 3 = %X, want %X", sess.cmds[3], wantClose)
	}
	if err := ch.Disconnect(); err != nil || !sess.closed {
		t.Fatalf("Disconnect failed: closed=%v err=%v", sess.closed, err)
	}
}
