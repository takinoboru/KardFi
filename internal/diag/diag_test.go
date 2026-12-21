package diag

import "testing"

func TestDeriveEPDG(t *testing.T) {
	if got := DeriveEPDG("262", "01"); got != "epdg.epc.mnc001.mcc262.pub.3gppnetwork.org" {
		t.Fatalf("got %q", got)
	}
	if got := DeriveEPDG("515", "66"); got != "epdg.epc.mnc066.mcc515.pub.3gppnetwork.org" {
		t.Fatalf("got %q", got)
	}
	if got := DeriveEPDG("", "01"); got != "" {
		t.Fatalf("expected empty for missing MCC, got %q", got)
	}
}

func TestIsFakeIPString(t *testing.T) {
	for _, ip := range []string{"198.18.0.1", "198.18.1.25", "198.19.255.1"} {
		if !isFakeIPString(ip) {
			t.Errorf("expected %s to be Fake-IP", ip)
		}
	}
	for _, ip := range []string{"109.237.187.145", "198.17.1.1", "198.20.1.1", "invalid", ""} {
		if isFakeIPString(ip) {
			t.Errorf("expected %s NOT to be Fake-IP", ip)
		}
	}
}
