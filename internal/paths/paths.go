package paths

import (
	"fmt"
	"os"
	"path/filepath"
)

const (
	appDirName     = "termcast-browser"
	socketName     = "termcast-browser.sock"
	configFileName = "config.json"
)

func DataDir() string {
	if dataHome := os.Getenv("XDG_DATA_HOME"); dataHome != "" {
		return filepath.Join(dataHome, appDirName)
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), fmt.Sprintf("%s-%d", appDirName, os.Getuid()))
	}
	return filepath.Join(homeDir, ".local", "share", appDirName)
}

func ConfigDir() string {
	if configHome := os.Getenv("XDG_CONFIG_HOME"); configHome != "" {
		return configHome
	}
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), fmt.Sprintf("%s-%d-config", appDirName, os.Getuid()))
	}
	return filepath.Join(homeDir, ".config")
}

func AppConfigDir() string {
	return filepath.Join(ConfigDir(), appDirName)
}

func ConfigFilePath() string {
	return filepath.Join(AppConfigDir(), configFileName)
}

func BrowsersDir() string {
	return filepath.Join(DataDir(), "browsers")
}

func FFmpegDir() string {
	return filepath.Join(DataDir(), "ffmpeg")
}

func ProfileDir() string {
	return filepath.Join(DataDir(), "profile")
}

func SocketPath() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, socketName)
	}
	return filepath.Join("/tmp", fmt.Sprintf("%s-%d.sock", appDirName, os.Getuid()))
}
