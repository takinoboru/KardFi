package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Config controls how KardFi transcribes recorded VoWiFi call WAV files.
type Config struct {
	// Provider: "auto" (default), "local" (whisper-cli / whisper), or "openai" (OpenAI-compatible HTTP API).
	Provider   string
	Language   string // e.g. "auto", "en", "zh"
	WhisperBin string // optional custom path to whisper-cli / whisper
	ModelPath  string // optional custom path to ggml-*.bin model
	APIBaseURL string // e.g. https://api.groq.com/openai/v1/audio/transcriptions or https://api.openai.com/v1/audio/transcriptions
	APIKey     string
	APIModel   string // e.g. whisper-large-v3-turbo, whisper-1, FunAudioLLM/SenseVoiceSmall
	DataDir    string // used to discover <DataDir>/models/ggml-*.bin
}

type Result struct {
	Text     string `json:"text"`
	Engine   string `json:"engine"`
	Duration int64  `json:"duration_ms"`
}

type Status struct {
	Available       bool   `json:"available"`
	LocalBin        string `json:"local_bin,omitempty"`
	LocalModel      string `json:"local_model,omitempty"`
	APIConfigured   bool   `json:"api_configured"`
	EffectiveEngine string `json:"effective_engine"`
	Hint            string `json:"hint,omitempty"`
}

// FindWhisperBinary locates whisper-cli (whisper.cpp) or whisper in PATH / common locations.
func FindWhisperBinary(custom string) string {
	if s := strings.TrimSpace(custom); s != "" {
		if st, err := os.Stat(s); err == nil && !st.IsDir() {
			return s
		}
	}
	candidates := []string{"whisper-cli", "whisper-cpp", "whisper"}
	if runtime.GOOS == "windows" {
		candidates = []string{"whisper-cli.exe", "whisper-cpp.exe", "whisper.exe"}
	}
	for _, name := range candidates {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	extra := []string{
		"/opt/homebrew/bin/whisper-cli",
		"/usr/local/bin/whisper-cli",
		"/usr/bin/whisper-cli",
	}
	if home, err := os.UserHomeDir(); err == nil {
		extra = append(extra,
			filepath.Join(home, ".local", "bin", "whisper-cli"),
			filepath.Join(home, ".local", "bin", "whisper"),
		)
	}
	for _, p := range extra {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

// FindLocalModel locates a ggml Whisper model file in custom path or data/models/.
func FindLocalModel(custom, dataDir string) string {
	if s := strings.TrimSpace(custom); s != "" {
		if st, err := os.Stat(s); err == nil && !st.IsDir() {
			return s
		}
	}
	dirs := []string{}
	if dataDir != "" {
		dirs = append(dirs, filepath.Join(dataDir, "models"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs,
			filepath.Join(home, ".cache", "whisper"),
			filepath.Join(home, ".local", "share", "whisper"),
		)
	}
	dirs = append(dirs, "/opt/homebrew/share/whisper-cpp", "/usr/local/share/whisper-cpp")

	preferred := []string{
		"ggml-base.bin",
		"ggml-small.bin",
		"ggml-base.en.bin",
		"ggml-tiny.bin",
		"ggml-tiny.en.bin",
		"ggml-medium.bin",
		"ggml-large-v3-turbo.bin",
	}
	for _, dir := range dirs {
		for _, name := range preferred {
			p := filepath.Join(dir, name)
			if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() > 1024*1024 {
				return p
			}
		}
		// Fallback: any ggml-*.bin in dir
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasPrefix(e.Name(), "ggml-") && strings.HasSuffix(e.Name(), ".bin") {
				p := filepath.Join(dir, e.Name())
				if st, err := os.Stat(p); err == nil && st.Size() > 1024*1024 {
					return p
				}
			}
		}
	}
	return ""
}

func Inspect(cfg Config) Status {
	bin := FindWhisperBinary(cfg.WhisperBin)
	model := FindLocalModel(cfg.ModelPath, cfg.DataDir)
	isPythonWhisper := bin != "" && strings.EqualFold(strings.TrimSuffix(filepath.Base(bin), ".exe"), "whisper")
	localReady := bin != "" && (model != "" || isPythonWhisper)
	apiReady := strings.TrimSpace(cfg.APIBaseURL) != "" && strings.TrimSpace(cfg.APIKey) != ""

	provider := strings.ToLower(strings.TrimSpace(cfg.Provider))
	if provider == "" {
		provider = "auto"
	}

	st := Status{
		LocalBin:      bin,
		LocalModel:    model,
		APIConfigured: apiReady,
	}

	switch provider {
	case "openai":
		if apiReady {
			st.Available = true
			st.EffectiveEngine = "api"
		} else {
			st.Hint = "请在「设置」中填写 OpenAI 兼容语音转文字 API 地址与 API Key（支持 Groq / 硅基流动 / OpenAI / 本地 Whisper Server）"
		}
	case "local":
		if localReady {
			st.Available = true
			st.EffectiveEngine = "local"
		} else if bin == "" {
			st.Hint = "未检测到本地 whisper-cli（macOS 可执行 brew install whisper-cpp），或改用 OpenAI 兼容 API"
		} else {
			st.Hint = "已检测到 whisper-cli，但未找到 ggml 模型文件（请下载 ggml-base.bin 到 data/models/ 或在设置中指定路径）"
		}
	default: // auto
		if localReady {
			st.Available = true
			st.EffectiveEngine = "local"
		} else if apiReady {
			st.Available = true
			st.EffectiveEngine = "api"
		} else if bin != "" && model == "" {
			st.Hint = "已检测到 whisper-cli，请放置 ggml-base.bin 到 data/models/，或在设置中配置 OpenAI 兼容语音 API"
		} else {
			st.Hint = "未配置语音识别引擎：可安装本地 whisper-cpp（离线免费），或在设置中填入 Groq / 硅基流动 / OpenAI API Key"
		}
	}
	return st
}

// Transcribe transcribes a WAV audio file using the configured local or API engine.
func Transcribe(ctx context.Context, wavPath string, cfg Config) (*Result, error) {
	if _, err := os.Stat(wavPath); err != nil {
		return nil, fmt.Errorf("录音文件不存在: %w", err)
	}
	st := Inspect(cfg)
	if !st.Available {
		return nil, errors.New(st.Hint)
	}

	start := time.Now()
	var text, engine string
	var err error

	switch st.EffectiveEngine {
	case "local":
		text, engine, err = transcribeLocal(ctx, wavPath, st.LocalBin, st.LocalModel, cfg.Language)
	case "api":
		text, engine, err = transcribeOpenAICompat(ctx, wavPath, cfg)
	default:
		return nil, errors.New("未找到可用的语音识别引擎")
	}
	if err != nil {
		return nil, err
	}
	text = strings.TrimSpace(text)
	if text == "" {
		text = "（未识别到清晰语音内容）"
	}
	return &Result{
		Text:     text,
		Engine:   engine,
		Duration: time.Since(start).Milliseconds(),
	}, nil
}

func transcribeLocal(ctx context.Context, wavPath, bin, modelPath, lang string) (string, string, error) {
	lang = strings.TrimSpace(lang)
	if lang == "" {
		lang = "auto"
	}
	baseName := strings.ToLower(strings.TrimSuffix(filepath.Base(bin), ".exe"))

	if baseName == "whisper" {
		// Python openai-whisper CLI
		tmpDir, err := os.MkdirTemp("", "kardfi-stt-*")
		if err != nil {
			return "", "", err
		}
		defer os.RemoveAll(tmpDir)

		args := []string{wavPath, "--output_format", "txt", "--output_dir", tmpDir, "--model", "base"}
		if lang != "auto" {
			args = append(args, "--language", lang)
		}
		cmd := exec.CommandContext(ctx, bin, args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", "", fmt.Errorf("whisper 执行失败: %v (%s)", err, strings.TrimSpace(string(out)))
		}
		txtName := strings.TrimSuffix(filepath.Base(wavPath), filepath.Ext(wavPath)) + ".txt"
		raw, err := os.ReadFile(filepath.Join(tmpDir, txtName))
		if err != nil {
			return "", "", fmt.Errorf("读取转写结果失败: %w", err)
		}
		return cleanTranscript(string(raw)), "whisper-local", nil
	}

	// whisper.cpp CLI (`whisper-cli`)
	if modelPath == "" {
		return "", "", errors.New("未找到 Whisper ggml 模型文件")
	}
	tmpDir, err := os.MkdirTemp("", "kardfi-stt-*")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(tmpDir)
	outPrefix := filepath.Join(tmpDir, "out")

	args := []string{
		"-m", modelPath,
		"-f", wavPath,
		"-l", lang,
		"-nt",         // no timestamps
		"-otxt",       // write clean .txt file
		"-of", outPrefix,
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("whisper-cli 执行失败: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	if raw, readErr := os.ReadFile(outPrefix + ".txt"); readErr == nil {
		return cleanTranscript(string(raw)), "whisper.cpp (" + filepath.Base(modelPath) + ")", nil
	}
	return cleanTranscript(string(out)), "whisper.cpp (" + filepath.Base(modelPath) + ")", nil
}

func transcribeOpenAICompat(ctx context.Context, wavPath string, cfg Config) (string, string, error) {
	endpoint := strings.TrimSpace(cfg.APIBaseURL)
	if endpoint == "" {
		return "", "", errors.New("未配置语音转文字 API 地址")
	}
	if !strings.Contains(endpoint, "/audio/transcriptions") {
		endpoint = strings.TrimRight(endpoint, "/") + "/audio/transcriptions"
	}
	model := strings.TrimSpace(cfg.APIModel)
	if model == "" {
		if strings.Contains(endpoint, "groq.com") {
			model = "whisper-large-v3-turbo"
		} else if strings.Contains(endpoint, "siliconflow") {
			model = "FunAudioLLM/SenseVoiceSmall"
		} else {
			model = "whisper-1"
		}
	}

	f, err := os.Open(wavPath)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", filepath.Base(wavPath))
	if err != nil {
		return "", "", err
	}
	if _, err := io.Copy(part, f); err != nil {
		return "", "", err
	}
	_ = mw.WriteField("model", model)
	lang := strings.TrimSpace(cfg.Language)
	if lang != "" && lang != "auto" {
		_ = mw.WriteField("language", lang)
	}
	_ = mw.WriteField("response_format", "json")
	if err := mw.Close(); err != nil {
		return "", "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if key := strings.TrimSpace(cfg.APIKey); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("请求语音识别 API 失败: %w", err)
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("语音识别 API 返回 HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err == nil && parsed.Text != "" {
		return cleanTranscript(parsed.Text), "api:" + model, nil
	}
	return cleanTranscript(string(respBytes)), "api:" + model, nil
}

func cleanTranscript(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, " ")
}
