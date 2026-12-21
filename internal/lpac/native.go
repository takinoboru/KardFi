package lpac

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/damonto/euicc-go/driver"
	"github.com/damonto/euicc-go/lpa"
	sgp22 "github.com/damonto/euicc-go/v2"
	"github.com/takinoboru/KardFi/internal/pcsc"
)

const (
	// NativeEngineLabel identifies KardFi's built-in pure-Go GSMA SGP.22 LPA engine.
	NativeEngineLabel = "built-in (euicc-go)"

	defaultLPAIMEI   = "358970100000001"
	maxLogicalChan   = 19
	defaultHTTPTime  = 60 * time.Second
	downloadDeadline = 2 * time.Minute
)

// EngineLabel returns an explicit installed external lpac binary if configured
// and found; otherwise it returns NativeEngineLabel so eSIM management works
// out of the box without any external binary.
func EngineLabel(customPath string) string {
	if p := strings.TrimSpace(customPath); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return NativeEngineLabel
}

type pcscSmartCardChannel struct {
	readerName     string
	openFn         func(string) (pcsc.CardSession, error)
	sess           pcsc.CardSession
	logicalChannel byte
}

var _ driver.SmartCardChannel = (*pcscSmartCardChannel)(nil)

func newPCSCSmartCardChannel(readerName string) *pcscSmartCardChannel {
	return &pcscSmartCardChannel{
		readerName: readerName,
		openFn:     pcsc.Open,
	}
}

func (c *pcscSmartCardChannel) Connect() error {
	if c.sess != nil {
		return nil
	}
	openFn := c.openFn
	if openFn == nil {
		openFn = pcsc.Open
	}
	sess, err := openFn(c.readerName)
	if err != nil {
		return err
	}
	c.sess = sess
	return nil
}

func (c *pcscSmartCardChannel) Disconnect() error {
	if c.sess == nil {
		return nil
	}
	err := c.sess.Close()
	c.sess = nil
	c.logicalChannel = 0
	return err
}

func (c *pcscSmartCardChannel) OpenLogicalChannel(aid []byte) (byte, error) {
	if c.sess == nil {
		return 0, errors.New("smart card session is not connected")
	}
	if len(aid) == 0 || len(aid) > 255 {
		return 0, fmt.Errorf("invalid AID length: %d", len(aid))
	}

	openResp, err := c.Transmit([]byte{0x00, 0x70, 0x00, 0x00, 0x01})
	if err != nil {
		return 0, fmt.Errorf("open logical channel: %w", err)
	}
	if len(openResp) < 3 || !swOK(openResp) {
		return 0, fmt.Errorf("open logical channel unexpected response: %s", strings.ToUpper(hex.EncodeToString(openResp)))
	}
	chID := openResp[0]
	if chID == 0 || chID > maxLogicalChan {
		return 0, fmt.Errorf("invalid logical channel %d", chID)
	}

	cla, err := logicalCLA(0x00, chID)
	if err != nil {
		_ = c.CloseLogicalChannel(chID)
		return 0, err
	}
	sel := make([]byte, 0, 5+len(aid))
	sel = append(sel, cla, 0xA4, 0x04, 0x00, byte(len(aid)))
	sel = append(sel, aid...)

	selResp, err := c.Transmit(sel)
	if err != nil {
		_ = c.CloseLogicalChannel(chID)
		return 0, fmt.Errorf("select ISD-R AID: %w", err)
	}
	if len(selResp) < 2 || (!swOK(selResp) && !swHasMore(selResp)) {
		_ = c.CloseLogicalChannel(chID)
		return 0, fmt.Errorf("select ISD-R AID rejected: %s", strings.ToUpper(hex.EncodeToString(selResp)))
	}
	// Drain any trailing GET RESPONSE bytes if SELECT AID returned 61xx
	for swHasMore(selResp) {
		le := selResp[len(selResp)-1]
		selResp, err = c.Transmit([]byte{cla, 0xC0, 0x00, 0x00, le})
		if err != nil {
			_ = c.CloseLogicalChannel(chID)
			return 0, fmt.Errorf("select ISD-R GET RESPONSE: %w", err)
		}
		if len(selResp) < 2 || (!swOK(selResp) && !swHasMore(selResp)) {
			_ = c.CloseLogicalChannel(chID)
			return 0, fmt.Errorf("select ISD-R GET RESPONSE rejected: %s", strings.ToUpper(hex.EncodeToString(selResp)))
		}
	}

	c.logicalChannel = chID
	return chID, nil
}

func (c *pcscSmartCardChannel) Transmit(command []byte) ([]byte, error) {
	if c.sess == nil {
		return nil, errors.New("smart card session is not connected")
	}
	if len(command) < 4 {
		return nil, fmt.Errorf("APDU too short (%d bytes)", len(command))
	}
	resp, err := c.sess.TransmitRaw(command)
	if err != nil {
		return nil, err
	}
	if len(resp) >= 2 && resp[len(resp)-2] == 0x6C {
		sw2 := resp[len(resp)-1]
		var retry []byte
		if len(command) == 4 {
			retry = append(append([]byte{}, command...), sw2)
		} else {
			retry = append([]byte{}, command...)
			retry[len(retry)-1] = sw2
		}
		resp, err = c.sess.TransmitRaw(retry)
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func (c *pcscSmartCardChannel) CloseLogicalChannel(channel byte) error {
	if c.sess == nil || channel == 0 {
		return nil
	}
	resp, err := c.sess.TransmitRaw([]byte{0x00, 0x70, 0x80, channel, 0x00})
	if c.logicalChannel == channel {
		c.logicalChannel = 0
	}
	if err != nil {
		return err
	}
	if len(resp) >= 2 && !swOK(resp) {
		return fmt.Errorf("close logical channel %d: %s", channel, strings.ToUpper(hex.EncodeToString(resp)))
	}
	return nil
}

func logicalCLA(baseCLA, ch byte) (byte, error) {
	if ch < 4 {
		return (baseCLA & 0x9C) | ch, nil
	}
	if ch <= maxLogicalChan {
		return (baseCLA & 0xB0) | 0x40 | (ch - 4), nil
	}
	return 0, fmt.Errorf("logical channel %d exceeds limit %d", ch, maxLogicalChan)
}

func swOK(resp []byte) bool {
	return len(resp) >= 2 && resp[len(resp)-2] == 0x90 && resp[len(resp)-1] == 0x00
}

func swHasMore(resp []byte) bool {
	return len(resp) >= 2 && resp[len(resp)-2] == 0x61
}

func newNativeClient(readerName string) (*lpa.Client, error) {
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ch := newPCSCSmartCardChannel(readerName)
	return lpa.New(&lpa.Options{
		Channel: ch,
		Logger:  discardLogger,
		Timeout: defaultHTTPTime,
	})
}

func parseActivationCode(raw string) (*lpa.ActivationCode, error) {
	code := strings.ReplaceAll(strings.TrimSpace(raw), "\r", "")
	code = strings.ReplaceAll(code, "\n", "")
	if !strings.HasPrefix(code, "LPA:1$") {
		return nil, fmt.Errorf("激活码格式应以 LPA:1$ 开头")
	}
	parts := strings.Split(code, "$")
	if len(parts) < 3 {
		return nil, fmt.Errorf("无法解析激活码中的 SM-DP+ 地址或匹配码")
	}
	smdpHost := strings.TrimSpace(parts[1])
	if smdpHost == "" {
		return nil, fmt.Errorf("无法解析激活码中的 SM-DP+ 地址")
	}
	smdpURL, err := url.Parse("https://" + smdpHost)
	if err != nil || smdpURL.Host == "" {
		return nil, fmt.Errorf("激活码中的 SM-DP+ 地址无效: %s", smdpHost)
	}
	ac := &lpa.ActivationCode{
		SMDP:       smdpURL,
		MatchingID: strings.TrimSpace(parts[2]),
		IMEI:       defaultLPAIMEI,
	}
	if len(parts) >= 4 {
		ac.OID = strings.TrimSpace(parts[3])
	}
	if len(parts) >= 5 {
		ac.ConfirmationCode = strings.TrimSpace(parts[4])
	}
	return ac, nil
}

// ListProfilesNative lists all eSIM profiles on the eUICC card using the pure-Go SGP.22 LPA.
func ListProfilesNative(readerName string) ([]Profile, error) {
	client, err := newNativeClient(readerName)
	if err != nil {
		return nil, err
	}
	defer client.Close()

	infos, err := client.ListProfile(nil, nil)
	if err != nil {
		return nil, err
	}
	out := make([]Profile, 0, len(infos))
	for _, info := range infos {
		if info == nil {
			continue
		}
		state := "disabled"
		if info.ProfileState == sgp22.ProfileEnabled {
			state = "enabled"
		}
		out = append(out, Profile{
			ICCID:               info.ICCID.String(),
			State:               state,
			Nickname:            info.ProfileNickname,
			ServiceProviderName: info.ServiceProviderName,
			ProfileName:         info.ProfileName,
			ISDPAID:             info.ISDPAID.String(),
		})
	}
	return out, nil
}

// EnableProfileNative activates the specified ICCID on the eUICC card using the pure-Go SGP.22 LPA.
func EnableProfileNative(readerName, iccid string) error {
	parsed, err := sgp22.NewICCID(strings.TrimSpace(iccid))
	if err != nil {
		return fmt.Errorf("无效的 ICCID %q: %w", iccid, err)
	}
	client, err := newNativeClient(readerName)
	if err != nil {
		return err
	}
	defer client.Close()

	// Try refresh=false first (matching lpac CLI default on PC/SC readers without a modem);
	// fall back to refresh=true if the card rejects refresh=false.
	if err := client.EnableProfile(parsed, false); err != nil {
		return client.EnableProfile(parsed, true)
	}
	return nil
}

// DownloadProfileNative downloads and installs an eSIM profile from an LPA:1$... activation code.
func DownloadProfileNative(ctx context.Context, readerName, activationCode string) error {
	ac, err := parseActivationCode(activationCode)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, downloadDeadline)
	defer cancel()

	client, err := newNativeClient(readerName)
	if err != nil {
		return err
	}
	defer client.Close()

	_, err = client.DownloadProfile(ctx, ac, &lpa.DownloadOptions{
		OnConfirm: func(_ *sgp22.ProfileInfo) bool {
			return true
		},
		OnEnterConfirmationCode: func() string {
			return ac.ConfirmationCode
		},
	})
	return err
}
