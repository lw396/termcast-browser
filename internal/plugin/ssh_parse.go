package plugin

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const sshValueOptions = "BbcDEeFIiJLlmoOpPQRSWw"

func IsSSHBinary(arg0 string) bool {
	if arg0 == "" {
		return false
	}
	base := filepath.Base(strings.ReplaceAll(arg0, "\\", "/"))
	base = strings.TrimPrefix(base, "-")
	return base == "ssh" || base == "ssh.exe"
}

func ParseSSHArgv(argv []string) string {
	if len(argv) < 2 || !IsSSHBinary(argv[0]) {
		return ""
	}
	loginUser := ""
	dest := ""
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			if i+1 < len(argv) {
				dest = argv[i+1]
			}
			break
		}
		if arg == "" {
			continue
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			dest = arg
			break
		}
		user, consumedNext := parseSSHFlagCluster(arg[1:], argv, i)
		if user != "" {
			loginUser = user
		}
		if consumedNext {
			i++
		}
	}
	return normalizeSSHDestination(dest, loginUser)
}

func ParseSSHCmdline(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.ContainsRune(raw, 0) {
		return ParseSSHArgv(splitNulArgs(raw))
	}
	return ParseSSHArgv(splitShellArgs(raw))
}

func ReadProcessCmdline(ctx context.Context, pid int) string {
	if pid <= 0 {
		return ""
	}
	procPath := fmt.Sprintf("/proc/%d/cmdline", pid)
	if data, err := os.ReadFile(procPath); err == nil && len(data) > 0 {
		return string(data)
	}
	out, err := exec.CommandContext(ctx, "ps", "-o", "args=", "-p", fmt.Sprintf("%d", pid)).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func ShellQuoteCommand(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = shellQuoteToken(arg)
	}
	return strings.Join(parts, " ")
}

func parseSSHFlagCluster(flags string, argv []string, idx int) (string, bool) {
	for pos := range len(flags) {
		ch := flags[pos]
		if !strings.ContainsRune(sshValueOptions, rune(ch)) {
			continue
		}
		rest := flags[pos+1:]
		if rest != "" {
			if ch == 'l' {
				return rest, false
			}
			return "", false
		}
		if idx+1 >= len(argv) {
			return "", false
		}
		if ch == 'l' {
			return argv[idx+1], true
		}
		return "", true
	}
	return "", false
}

func normalizeSSHDestination(dest, loginUser string) string {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(dest, "ssh://"); ok {
		rest = strings.TrimRight(rest, "/")
		if rest != "" && !strings.ContainsAny(rest, ":/") {
			return rest
		}
		return dest
	}
	if loginUser != "" && !strings.Contains(dest, "@") {
		return loginUser + "@" + dest
	}
	return dest
}

func splitNulArgs(raw string) []string {
	var argv []string
	for part := range strings.SplitSeq(raw, "\x00") {
		if part != "" {
			argv = append(argv, part)
		}
	}
	return argv
}

func splitShellArgs(line string) []string {
	var argv []string
	var cur strings.Builder
	var quote byte
	escaped := false

	for i := range len(line) {
		ch := line[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if quote == '\'' {
			if ch == '\'' {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if quote == '"' {
			if ch == '"' {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			if cur.Len() > 0 {
				argv = append(argv, cur.String())
				cur.Reset()
			}
			continue
		}
		cur.WriteByte(ch)
	}
	if cur.Len() > 0 {
		argv = append(argv, cur.String())
	}
	return argv
}

func shellQuoteToken(token string) string {
	if token == "" {
		return "''"
	}
	if isSafeBareToken(token) {
		return token
	}
	return "'" + strings.ReplaceAll(token, "'", `'"'"'`) + "'"
}

func isSafeBareToken(token string) bool {
	for i := range len(token) {
		ch := token[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
		isSafePunct := ch == '-' || ch == '_' || ch == '.' || ch == '/' || ch == ':' || ch == '@' || ch == '=' || ch == '+'
		if !isAlphaNum && !isSafePunct {
			return false
		}
	}
	return true
}
