package lpac

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Profile represents one eSIM profile stored on a removable eUICC card.
type Profile struct {
	ICCID               string `json:"iccid"`
	State               string `json:"profileState"`
	Nickname            string `json:"profileNickname"`
	ServiceProviderName string `json:"serviceProviderName"`
	ProfileName         string `json:"profileName"`
	ISDPAID             string `json:"isdpAid,omitempty"`
}

// FindBinary locates an installed lpac CLI executable.
func FindBinary(customPath string) string {
	if p := strings.TrimSpace(customPath); p != "" {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	name := "lpac"
	if runtime.GOOS == "windows" {
		name = "lpac.exe"
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	// Check next to executable and common desktop locations
	exe, _ := os.Executable()
	candidates := []string{
		filepath.Join(filepath.Dir(exe), name),
		filepath.Join(".", name),
	}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates,
			"/Applications/EasyLPAC.app/Contents/MacOS/lpac",
			"/Applications/EasyLPAC.app/Contents/Resources/lpac",
			"/opt/homebrew/bin/lpac",
			"/usr/local/bin/lpac",
		)
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

func runLpac(bin, readerName string, args ...string) ([]byte, error) {
	cmd := exec.Command(bin, args...)
	env := append([]string{}, os.Environ()...)
	env = append(env, "LPAC_APDU=pcsc")
	if strings.TrimSpace(readerName) != "" {
		env = append(env, "LPAC_APDU_PCSC_DRV_IFID="+readerName)
	}
	cmd.Env = env
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("lpac failed: %v (%s %s)", err, strings.TrimSpace(out.String()), strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

func useNativeEngine(bin string) bool {
	b := strings.TrimSpace(bin)
	return b == "" || b == NativeEngineLabel
}

// ListProfiles lists all eSIM profiles on the removable eUICC via built-in LPA or external lpac.
func ListProfiles(bin, readerName string) ([]Profile, error) {
	if useNativeEngine(bin) {
		return ListProfilesNative(readerName)
	}
	raw, err := runLpac(bin, readerName, "profile", "list")
	if err != nil {
		return nil, err
	}
	// lpac emits JSON lines: {"type":"lpa","payload":{"code":0,"data":[...]}}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var env struct {
			Type    string `json:"type"`
			Payload struct {
				Code    int             `json:"code"`
				Message string          `json:"message"`
				Data    json.RawMessage `json:"data"`
			} `json:"payload"`
		}
		if json.Unmarshal([]byte(line), &env) == nil && env.Type == "lpa" {
			if env.Payload.Code != 0 {
				return nil, fmt.Errorf("lpac error %d: %s", env.Payload.Code, env.Payload.Message)
			}
			var profiles []Profile
			if json.Unmarshal(env.Payload.Data, &profiles) == nil {
				return profiles, nil
			}
		}
	}
	return []Profile{}, nil
}

// EnableProfile activates the given eSIM ICCID on the eUICC.
func EnableProfile(bin, readerName, iccid string) error {
	if useNativeEngine(bin) {
		return EnableProfileNative(readerName, iccid)
	}
	_, err := runLpac(bin, readerName, "profile", "enable", iccid)
	return err
}

// DownloadProfile downloads an eSIM profile from an activation code (LPA:1$smdp$matchingId).
func DownloadProfile(bin, readerName, activationCode string) error {
	if useNativeEngine(bin) {
		return DownloadProfileNative(context.Background(), readerName, activationCode)
	}
	code := strings.TrimSpace(activationCode)
	if !strings.HasPrefix(code, "LPA:1$") {
		return fmt.Errorf("激活码格式应以 LPA:1$ 开头")
	}
	parts := strings.Split(code, "$")
	if len(parts) < 3 || parts[1] == "" {
		return fmt.Errorf("无法解析激活码中的 SM-DP+ 地址或匹配码")
	}
	args := []string{"profile", "download", "-s", parts[1], "-m", parts[2]}
	if len(parts) >= 5 && parts[4] != "" {
		args = append(args, "-c", parts[4])
	}
	_, err := runLpac(bin, readerName, args...)
	return err
}
