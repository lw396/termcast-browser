package ssh

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lw396/termcast-browser/internal/version"
)

const (
	EnvReleaseBaseURL     = "TERMCAST_RELEASE_BASE_URL"
	EnvBaseURL            = "TERMCAST_BASE_URL"
	DefaultReleaseBaseURL = "https://github.com/lw396/termcast-browser/releases/download"

	probeBeginMarker = "TERMCAST_PROBE_BEGIN=1"
	probeEndMarker   = "TERMCAST_PROBE_END=1"
)

type RemotePlatform struct {
	OS   string
	Arch string
}

type RemoteProbe struct {
	Exists     bool
	BinaryPath string
	DefaultBin string
	Writable   bool
	InPath     bool
	Version    string
	OS         string
	Arch       string
	RawOS      string
	RawArch    string
}

type installScriptParams struct {
	AssetName    string
	ChecksumsURL string
	AssetURL     string
	TargetPath   string
	Version      string
}

func ParseVersionOutput(raw string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(raw), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(line, "termcast-browser version "); ok {
		token, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
		return validateVersionToken(token)
	}
	fields := strings.Fields(line)
	if len(fields) == 1 {
		return validateVersionToken(fields[0])
	}
	return ""
}

func validateVersionToken(token string) string {
	if token == version.DefaultVersion {
		return token
	}
	if len(token) >= 2 && token[0] == 'v' && token[1] >= '0' && token[1] <= '9' {
		return token
	}
	return ""
}

func NormalizePlatform(rawOS, rawArch string) (RemotePlatform, error) {
	osName, err := normalizeOS(rawOS)
	if err != nil {
		return RemotePlatform{}, err
	}
	archName, err := normalizeArch(rawArch)
	if err != nil {
		return RemotePlatform{}, err
	}
	return RemotePlatform{OS: osName, Arch: archName}, nil
}

func normalizeOS(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "linux":
		return "linux", nil
	case "darwin":
		return "darwin", nil
	default:
		return "", fmt.Errorf("ssh: unsupported remote OS %q (supported: linux, darwin)", raw)
	}
}

func normalizeArch(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "x86_64", "amd64":
		return "amd64", nil
	case "aarch64", "arm64":
		return "arm64", nil
	default:
		return "", fmt.Errorf("ssh: unsupported remote architecture %q (supported: amd64, arm64)", raw)
	}
}

func ReleaseAssetName(goos, goarch string) (string, error) {
	plat, err := NormalizePlatform(goos, goarch)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("termcast-browser-%s-%s", plat.OS, plat.Arch), nil
}

func ResolveReleaseDownloadURL(baseOverride, tag string) string {
	tag = strings.TrimSpace(tag)
	if override := strings.TrimRight(strings.TrimSpace(baseOverride), "/"); override != "" {
		return appendTag(override, tag)
	}
	if envRelease := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvReleaseBaseURL)), "/"); envRelease != "" {
		return appendTag(envRelease, tag)
	}
	if envBase := strings.TrimRight(strings.TrimSpace(os.Getenv(EnvBaseURL)), "/"); envBase != "" {
		return envBase
	}
	return appendTag(DefaultReleaseBaseURL, tag)
}

func appendTag(base, tag string) string {
	if tag == "" || strings.HasSuffix(base, "/"+tag) {
		return base
	}
	return base + "/" + tag
}

const probeScriptTemplate = `set -u
REMOTE_BIN=%s
DEFAULT_BIN="${HOME}/.local/bin/termcast-browser"
EXISTS=0
IN_PATH=0
BIN_PATH=""
VER_LINE=""
NL='
'

run_uname() {
	if command -v uname >/dev/null 2>&1; then
		uname "$1" 2>/dev/null || true
	elif [ -x /usr/bin/uname ]; then
		/usr/bin/uname "$1" 2>/dev/null || true
	elif [ -x /bin/uname ]; then
		/bin/uname "$1" 2>/dev/null || true
	fi
}

case "${REMOTE_BIN}" in
	~/*)
		REMOTE_BIN="${HOME}/${REMOTE_BIN#~/}"
		;;
esac

case "${REMOTE_BIN}" in
	*/*)
		BIN_PATH="${REMOTE_BIN}"
		if [ -x "${BIN_PATH}" ]; then
			EXISTS=1
		fi
		;;
	*)
		FOUND="$(command -v "${REMOTE_BIN}" 2>/dev/null || true)"
		if [ -n "${FOUND}" ] && [ -x "${FOUND}" ]; then
			EXISTS=1
			IN_PATH=1
			BIN_PATH="${FOUND}"
		elif [ -x "${HOME}/.local/bin/${REMOTE_BIN}" ]; then
			EXISTS=1
			IN_PATH=0
			BIN_PATH="${HOME}/.local/bin/${REMOTE_BIN}"
		else
			EXISTS=0
			IN_PATH=0
			BIN_PATH="${HOME}/.local/bin/${REMOTE_BIN}"
		fi
		;;
esac

case "${BIN_PATH}" in
	*/*)
		PARENT_DIR="${BIN_PATH%%/*}"
		[ -z "${PARENT_DIR}" ] && PARENT_DIR="/"
		;;
	*)
		PARENT_DIR="."
		;;
esac
if [ -w "${PARENT_DIR}" ]; then
	WRITABLE=1
else
	WRITABLE=0
fi

if [ "${EXISTS}" = "1" ]; then
	VER_OUT="$("${BIN_PATH}" --version 2>/dev/null || true)"
	VER_LINE="${VER_OUT%%%%${NL}*}"
fi

RAW_OS="$(run_uname -s)"
RAW_ARCH="$(run_uname -m)"

printf '%%s\n' '%s'
printf 'EXISTS=%%s\n' "${EXISTS}"
printf 'BIN=%%s\n' "${BIN_PATH}"
printf 'DEFAULT_BIN=%%s\n' "${DEFAULT_BIN}"
printf 'WRITABLE=%%s\n' "${WRITABLE}"
printf 'IN_PATH=%%s\n' "${IN_PATH}"
printf 'VERSION=%%s\n' "${VER_LINE}"
printf 'OS=%%s\n' "${RAW_OS}"
printf 'ARCH=%%s\n' "${RAW_ARCH}"
printf '%%s\n' '%s'
`

func buildProbeScript(remoteBin string) string {
	bin := cmp.Or(strings.TrimSpace(remoteBin), DefaultRemoteBin)
	return fmt.Sprintf(probeScriptTemplate, quoteRemoteArg(bin), probeBeginMarker, probeEndMarker)
}

func parseProbeOutput(stdout string) (RemoteProbe, error) {
	inBlock := false
	foundEnd := false
	var probe RemoteProbe

	for rawLine := range strings.SplitSeq(stdout, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if line == probeBeginMarker {
			inBlock = true
			continue
		}
		if !inBlock {
			continue
		}
		if line == probeEndMarker {
			foundEnd = true
			break
		}
		applyProbeLine(&probe, line)
	}

	if !inBlock || !foundEnd {
		return RemoteProbe{}, errors.New("ssh: incomplete remote probe response")
	}
	if plat, err := NormalizePlatform(probe.RawOS, probe.RawArch); err == nil {
		probe.OS = plat.OS
		probe.Arch = plat.Arch
	}
	return probe, nil
}

func applyProbeLine(probe *RemoteProbe, line string) {
	key, val, ok := strings.Cut(line, "=")
	if !ok {
		return
	}
	switch key {
	case "EXISTS":
		probe.Exists = val == "1"
	case "BIN":
		probe.BinaryPath = val
	case "DEFAULT_BIN":
		probe.DefaultBin = val
	case "WRITABLE":
		probe.Writable = val == "1"
	case "IN_PATH":
		probe.InPath = val == "1"
	case "VERSION":
		probe.Version = ParseVersionOutput(val)
	case "OS":
		probe.RawOS = val
	case "ARCH":
		probe.RawArch = val
	}
}

const installScriptTemplate = `set -eu

ASSET=%s
VERSION=%s
CHECKSUMS_URL=%s
ASSET_URL=%s
TARGET_PATH=%s

CHECKSUMS_FILE=""
STAGE_FILE=""

fail() {
	printf 'termcast-browser remote sync: %%s\n' "$*" >&2
	exit 1
}

cleanup() {
	if [ -n "${STAGE_FILE}" ]; then
		rm -f "${STAGE_FILE}"
	fi
	if [ -n "${CHECKSUMS_FILE}" ]; then
		rm -f "${CHECKSUMS_FILE}"
	fi
}

trap cleanup EXIT HUP INT TERM

download_quiet() {
	url="$1"
	dest="$2"
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL -o "${dest}" "${url}"
		return
	fi
	if command -v wget >/dev/null 2>&1; then
		wget -q -O "${dest}" "${url}"
		return
	fi
	fail "curl or wget is required to download release artifacts"
}

download_progress() {
	url="$1"
	dest="$2"
	if command -v curl >/dev/null 2>&1; then
		curl -fSL --progress-bar -o "${dest}" "${url}"
		return
	fi
	if command -v wget >/dev/null 2>&1; then
		wget --progress=dot:binary -O "${dest}" "${url}"
		return
	fi
	fail "curl or wget is required to download release artifacts"
}

sha256_file() {
	file_path="$1"
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "${file_path}" | awk '{print tolower($1)}'
		return
	fi
	if command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "${file_path}" | awk '{print tolower($1)}'
		return
	fi
	if command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 "${file_path}" | awk '{print tolower($NF)}'
		return
	fi
	fail "sha256sum, shasum, or openssl is required to verify SHA256 checksums"
}

lookup_checksum() {
	checksums_file="$1"
	asset_name="$2"
	awk -v target="${asset_name}" '
		{
			sub(/\r$/, "")
			if (NF < 2) next
			hash = tolower($1)
			name = $2
			sub(/^\*/, "", name)
			sub(/^\.\//, "", name)
			if (name == target) {
				print hash
				found = 1
				exit
			}
		}
		END { if (!found) exit 1 }
	' "${checksums_file}"
}

case "${TARGET_PATH}" in
	*/*)
		TARGET_DIR="${TARGET_PATH%%/*}"
		[ -z "${TARGET_DIR}" ] && TARGET_DIR="/"
		;;
	*)
		TARGET_DIR="."
		;;
esac
mkdir -p "${TARGET_DIR}"

CHECKSUMS_FILE="$(mktemp "${TARGET_DIR}/.termcast-checksums.XXXXXX")"
STAGE_FILE="$(mktemp "${TARGET_DIR}/.termcast-browser.XXXXXX")"

printf '[remote] Downloading checksums.txt (%%s)...\n' "${VERSION}" >&2
download_quiet "${CHECKSUMS_URL}" "${CHECKSUMS_FILE}" || fail "failed to download checksums.txt from ${CHECKSUMS_URL}"
EXPECTED_SUM="$(lookup_checksum "${CHECKSUMS_FILE}" "${ASSET}")" || fail "checksum entry not found for ${ASSET}"

printf '[remote] Downloading %%s (%%s)...\n' "${ASSET}" "${VERSION}" >&2
download_progress "${ASSET_URL}" "${STAGE_FILE}" || fail "failed to download ${ASSET} from ${ASSET_URL}"

printf '[remote] Verifying SHA256 checksum...\n' >&2
ACTUAL_SUM="$(sha256_file "${STAGE_FILE}")"
if [ "${ACTUAL_SUM}" != "${EXPECTED_SUM}" ]; then
	fail "SHA256 checksum mismatch for ${ASSET}: expected ${EXPECTED_SUM}, got ${ACTUAL_SUM}"
fi

chmod 0755 "${STAGE_FILE}"
mv -f "${STAGE_FILE}" "${TARGET_PATH}"
STAGE_FILE=""

printf '[remote] Installed termcast-browser %%s to %%s\n' "${VERSION}" "${TARGET_PATH}" >&2
`

func buildInstallScript(p installScriptParams) string {
	return fmt.Sprintf(
		installScriptTemplate,
		quoteRemoteArg(p.AssetName),
		quoteRemoteArg(p.Version),
		quoteRemoteArg(p.ChecksumsURL),
		quoteRemoteArg(p.AssetURL),
		quoteRemoteArg(p.TargetPath),
	)
}
