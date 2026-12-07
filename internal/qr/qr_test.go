package qr

import (
	"bytes"
	"image/png"
	"testing"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
)

func encodeTestQR(t *testing.T, text string) []byte {
	t.Helper()
	w := qrcode.NewQRCodeWriter()
	bmp, err := w.Encode(text, gozxing.BarcodeFormat_QR_CODE, 260, 260, nil)
	if err != nil {
		t.Fatalf("encode QR: %v", err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, bmp); err != nil {
		t.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func TestDecodeAndParseSMSTO(t *testing.T) {
	img := encodeTestQR(t, "SMSTO:+447786209730:G-123456 verify token:abc")
	res, err := DecodeImageBytes(img)
	if err != nil {
		t.Fatalf("DecodeImageBytes: %v", err)
	}
	if res.Type != "sms" || res.Recipient != "+447786209730" || res.Body != "G-123456 verify token:abc" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestDecodeAndParseRFC5724SMS(t *testing.T) {
	img := encodeTestQR(t, "sms:+16505550199?body=Verify%20Code%20998877")
	res, err := DecodeImageBytes(img)
	if err != nil {
		t.Fatalf("DecodeImageBytes: %v", err)
	}
	if res.Type != "sms" || res.Recipient != "+16505550199" || res.Body != "Verify Code 998877" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestDecodeAndParseLPA(t *testing.T) {
	img := encodeTestQR(t, "LPA:1$smdp.example.com$MATCH-12345-ABCDE")
	res, err := DecodeImageBytes(img)
	if err != nil {
		t.Fatalf("DecodeImageBytes: %v", err)
	}
	if res.Type != "lpa" || res.SMDP != "smdp.example.com" || res.MatchingID != "MATCH-12345-ABCDE" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestDecodeAndParseTel(t *testing.T) {
	img := encodeTestQR(t, "tel:+63285328888")
	res, err := DecodeImageBytes(img)
	if err != nil {
		t.Fatalf("DecodeImageBytes: %v", err)
	}
	if res.Type != "tel" || res.Peer != "+63285328888" {
		t.Fatalf("unexpected result: %+v", res)
	}
}
