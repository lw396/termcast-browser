package setup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	EnvChromeBaseURL = "TERMCAST_CHROME_BASE_URL"
	EnvFFmpegBaseURL = "TERMCAST_FFMPEG_BASE_URL"

	DefaultChromeBaseURL = "https://googlechromelabs.github.io/chrome-for-testing"
	DefaultFFmpegBaseURL = "https://github.com/shaka-project/static-ffmpeg-binaries/releases/download/n8.1.2-1"
)

func DataDir() string {
	if dataHome := os.Getenv("XDG_DATA_HOME"); dataHome != "" {
		return filepath.Join(dataHome, "termcast-browser")
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), fmt.Sprintf("termcast-browser-%d", os.Getuid()))
	}
	return filepath.Join(homeDir, ".local", "share", "termcast-browser")
}

func BrowsersDir() string {
	return filepath.Join(DataDir(), "browsers")
}

func FFmpegDir() string {
	return filepath.Join(DataDir(), "ffmpeg")
}

func BinDir() string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), fmt.Sprintf("termcast-browser-%d-bin", os.Getuid()))
	}
	return filepath.Join(homeDir, ".local", "bin")
}

func ChromeBaseURL() string {
	if raw := strings.TrimSpace(os.Getenv(EnvChromeBaseURL)); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return DefaultChromeBaseURL
}

func FFmpegBaseURL() string {
	if raw := strings.TrimSpace(os.Getenv(EnvFFmpegBaseURL)); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return DefaultFFmpegBaseURL
}

func ChromePlatform(goos, goarch string) (string, error) {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return "linux64", nil
	case "linux/arm64":
		return "linux-arm64", nil
	case "darwin/amd64":
		return "mac-x64", nil
	case "darwin/arm64":
		return "mac-arm64", nil
	default:
		return "", fmt.Errorf("setup: unsupported Chrome for Testing platform %s/%s", goos, goarch)
	}
}

func FFmpegAssetName(goos, goarch string) (string, error) {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return "ffmpeg-linux-x64", nil
	case "linux/arm64":
		return "ffmpeg-linux-arm64", nil
	case "darwin/amd64":
		return "ffmpeg-osx-x64", nil
	case "darwin/arm64":
		return "ffmpeg-osx-arm64", nil
	default:
		return "", fmt.Errorf("setup: unsupported static ffmpeg platform %s/%s", goos, goarch)
	}
}
