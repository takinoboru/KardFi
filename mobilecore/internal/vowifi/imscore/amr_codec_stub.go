//go:build (!ios && (!darwin || !arm64 || !amrcodec)) || (ios && !arm64)

package imscore

import (
	"encoding/binary"
	"fmt"
	"sync"

	amrnb "github.com/VoiceBlender/goamr-nb"
)

// amrNBCodec provides a pure-Go, zero-CGO RFC 4867 AMR-NB (3GPP TS 26.090)
// encoder and decoder so VoWiFi calls work on macOS, Windows, and Linux
// without external C libraries.
type amrNBCodec struct {
	mu  sync.Mutex
	enc *amrnb.Encoder
	dec *amrnb.Decoder
}

func AMRNBAvailable() bool { return true }

func newAMRNBCodec() (*amrNBCodec, error) {
	enc, err := amrnb.NewEncoder(amrnb.EncoderConfig{
		Mode:         amrnb.Mode1220,
		OctetAligned: true,
	})
	if err != nil {
		return nil, fmt.Errorf("imscore: initialize pure-Go AMR-NB encoder: %w", err)
	}
	dec := amrnb.NewDecoder(amrnb.DecoderConfig{
		OctetAligned: true,
	})
	return &amrNBCodec{enc: enc, dec: dec}, nil
}

func (c *amrNBCodec) encode(pcm []byte) ([]byte, error) {
	if len(pcm) != 320 {
		return nil, fmt.Errorf("imscore: AMR-NB requires 160 PCM samples, got %d bytes", len(pcm))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.enc == nil {
		return nil, fmt.Errorf("imscore: AMR-NB encoder is closed")
	}
	var samples [160]int16
	for i := range samples {
		samples[i] = int16(binary.LittleEndian.Uint16(pcm[i*2:]))
	}
	payload, err := c.enc.Encode(samples[:])
	if err != nil {
		return nil, fmt.Errorf("imscore: AMR-NB encode: %w", err)
	}
	return payload, nil
}

func (c *amrNBCodec) decode(payload []byte) ([]byte, error) {
	if len(payload) < 2 {
		return nil, fmt.Errorf("imscore: truncated AMR-NB RTP payload")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dec == nil {
		return nil, fmt.Errorf("imscore: AMR-NB decoder is closed")
	}
	samples, err := c.dec.Decode(payload)
	if err != nil {
		return nil, fmt.Errorf("imscore: AMR-NB decode: %w", err)
	}
	pcm := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(s))
	}
	return pcm, nil
}

func (c *amrNBCodec) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.enc = nil
	c.dec = nil
	c.mu.Unlock()
}
