package qr

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"strings"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
	_ "golang.org/x/image/webp"
)

// Result holds the decoded QR payload and structured fields for KardFi actions.
type Result struct {
	Raw            string `json:"raw"`
	Type           string `json:"type"` // "sms", "lpa", "tel", "text"
	Recipient      string `json:"recipient,omitempty"`
	Body           string `json:"body,omitempty"`
	ActivationCode string `json:"activation_code,omitempty"`
	SMDP           string `json:"smdp,omitempty"`
	MatchingID     string `json:"matching_id,omitempty"`
	Peer           string `json:"peer,omitempty"`
}

// DecodeImageBytes decodes a QR code from PNG, JPEG, GIF, or WebP image bytes.
func DecodeImageBytes(data []byte) (Result, error) {
	if len(data) == 0 {
		return Result{}, errors.New("empty image data")
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return Result{}, fmt.Errorf("unsupported or invalid image: %w", err)
	}
	raw, err := decodeQRFromImage(img)
	if err != nil {
		return Result{}, err
	}
	return ParsePayload(raw), nil
}

func decodeQRFromImage(img image.Image) (string, error) {
	reader := qrcode.NewQRCodeReader()
	hints := map[gozxing.DecodeHintType]any{
		gozxing.DecodeHintType_TRY_HARDER:    true,
		gozxing.DecodeHintType_CHARACTER_SET: "UTF-8",
	}

	// Strategy 1: direct HybridBinarizer
	if txt, ok := tryDecode(reader, img, false, false, hints); ok {
		return txt, nil
	}
	// Strategy 2: padded white quiet zone (critical for tightly cropped screenshots)
	padded := addWhiteBorder(img, 28)
	if txt, ok := tryDecode(reader, padded, false, false, hints); ok {
		return txt, nil
	}
	// Strategy 3: GlobalHistogramBinarizer on padded image (helps with logos / uneven lighting)
	if txt, ok := tryDecode(reader, padded, true, false, hints); ok {
		return txt, nil
	}
	// Strategy 4: inverted luminance for dark-mode white-on-black QR codes
	if txt, ok := tryDecode(reader, padded, false, true, hints); ok {
		return txt, nil
	}
	return "", errors.New("no QR code detected in image")
}

func tryDecode(reader gozxing.Reader, img image.Image, globalHist, invert bool, hints map[gozxing.DecodeHintType]any) (string, bool) {
	src := gozxing.NewLuminanceSourceFromImage(img)
	if invert {
		src = src.Invert()
	}
	var bin gozxing.Binarizer
	if globalHist {
		bin = gozxing.NewGlobalHistgramBinarizer(src)
	} else {
		bin = gozxing.NewHybridBinarizer(src)
	}
	bmp, err := gozxing.NewBinaryBitmap(bin)
	if err != nil {
		return "", false
	}
	res, err := reader.Decode(bmp, hints)
	if err != nil || res == nil || strings.TrimSpace(res.GetText()) == "" {
		return "", false
	}
	return res.GetText(), true
}

func addWhiteBorder(src image.Image, pad int) image.Image {
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx()+pad*2, b.Dy()+pad*2))
	draw.Draw(dst, dst.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.Draw(dst, image.Rect(pad, pad, pad+b.Dx(), pad+b.Dy()), src, b.Min, draw.Over)
	return dst
}

// ParsePayload classifies a decoded QR string into lpa, sms, tel, or plain text.
func ParsePayload(raw string) Result {
	trimmed := strings.TrimSpace(raw)
	res := Result{
		Raw:  trimmed,
		Type: "text",
	}
	if trimmed == "" {
		return res
	}
	upper := strings.ToUpper(trimmed)

	// 1. eSIM LPA activation code: LPA:1$<smdp>$<matching_id>[$...]
	if strings.HasPrefix(upper, "LPA:1$") {
		parts := strings.Split(trimmed, "$")
		res.Type = "lpa"
		res.ActivationCode = trimmed
		if len(parts) >= 2 {
			res.SMDP = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			res.MatchingID = strings.TrimSpace(parts[2])
		}
		return res
	}

	// 2. SMSTO:<number>:<body...> (used by Google verification QR, etc.)
	if strings.HasPrefix(upper, "SMSTO:") {
		rest := trimmed[6:]
		idx := strings.IndexByte(rest, ':')
		res.Type = "sms"
		if idx >= 0 {
			res.Recipient = strings.TrimSpace(rest[:idx])
			res.Body = rest[idx+1:]
		} else {
			res.Recipient = strings.TrimSpace(rest)
		}
		return res
	}

	// 3. RFC 5724 sms:<number>?body=<urlencoded> or sms:<number>;body=<urlencoded> or sms:<number>:<body...>
	if strings.HasPrefix(upper, "SMS:") {
		rest := trimmed[4:]
		res.Type = "sms"
		if qIdx := strings.IndexAny(rest, "?&"); qIdx >= 0 {
			res.Recipient = strings.TrimSpace(strings.Split(rest[:qIdx], ";")[0])
			if vals, err := url.ParseQuery(rest[qIdx+1:]); err == nil {
				if body := vals.Get("body"); body != "" {
					res.Body = body
				}
			}
			return res
		}
		if semiIdx := strings.Index(strings.ToLower(rest), ";body="); semiIdx >= 0 {
			res.Recipient = strings.TrimSpace(rest[:semiIdx])
			rawBody := rest[semiIdx+6:]
			if decoded, err := url.QueryUnescape(rawBody); err == nil {
				res.Body = decoded
			} else {
				res.Body = rawBody
			}
			return res
		}
		if cIdx := strings.IndexByte(rest, ':'); cIdx >= 0 {
			res.Recipient = strings.TrimSpace(rest[:cIdx])
			res.Body = rest[cIdx+1:]
			return res
		}
		res.Recipient = strings.TrimSpace(rest)
		return res
	}

	// 4. tel:<number>
	if strings.HasPrefix(upper, "TEL:") {
		res.Type = "tel"
		res.Peer = strings.TrimSpace(trimmed[4:])
		return res
	}

	return res
}
