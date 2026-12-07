package main

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/takinoboru/KardFi/internal/store"
	"github.com/takinoboru/KardFi/internal/stt"
	mobilecore "proletarius.local/core"
)

const (
	pcmSampleRate = 8000
	pcmChannels   = 1
	pcmBitDepth   = 16
	pcmFrameBytes = 320 // 20 ms @ 8 kHz, mono, signed 16-bit LE
)

type wavRecorder struct {
	mu        sync.Mutex
	file      *os.File
	path      string
	filename  string
	dataBytes uint32
	closed    bool
}

func newWAVRecorder(dir, callID string) (*wavRecorder, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	short := sanitizeShortID(callID)
	filename := fmt.Sprintf("%s_%s.wav", time.Now().Format("20060102_150405"), short)
	fullPath := filepath.Join(dir, filename)
	f, err := os.OpenFile(fullPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return nil, err
	}
	// Write 44-byte placeholder WAV header; finalized on Close().
	if _, err := f.Write(buildWAVHeader(0)); err != nil {
		_ = f.Close()
		_ = os.Remove(fullPath)
		return nil, err
	}
	return &wavRecorder{
		file:     f,
		path:     fullPath,
		filename: filename,
	}, nil
}

func buildWAVHeader(dataBytes uint32) []byte {
	hdr := make([]byte, 44)
	copy(hdr[0:4], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:8], 36+dataBytes)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16) // PCM fmt chunk size
	binary.LittleEndian.PutUint16(hdr[20:22], 1)  // PCM linear format
	binary.LittleEndian.PutUint16(hdr[22:24], pcmChannels)
	binary.LittleEndian.PutUint32(hdr[24:28], pcmSampleRate)
	binary.LittleEndian.PutUint32(hdr[28:32], pcmSampleRate*pcmChannels*(pcmBitDepth/8))
	binary.LittleEndian.PutUint16(hdr[32:34], pcmChannels*(pcmBitDepth/8))
	binary.LittleEndian.PutUint16(hdr[34:36], pcmBitDepth)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataBytes)
	return hdr
}

func (r *wavRecorder) WritePCM(pcm []byte) {
	if r == nil || len(pcm) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.file == nil {
		return
	}
	n, err := r.file.Write(pcm)
	if err == nil && n > 0 {
		r.dataBytes += uint32(n)
	}
}

// Close finalizes the WAV header and returns the filename if audio was recorded.
// Empty recordings (0 bytes of PCM) are deleted automatically.
func (r *wavRecorder) Close() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		if r.dataBytes > 0 {
			return r.filename
		}
		return ""
	}
	r.closed = true
	if r.file == nil {
		return ""
	}
	if r.dataBytes == 0 {
		_ = r.file.Close()
		_ = os.Remove(r.path)
		r.file = nil
		return ""
	}
	_, _ = r.file.Seek(0, io.SeekStart)
	_, _ = r.file.Write(buildWAVHeader(r.dataBytes))
	_ = r.file.Sync()
	_ = r.file.Close()
	r.file = nil
	return r.filename
}

func sanitizeShortID(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			b.WriteRune(r)
			if b.Len() >= 8 {
				break
			}
		}
	}
	if b.Len() >= 4 {
		return b.String()
	}
	var buf [4]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

type activeCallTrack struct {
	callID        string
	iccid         string
	direction     string
	peer          string
	codec         string
	state         string
	startedAt     time.Time
	answeredAt    time.Time
	wasAnswered   bool
	wasRejected   bool
	mediaActive   bool
	lastError     string
	recorder      *wavRecorder
	recordingName string
}

// CallHub coordinates VoWiFi voice call state tracking, single-worker PCM downlink
// fan-out to browsers, optional browser microphone uplink, and automatic WAV recording.
type CallHub struct {
	mu      sync.Mutex
	server  *Server
	track   *activeCallTrack
	lastLog string

	audioMu   sync.Mutex
	listeners map[chan []byte]struct{}

	uplinkMu    sync.Mutex
	uplinkQueue [][]byte

	workerStop chan struct{}
	workerEng  *mobilecore.Engine
}

func NewCallHub(srv *Server) *CallHub {
	return &CallHub{
		server:    srv,
		listeners: map[chan []byte]struct{}{},
	}
}

func isLiveCallState(state string) bool {
	switch state {
	case "incoming", "outgoing", "early", "connecting", "active", "cancelling":
		return true
	default:
		return false
	}
}

func isMediaCallState(state string) bool {
	switch state {
	case "early", "connecting", "active":
		return true
	default:
		return false
	}
}

// StartWorkers launches the single dedicated ReadPCM reader and the 20ms uplink feeder
// for the given Engine instance. Any previous worker is cleanly stopped first.
func (h *CallHub) StartWorkers(eng *mobilecore.Engine) {
	h.StopWorkers()
	if eng == nil {
		return
	}
	stop := make(chan struct{})
	h.mu.Lock()
	h.workerStop = stop
	h.workerEng = eng
	h.mu.Unlock()

	go h.readPCMLoop(eng, stop)
	go h.writePCMLoop(eng, stop)
}

// StopWorkers halts active PCM loops and finalizes any in-progress call recording.
func (h *CallHub) StopWorkers() {
	h.mu.Lock()
	stop := h.workerStop
	h.workerStop = nil
	h.workerEng = nil
	h.mu.Unlock()
	if stop != nil {
		close(stop)
	}
	h.clearUplink()
	h.finalizeCurrentCall("ended", "")
}

func (h *CallHub) readPCMLoop(eng *mobilecore.Engine, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		default:
		}
		frame := eng.ReadPCM()
		if len(frame) != pcmFrameBytes {
			continue
		}
		// Record into WAV if a call is active (lazy-create recorder on first audio frame).
		h.mu.Lock()
		tr := h.track
		if tr != nil && tr.recorder == nil {
			if rec, err := newWAVRecorder(h.server.store.CallsDir(), tr.callID); err == nil {
				tr.recorder = rec
			}
		}
		rec := (*wavRecorder)(nil)
		if tr != nil {
			rec = tr.recorder
		}
		h.mu.Unlock()

		if rec != nil {
			rec.WritePCM(frame)
		}
		h.broadcastAudio(frame)
	}
}

// writePCMLoop feeds 20ms uplink PCM frames (either browser microphone audio or silence)
// while a call is in connecting/early/active state. This guarantees mobilecore's
// loopback audioPeer is bound immediately on incoming AnswerCall and keeps carrier
// symmetric RTP / NAT pinholes alive even during receive-only verification calls.
func (h *CallHub) writePCMLoop(eng *mobilecore.Engine, stop <-chan struct{}) {
	silence := make([]byte, pcmFrameBytes)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			h.mu.Lock()
			sendMedia := h.track != nil && (h.track.mediaActive || isMediaCallState(h.track.state))
			h.mu.Unlock()
			if !sendMedia {
				continue
			}
			frame := h.popUplinkFrame()
			if len(frame) != pcmFrameBytes {
				frame = silence
			}
			_ = eng.WritePCM(frame)
		}
	}
}

func (h *CallHub) PushUplinkPCM(raw []byte) int {
	nFrames := len(raw) / pcmFrameBytes
	if nFrames == 0 {
		return 0
	}
	h.uplinkMu.Lock()
	defer h.uplinkMu.Unlock()
	for i := 0; i < nFrames; i++ {
		frame := make([]byte, pcmFrameBytes)
		copy(frame, raw[i*pcmFrameBytes:(i+1)*pcmFrameBytes])
		h.uplinkQueue = append(h.uplinkQueue, frame)
	}
	// Cap queue at ~500 ms (25 frames) to prevent audio latency buildup.
	if len(h.uplinkQueue) > 25 {
		h.uplinkQueue = h.uplinkQueue[len(h.uplinkQueue)-25:]
	}
	return nFrames
}

func (h *CallHub) popUplinkFrame() []byte {
	h.uplinkMu.Lock()
	defer h.uplinkMu.Unlock()
	if len(h.uplinkQueue) == 0 {
		return nil
	}
	f := h.uplinkQueue[0]
	h.uplinkQueue = h.uplinkQueue[1:]
	return f
}

func (h *CallHub) clearUplink() {
	h.uplinkMu.Lock()
	h.uplinkQueue = nil
	h.uplinkMu.Unlock()
}

func (h *CallHub) broadcastAudio(frame []byte) {
	h.audioMu.Lock()
	for ch := range h.listeners {
		select {
		case ch <- frame:
		default:
			// Drop oldest frame if listener lags behind.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- frame:
			default:
			}
		}
	}
	h.audioMu.Unlock()
}

func (h *CallHub) subscribeAudio() (chan []byte, func()) {
	ch := make(chan []byte, 64)
	h.audioMu.Lock()
	h.listeners[ch] = struct{}{}
	h.audioMu.Unlock()
	unsub := func() {
		h.audioMu.Lock()
		delete(h.listeners, ch)
		h.audioMu.Unlock()
	}
	return ch, unsub
}

// MarkRejected records that the user explicitly rejected an incoming call.
func (h *CallHub) MarkRejected() {
	h.mu.Lock()
	if h.track != nil {
		h.track.wasRejected = true
	}
	h.mu.Unlock()
}

// ObserveStatus updates call lifecycle tracking from mobilecore status snapshots.
// Returns true if the call state changed meaningfully.
func (h *CallHub) ObserveStatus(iccid string, status map[string]any) bool {
	callMap, _ := status["call"].(map[string]any)
	if callMap == nil {
		return false
	}
	state, _ := callMap["state"].(string)
	direction, _ := callMap["direction"].(string)
	peer, _ := callMap["peer"].(string)
	callID, _ := callMap["call_id"].(string)
	codec, _ := callMap["codec"].(string)
	lastErr, _ := callMap["last_error"].(string)
	mediaReady, _ := callMap["media_ready"].(bool)
	earlyMedia, _ := callMap["early_media"].(bool)

	var logMsg string
	var logLevel string
	var notifyIncoming bool
	var notifyPeer string
	var finalized *store.CallRecord

	h.mu.Lock()
	prevState := ""
	if h.track != nil {
		prevState = h.track.state
	}

	// If a new call_id started while an old one was tracked, finalize the old one first.
	if h.track != nil && callID != "" && h.track.callID != "" && h.track.callID != callID && isLiveCallState(state) {
		finalized = h.detachTrackLocked("ended", "")
		prevState = ""
	}

	if isLiveCallState(state) {
		if h.track == nil {
			h.track = &activeCallTrack{
				callID:    callID,
				iccid:     iccid,
				direction: direction,
				peer:      peer,
				codec:     codec,
				state:     state,
				startedAt: time.Now().UTC(),
			}
			if state == "incoming" {
				logLevel = "sms"
				logMsg = fmt.Sprintf("收到来电: %s (call_id=%s)", peer, sanitizeShortID(callID))
				notifyIncoming = true
				notifyPeer = peer
			} else if state == "outgoing" {
				logLevel = "info"
				logMsg = fmt.Sprintf("正在呼叫: %s", peer)
			}
		} else {
			if callID != "" {
				h.track.callID = callID
			}
			if direction != "" {
				h.track.direction = direction
			}
			if peer != "" {
				h.track.peer = peer
			}
			if codec != "" {
				h.track.codec = codec
			}
			if lastErr != "" {
				h.track.lastError = lastErr
			}
			h.track.state = state
		}
		h.track.mediaActive = mediaReady || earlyMedia
		if state == "active" && !h.track.wasAnswered {
			h.track.wasAnswered = true
			h.track.answeredAt = time.Now().UTC()
			logLevel = "sms"
			logMsg = fmt.Sprintf("通话已接通: %s (codec=%s)", h.track.peer, h.track.codec)
		}
	} else if h.track != nil {
		// Transitioned to idle / ended / failed
		endState := state
		if endState == "" || endState == "idle" {
			endState = "ended"
		}
		finalized = h.detachTrackLocked(endState, lastErr)
		logLevel = "info"
		if finalized != nil {
			logMsg = fmt.Sprintf("通话结束: %s (%s, %ds)", finalized.Peer, finalized.Outcome, finalized.DurationSec)
			if finalized.RecordingFile != "" {
				logMsg += " [已自动录音]"
			}
			if finalized.Error != "" {
				logLevel = "error"
				logMsg += " error=" + finalized.Error
			}
		}
	}
	changed := state != prevState
	h.mu.Unlock()

	if finalized != nil {
		_ = h.server.store.AppendCall(*finalized)
		h.clearUplink()
		if finalized.RecordingFile != "" {
			sets := h.server.store.GetSettings()
			if !sets.STTDisableAuto && stt.Inspect(h.server.sttConfig()).Available {
				recID := finalized.ID
				recFile := finalized.RecordingFile
				go func() {
					_, _, _ = h.server.TranscribeCall(recID, recFile)
				}()
			}
		}
	}
	if notifyIncoming {
		h.server.store.NotifyIncomingCallWebhook(iccid, notifyPeer)
	}
	if logMsg != "" {
		h.server.addLog(logLevel, logMsg)
	}
	return changed || finalized != nil
}

func (h *CallHub) finalizeCurrentCall(endState, errStr string) {
	h.mu.Lock()
	rec := h.detachTrackLocked(endState, errStr)
	h.mu.Unlock()
	if rec != nil {
		_ = h.server.store.AppendCall(*rec)
	}
}

func (h *CallHub) detachTrackLocked(endState, errStr string) *store.CallRecord {
	tr := h.track
	if tr == nil {
		return nil
	}
	h.track = nil

	var recFile string
	if tr.recorder != nil {
		recFile = tr.recorder.Close()
	}
	now := time.Now().UTC()
	durationSec := 0
	if tr.wasAnswered && !tr.answeredAt.IsZero() {
		durationSec = int(now.Sub(tr.answeredAt).Round(time.Second).Seconds())
		if durationSec < 1 && recFile != "" {
			durationSec = 1
		}
	}
	if errStr == "" {
		errStr = tr.lastError
	}

	outcome := "ended"
	switch {
	case tr.wasAnswered:
		outcome = "answered"
	case tr.wasRejected:
		outcome = "rejected"
	case endState == "failed" || errStr != "":
		outcome = "failed"
	case tr.direction == "incoming":
		outcome = "missed"
	default:
		outcome = "ended"
	}

	return &store.CallRecord{
		ID:            tr.callID,
		ICCID:         tr.iccid,
		Direction:     tr.direction,
		Peer:          tr.peer,
		Outcome:       outcome,
		Codec:         tr.codec,
		StartedAt:     tr.startedAt.Format(time.RFC3339),
		EndedAt:       now.Format(time.RFC3339),
		DurationSec:   durationSec,
		RecordingFile: recFile,
		Error:         errStr,
	}
}

// ExecuteCallCommand dispatches dial/answer/reject/hangup/dtmf to mobilecore.Engine.
func (s *Server) ExecuteCallCommand(action, peer, digit string) (map[string]any, error) {
	s.mu.Lock()
	eng := s.engine
	gen := s.generation
	iccid := s.activeICCID
	s.mu.Unlock()
	if eng == nil {
		return nil, fmt.Errorf("VoWiFi 未连接")
	}

	req := map[string]any{
		"action":     action,
		"generation": gen,
	}
	switch action {
	case "dial":
		peer = strings.TrimSpace(peer)
		if peer == "" {
			return nil, fmt.Errorf("请输入要拨打的号码")
		}
		req["peer"] = peer
	case "dtmf":
		digit = strings.TrimSpace(digit)
		if digit == "" {
			return nil, fmt.Errorf("DTMF 按键不能为空")
		}
		req["digit"] = digit
	case "reject":
		s.calls.MarkRejected()
	case "answer", "hangup":
	default:
		return nil, fmt.Errorf("不支持的通话操作: %s", action)
	}

	b, _ := json.Marshal(req)
	respStr, err := eng.Command(string(b))
	if err != nil {
		s.addLog("error", fmt.Sprintf("通话指令 %s 失败: %v", action, err))
		return nil, err
	}

	var statusMap map[string]any
	if json.Unmarshal([]byte(respStr), &statusMap) == nil {
		s.mu.Lock()
		if gen == s.generation {
			s.status = statusMap
		}
		s.mu.Unlock()
		s.calls.ObserveStatus(iccid, statusMap)
	}
	if action == "dtmf" {
		s.addLog("info", "已发送 DTMF 按键: "+digit)
	}
	s.broadcastState()
	return statusMap, nil
}

// ServeAudioStream streams live 8 kHz signed 16-bit LE mono PCM frames over HTTP chunked transfer.
func (h *CallHub) ServeAudioStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache, no-store")
	w.Header().Set("X-Audio-Sample-Rate", "8000")
	w.Header().Set("X-Audio-Channels", "1")
	w.Header().Set("X-Audio-Format", "s16le")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch, unsub := h.subscribeAudio()
	defer unsub()

	for {
		select {
		case <-r.Context().Done():
			return
		case frame := <-ch:
			if _, err := w.Write(frame); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) sttConfig() stt.Config {
	sets := s.store.GetSettings()
	return stt.Config{
		Provider:   sets.STTProvider,
		Language:   sets.STTLanguage,
		WhisperBin: sets.STTWhisperBin,
		ModelPath:  sets.STTModelPath,
		APIBaseURL: sets.STTAPIBaseURL,
		APIKey:     sets.STTAPIKey,
		APIModel:   sets.STTAPIModel,
		DataDir:    s.store.DataDir(),
	}
}

func (s *Server) TranscribeCall(callID, recordingFile string) (store.CallRecord, *stt.Result, error) {
	recordingFile = strings.TrimSpace(recordingFile)
	callID = strings.TrimSpace(callID)
	if recordingFile == "" && callID != "" {
		for _, c := range s.store.ListCalls("__ALL__") {
			if c.ID == callID && c.RecordingFile != "" {
				recordingFile = c.RecordingFile
				break
			}
		}
	}
	fullPath, ok := s.store.RecordingPath(recordingFile)
	if !ok {
		return store.CallRecord{}, nil, fmt.Errorf("未找到对应的录音文件")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	res, err := stt.Transcribe(ctx, fullPath, s.sttConfig())
	if err != nil {
		s.addLog("error", "语音识别失败: "+err.Error())
		return store.CallRecord{}, nil, err
	}

	updated, _ := s.store.UpdateCallTranscript(callID, recordingFile, res.Text, res.Engine)
	preview := res.Text
	if len([]rune(preview)) > 80 {
		preview = string([]rune(preview)[:80]) + "..."
	}
	s.addLog("sms", fmt.Sprintf("语音识别完成 [%s, %dms]: %s", res.Engine, res.Duration, preview))
	s.broadcastState()
	return updated, res, nil
}

// ExecuteUSSDCommand dispatches ussd / ussd_reply / ussd_cancel to mobilecore.Engine.
func (s *Server) ExecuteUSSDCommand(action, sessionID, text string) (map[string]any, error) {
	s.mu.Lock()
	eng := s.engine
	gen := s.generation
	s.mu.Unlock()
	if eng == nil {
		return nil, fmt.Errorf("VoWiFi 未连接")
	}

	req := map[string]any{
		"action":     action,
		"generation": gen,
	}
	if strings.TrimSpace(sessionID) != "" {
		req["session_id"] = strings.TrimSpace(sessionID)
	}
	if strings.TrimSpace(text) != "" {
		req["text"] = strings.TrimSpace(text)
	}
	b, _ := json.Marshal(req)
	respStr, err := eng.Command(string(b))
	if err != nil {
		s.addLog("error", fmt.Sprintf("USSD (%s %s) 失败: %v", action, strings.TrimSpace(text), err))
		return nil, err
	}

	var parsed map[string]any
	_ = json.Unmarshal([]byte(respStr), &parsed)
	if txt, _ := parsed["text"].(string); strings.TrimSpace(txt) != "" {
		snippet := strings.ReplaceAll(strings.TrimSpace(txt), "\n", " / ")
		if len([]rune(snippet)) > 80 {
			snippet = string([]rune(snippet)[:80]) + "..."
		}
		s.addLog("sms", fmt.Sprintf("USSD 回复 (%s): %s", strings.TrimSpace(text), snippet))
	} else if action == "ussd_cancel" {
		s.addLog("info", "已结束 USSD 会话")
	}
	return parsed, nil
}
