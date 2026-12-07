package main

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestWAVRecorderHeaderAndEmptyCleanup(t *testing.T) {
	dir := t.TempDir()

	// Empty recording should be deleted automatically on Close.
	emptyRec, err := newWAVRecorder(dir, "empty1234")
	if err != nil {
		t.Fatalf("newWAVRecorder failed: %v", err)
	}
	if name := emptyRec.Close(); name != "" {
		t.Fatalf("expected empty recording filename, got %q", name)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("expected empty dir after cleanup, got %d files", len(entries))
	}

	// Non-empty recording should produce a valid 8 kHz mono 16-bit PCM WAV file.
	rec, err := newWAVRecorder(dir, "call9876")
	if err != nil {
		t.Fatalf("newWAVRecorder failed: %v", err)
	}
	frame := make([]byte, pcmFrameBytes)
	for i := 0; i < 10; i++ {
		rec.WritePCM(frame)
	}
	name := rec.Close()
	if name == "" {
		t.Fatal("expected non-empty recording filename")
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read wav failed: %v", err)
	}
	expectedData := uint32(10 * pcmFrameBytes)
	if len(raw) != int(44+expectedData) {
		t.Fatalf("unexpected wav length: got %d, want %d", len(raw), 44+expectedData)
	}
	if string(raw[0:4]) != "RIFF" || string(raw[8:12]) != "WAVE" || string(raw[36:40]) != "data" {
		t.Fatalf("invalid RIFF/WAVE header markers")
	}
	if got := binary.LittleEndian.Uint32(raw[4:8]); got != 36+expectedData {
		t.Fatalf("chunk size mismatch: got %d want %d", got, 36+expectedData)
	}
	if got := binary.LittleEndian.Uint32(raw[24:28]); got != pcmSampleRate {
		t.Fatalf("sample rate mismatch: got %d want %d", got, pcmSampleRate)
	}
	if got := binary.LittleEndian.Uint32(raw[40:44]); got != expectedData {
		t.Fatalf("data size mismatch: got %d want %d", got, expectedData)
	}
}
