package imscore

import (
	"testing"

	"github.com/emiago/sipgo/sip"
)

func TestUSSIXMLRoundTripAndNamespacedParse(t *testing.T) {
	raw := encodeUSSIXML("en", "*123#")
	text, lang, errCode, ok := parseUSSIXML(raw)
	if !ok || text != "*123#" || lang != "en" || errCode != "" {
		t.Fatalf("unexpected round-trip result: ok=%v text=%q lang=%q err=%q", ok, text, lang, errCode)
	}

	namespaced := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<ussd-data xmlns="http://uri.etsi.org/ngn/params/xml/simservs/ussd">
  <language>en</language>
  <ussd-string>1. GigaLife
2. Balance &amp; Services</ussd-string>
</ussd-data>`)
	text, lang, errCode, ok = parseUSSIXML(namespaced)
	if !ok || lang != "en" || errCode != "" || text != "1. GigaLife\n2. Balance & Services" {
		t.Fatalf("unexpected namespaced parse: ok=%v text=%q lang=%q err=%q", ok, text, lang, errCode)
	}
}

func TestBuildUSSITargetURIParsesWithSipgo(t *testing.T) {
	target, err := buildUSSITargetURI("*123#", "ims.mnc003.mcc515.3gppnetwork.org")
	if err != nil {
		t.Fatalf("buildUSSITargetURI failed: %v", err)
	}
	var uri sip.Uri
	if err := sip.ParseUri(target, &uri); err != nil {
		t.Fatalf("sip.ParseUri(%q) failed: %v", target, err)
	}
	if uri.Host != "ims.mnc003.mcc515.3gppnetwork.org" {
		t.Fatalf("unexpected host: %q", uri.Host)
	}
	t.Logf("serialized URI: %s (User=%q)", uri.String(), uri.User)
}
