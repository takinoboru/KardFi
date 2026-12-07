package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCallsPersistenceAndRecordingPath(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	err = st.AppendCall(CallRecord{
		ID:            "call-1",
		ICCID:         "89000000000000000001",
		Direction:     "incoming",
		Peer:          "+12025550199",
		Outcome:       "answered",
		Codec:         "PCMA",
		StartedAt:     "2026-12-07T10:00:00Z",
		EndedAt:       "2026-12-07T10:00:25Z",
		DurationSec:   25,
		RecordingFile: "test_call1.wav",
	})
	if err != nil {
		t.Fatalf("AppendCall failed: %v", err)
	}

	// Re-open to verify JSONL reload
	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("Reopen failed: %v", err)
	}
	calls := st2.ListCalls("__ALL__")
	if len(calls) != 1 || calls[0].Peer != "+12025550199" || calls[0].DurationSec != 25 {
		t.Fatalf("unexpected calls after reload: %+v", calls)
	}

	// Verify safe recording path resolution
	wavPath := filepath.Join(st2.CallsDir(), "test_call1.wav")
	if err := os.WriteFile(wavPath, []byte("RIFF"), 0644); err != nil {
		t.Fatal(err)
	}
	if resolved, ok := st2.RecordingPath("test_call1.wav"); !ok || resolved != wavPath {
		t.Fatalf("expected valid recording path, got ok=%v path=%q", ok, resolved)
	}
	for _, bad := range []string{"../cards.json", "/etc/passwd", "foo/bar.wav", "notwav.txt", ""} {
		if _, ok := st2.RecordingPath(bad); ok {
			t.Fatalf("expected RecordingPath(%q) to be rejected", bad)
		}
	}
}
