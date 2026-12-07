package stt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenAICompatTranscription(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.FormValue("model") != "whisper-1" {
			http.Error(w, "unexpected model", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"text": "Your Telegram verification code is 4 8 2 9 1.",
		})
	}))
	defer srv.Close()

	wav := filepath.Join(t.TempDir(), "sample.wav")
	if err := os.WriteFile(wav, []byte("RIFF0000WAVEfmt "), 0644); err != nil {
		t.Fatal(err)
	}

	res, err := Transcribe(context.Background(), wav, Config{
		Provider:   "openai",
		APIBaseURL: srv.URL + "/v1",
		APIKey:     "test-key",
		APIModel:   "whisper-1",
	})
	if err != nil {
		t.Fatalf("Transcribe failed: %v", err)
	}
	if res.Text != "Your Telegram verification code is 4 8 2 9 1." {
		t.Fatalf("unexpected transcript: %q", res.Text)
	}
	if res.Engine != "api:whisper-1" {
		t.Fatalf("unexpected engine: %q", res.Engine)
	}
}
