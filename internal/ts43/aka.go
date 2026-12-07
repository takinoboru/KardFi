package ts43

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"strings"

	"github.com/takinoboru/KardFi/internal/pcsc"
)

const (
	eapCodeRequest  = 1
	eapCodeResponse = 2
	eapTypeAKA      = 23

	akaSubtypeChallenge   = 1
	akaSubtypeSyncFailure = 4
	akaSubtypeClientError = 14

	attrRAND = 1
	attrAUTN = 2
	attrRES  = 3
	attrAUTS = 4
	attrMAC  = 11
)

// USIMAuthenticator executes 3GPP AKA (RAND, AUTN) authentication on a USIM.
type USIMAuthenticator interface {
	Authenticate(rand, autn []byte) (res, ck, ik, auts []byte, err error)
}

// PCSCUSIMAuthenticator bridges GSMA TS.43 EAP-AKA directly to KardFi's native PC/SC manager.
type PCSCUSIMAuthenticator struct {
	Mgr     *pcsc.Manager
	USIMAID string
}

func (a *PCSCUSIMAuthenticator) Authenticate(rand, autn []byte) (res, ck, ik, auts []byte, err error) {
	if a == nil || a.Mgr == nil {
		return nil, nil, nil, nil, errors.New("PC/SC manager is unavailable")
	}
	if len(rand) != 16 || len(autn) != 16 {
		return nil, nil, nil, nil, fmt.Errorf("invalid AKA challenge lengths (rand=%d, autn=%d)", len(rand), len(autn))
	}

	// Select USIM application if AID is provided so AUTHENTICATE targets the USIM ADF.
	if aid := strings.TrimSpace(a.USIMAID); aid != "" {
		aidBytes, decErr := hex.DecodeString(aid)
		if decErr == nil && len(aidBytes) > 0 {
			sel := fmt.Sprintf("00A40404%02X%s", len(aidBytes), strings.ToUpper(aid))
			if respHex, selErr := a.Mgr.ExchangeOne(sel); selErr != nil {
				return nil, nil, nil, nil, fmt.Errorf("select USIM AID failed: %w", selErr)
			} else if !strings.HasSuffix(respHex, "9000") {
				return nil, nil, nil, nil, fmt.Errorf("select USIM AID returned SW=%s", respHex[max(0, len(respHex)-4):])
			}
		}
	}

	// 3GPP TS 31.102 AUTHENTICATE (3G security context: P1=0x00, P2=0x81)
	cmd := make([]byte, 0, 5+1+16+1+16)
	cmd = append(cmd, 0x00, 0x88, 0x00, 0x81, 0x22)
	cmd = append(cmd, 0x10)
	cmd = append(cmd, rand...)
	cmd = append(cmd, 0x10)
	cmd = append(cmd, autn...)

	respHex, err := a.Mgr.ExchangeOne(strings.ToUpper(hex.EncodeToString(cmd)))
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("USIM AUTHENTICATE APDU failed: %w", err)
	}
	resp, err := hex.DecodeString(respHex)
	if err != nil || len(resp) < 2 {
		return nil, nil, nil, nil, errors.New("invalid USIM AUTHENTICATE response")
	}
	sw1, sw2 := resp[len(resp)-2], resp[len(resp)-1]
	if sw1 != 0x90 || sw2 != 0x00 {
		return nil, nil, nil, nil, fmt.Errorf("USIM AUTHENTICATE rejected with SW=%02X%02X", sw1, sw2)
	}
	body := resp[:len(resp)-2]
	if len(body) < 2 {
		return nil, nil, nil, nil, errors.New("empty USIM AUTHENTICATE payload")
	}

	switch body[0] {
	case 0xDB: // Successful 3G authentication: DB | L_RES | RES | L_CK | CK | L_IK | IK
		pos := 1
		readLV := func(label string) ([]byte, error) {
			if pos >= len(body) {
				return nil, fmt.Errorf("truncated %s length in USIM response", label)
			}
			l := int(body[pos])
			pos++
			if pos+l > len(body) {
				return nil, fmt.Errorf("truncated %s value in USIM response", label)
			}
			v := append([]byte(nil), body[pos:pos+l]...)
			pos += l
			return v, nil
		}
		res, err = readLV("RES")
		if err != nil {
			return nil, nil, nil, nil, err
		}
		ck, err = readLV("CK")
		if err != nil {
			return nil, nil, nil, nil, err
		}
		ik, err = readLV("IK")
		if err != nil {
			return nil, nil, nil, nil, err
		}
		return res, ck, ik, nil, nil
	case 0xDC: // Synchronization failure: DC | L_AUTS | AUTS
		l := int(body[1])
		if 2+l > len(body) {
			return nil, nil, nil, nil, errors.New("truncated AUTS in USIM response")
		}
		auts = append([]byte(nil), body[2:2+l]...)
		return nil, nil, nil, auts, nil
	default:
		return nil, nil, nil, nil, fmt.Errorf("unexpected USIM AUTHENTICATE tag 0x%02X", body[0])
	}
}

// EAPAKAChallenge holds parsed RFC 4187 EAP-Request/AKA-Challenge fields.
type EAPAKAChallenge struct {
	ID          byte
	Subtype     byte
	RAND        []byte
	AUTN        []byte
	MAC         []byte
	MACValueOff int
	Raw         []byte
}

func ParseEAPAKAChallenge(pkt []byte) (*EAPAKAChallenge, error) {
	if len(pkt) < 8 {
		return nil, fmt.Errorf("EAP packet too short (%d bytes)", len(pkt))
	}
	code := pkt[0]
	id := pkt[1]
	length := int(binary.BigEndian.Uint16(pkt[2:4]))
	if length < 8 || length > len(pkt) {
		return nil, fmt.Errorf("invalid EAP length %d (packet %d bytes)", length, len(pkt))
	}
	pkt = pkt[:length]
	if code != eapCodeRequest {
		return nil, fmt.Errorf("unexpected EAP code %d (expected Request=1)", code)
	}
	if pkt[4] != eapTypeAKA {
		return nil, fmt.Errorf("unsupported EAP type %d (expected AKA=23)", pkt[4])
	}
	subtype := pkt[5]
	ch := &EAPAKAChallenge{
		ID:      id,
		Subtype: subtype,
		Raw:     append([]byte(nil), pkt...),
	}
	pos := 8 // skip Code(1), ID(1), Length(2), Type(1), Subtype(1), Reserved(2)
	for pos+2 <= len(pkt) {
		attrType := pkt[pos]
		attrLenWords := int(pkt[pos+1])
		if attrLenWords == 0 {
			return nil, errors.New("invalid zero-length EAP-AKA attribute")
		}
		attrLen := attrLenWords * 4
		if pos+attrLen > len(pkt) {
			return nil, errors.New("truncated EAP-AKA attribute")
		}
		val := pkt[pos+2 : pos+attrLen]
		switch attrType {
		case attrRAND:
			if len(val) >= 18 {
				ch.RAND = append([]byte(nil), val[2:18]...)
			}
		case attrAUTN:
			if len(val) >= 18 {
				ch.AUTN = append([]byte(nil), val[2:18]...)
			}
		case attrMAC:
			if len(val) >= 18 {
				ch.MAC = append([]byte(nil), val[2:18]...)
				ch.MACValueOff = pos + 4
			}
		}
		pos += attrLen
	}
	if ch.Subtype == akaSubtypeChallenge && (len(ch.RAND) != 16 || len(ch.AUTN) != 16) {
		return nil, errors.New("EAP-AKA challenge missing AT_RAND or AT_AUTN")
	}
	return ch, nil
}

// DeriveKaut implements RFC 4187 Section 7 key derivation (MK -> FIPS 186-2 PRF -> K_aut).
func DeriveKaut(identity string, ik, ck []byte) []byte {
	h := sha1.New()
	h.Write([]byte(identity))
	h.Write(ik)
	h.Write(ck)
	mk := h.Sum(nil) // 20 bytes
	keyMat := fips186_2PRF(mk)
	return append([]byte(nil), keyMat[16:32]...)
}

// fips186_2PRF generates 160 bytes of key material from a 20-byte seed using
// FIPS 186-2 Change Notice 1 SHA-1 G(t, c) as specified in RFC 4187 Appendix A.
func fips186_2PRF(mk []byte) []byte {
	var xkey [20]byte
	copy(xkey[:], mk)
	out := make([]byte, 0, 160)
	for j := 0; j < 4; j++ {
		for i := 0; i < 2; i++ {
			w := sha1G(xkey[:])
			out = append(out, w[:]...)
			// xkey = (1 + xkey + w) mod 2^160
			carry := uint32(1)
			for k := 19; k >= 0; k-- {
				sum := uint32(xkey[k]) + uint32(w[k]) + carry
				xkey[k] = byte(sum & 0xFF)
				carry = sum >> 8
			}
		}
	}
	return out
}

// sha1G computes one raw SHA-1 compression block G(t, c) with c padded with zero bytes to 64 bytes.
func sha1G(c []byte) [20]byte {
	var block [64]byte
	copy(block[:], c)
	var w [80]uint32
	for i := 0; i < 16; i++ {
		w[i] = binary.BigEndian.Uint32(block[i*4 : i*4+4])
	}
	for i := 16; i < 80; i++ {
		w[i] = bits.RotateLeft32(w[i-3]^w[i-8]^w[i-14]^w[i-16], 1)
	}
	h0 := uint32(0x67452301)
	h1 := uint32(0xEFCDAB89)
	h2 := uint32(0x98BADCFE)
	h3 := uint32(0x10325476)
	h4 := uint32(0xC3D2E1F0)
	a, b, cc, d, e := h0, h1, h2, h3, h4
	for i := 0; i < 80; i++ {
		var f, k uint32
		switch {
		case i < 20:
			f = (b & cc) | ((^b) & d)
			k = 0x5A827999
		case i < 40:
			f = b ^ cc ^ d
			k = 0x6ED9EBA1
		case i < 60:
			f = (b & cc) | (b & d) | (cc & d)
			k = 0x8F1BBCDC
		default:
			f = b ^ cc ^ d
			k = 0xCA62C1D6
		}
		temp := bits.RotateLeft32(a, 5) + f + e + k + w[i]
		e = d
		d = cc
		cc = bits.RotateLeft32(b, 30)
		b = a
		a = temp
	}
	var out [20]byte
	binary.BigEndian.PutUint32(out[0:4], h0+a)
	binary.BigEndian.PutUint32(out[4:8], h1+b)
	binary.BigEndian.PutUint32(out[8:12], h2+cc)
	binary.BigEndian.PutUint32(out[12:16], h3+d)
	binary.BigEndian.PutUint32(out[16:20], h4+e)
	return out
}

func VerifyEAPMAC(ch *EAPAKAChallenge, kaut []byte) bool {
	if ch == nil || len(ch.MAC) != 16 || ch.MACValueOff <= 0 || ch.MACValueOff+16 > len(ch.Raw) {
		return false
	}
	copyPkt := append([]byte(nil), ch.Raw...)
	for i := 0; i < 16; i++ {
		copyPkt[ch.MACValueOff+i] = 0
	}
	mac := hmac.New(sha1.New, kaut)
	mac.Write(copyPkt)
	expected := mac.Sum(nil)[:16]
	return subtle.ConstantTimeCompare(expected, ch.MAC) == 1
}

// BuildEAPAKAResponse constructs an RFC 4187 EAP-Response/AKA-Challenge with AT_RES and AT_MAC.
func BuildEAPAKAResponse(id byte, res, kaut []byte) []byte {
	// AT_RES: Type(1) + LenWords(1) + RES_BitLen(2) + RES + zero padding to 4-byte multiple
	resTotal := 4 + len(res)
	if rem := resTotal % 4; rem != 0 {
		resTotal += 4 - rem
	}
	resAttr := make([]byte, resTotal)
	resAttr[0] = attrRES
	resAttr[1] = byte(resTotal / 4)
	binary.BigEndian.PutUint16(resAttr[2:4], uint16(len(res)*8))
	copy(resAttr[4:], res)

	// AT_MAC: Type(1) + LenWords(5 => 20 bytes) + Reserved(2) + MAC(16)
	macAttr := make([]byte, 20)
	macAttr[0] = attrMAC
	macAttr[1] = 5

	totalLen := 8 + len(resAttr) + len(macAttr)
	pkt := make([]byte, totalLen)
	pkt[0] = eapCodeResponse
	pkt[1] = id
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[4] = eapTypeAKA
	pkt[5] = akaSubtypeChallenge
	copy(pkt[8:], resAttr)
	macOffset := 8 + len(resAttr)
	copy(pkt[macOffset:], macAttr)

	mac := hmac.New(sha1.New, kaut)
	mac.Write(pkt)
	copy(pkt[macOffset+4:macOffset+20], mac.Sum(nil)[:16])
	return pkt
}

// BuildEAPAKASyncFailure constructs an RFC 4187 EAP-Response/AKA-Synchronization-Failure with AT_AUTS.
func BuildEAPAKASyncFailure(id byte, auts []byte) []byte {
	// AT_AUTS: Type(4) + LenWords(4 => 16 bytes) + AUTS(14 bytes)
	autsAttr := make([]byte, 16)
	autsAttr[0] = attrAUTS
	autsAttr[1] = 4
	copy(autsAttr[2:], auts)

	totalLen := 8 + len(autsAttr)
	pkt := make([]byte, totalLen)
	pkt[0] = eapCodeResponse
	pkt[1] = id
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[4] = eapTypeAKA
	pkt[5] = akaSubtypeSyncFailure
	copy(pkt[8:], autsAttr)
	return pkt
}
