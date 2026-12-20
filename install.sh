#!/usr/bin/env sh
set -eu

REPO="${TERMCAST_REPO:-lw396/termcast-browser}"
VERSION="${TERMCAST_VERSION:-latest}"
INSTALL_DIR="${TERMCAST_INSTALL_DIR:-${HOME}/.local/bin}"
BASE_URL_OVERRIDE="${TERMCAST_BASE_URL:-}"

TMP_DIR=""
STAGE_FILE=""

fail() {
	printf 'termcast-browser install: %s\n' "$*" >&2
	exit 1
}

cleanup() {
	if [ -n "${STAGE_FILE}" ]; then
		rm -f "${STAGE_FILE}"
	fi
	if [ -n "${TMP_DIR}" ]; then
		rm -rf "${TMP_DIR}"
	fi
}

trap cleanup EXIT HUP INT TERM

detect_os() {
	raw_os="${TERMCAST_OS:-$(uname -s)}"
	case "${raw_os}" in
		Linux|linux) printf 'linux' ;;
		Darwin|darwin) printf 'darwin' ;;
		*) fail "unsupported OS: ${raw_os} (supported: linux, darwin)" ;;
	esac
}

detect_arch() {
	raw_arch="${TERMCAST_ARCH:-$(uname -m)}"
	case "${raw_arch}" in
		x86_64|amd64) printf 'amd64' ;;
		aarch64|arm64) printf 'arm64' ;;
		*) fail "unsupported architecture: ${raw_arch} (supported: amd64, arm64)" ;;
	esac
}

resolve_base_url() {
	if [ -n "${BASE_URL_OVERRIDE}" ]; then
		printf '%s' "${BASE_URL_OVERRIDE%/}"
		return
	fi
	if [ -z "${VERSION}" ] || [ "${VERSION}" = "latest" ]; then
		printf 'https://github.com/%s/releases/latest/download' "${REPO}"
		return
	fi
	printf 'https://github.com/%s/releases/download/%s' "${REPO}" "${VERSION}"
}

download_file() {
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

main() {
	os="$(detect_os)"
	arch="$(detect_arch)"
	asset="termcast-browser-${os}-${arch}"
	base_url="$(resolve_base_url)"

	tmp_root="${TMPDIR:-/tmp}"
	TMP_DIR="$(mktemp -d "${tmp_root%/}/termcast-install.XXXXXX")"
	checksums_path="${TMP_DIR}/checksums.txt"
	binary_path="${TMP_DIR}/${asset}"

	printf 'Downloading %s...\n' "${asset}"
	download_file "${base_url}/checksums.txt" "${checksums_path}" || fail "failed to download checksums.txt from ${base_url}"
	download_file "${base_url}/${asset}" "${binary_path}" || fail "failed to download ${asset} from ${base_url}"

	expected_sum="$(lookup_checksum "${checksums_path}" "${asset}")" || fail "checksum entry not found for ${asset}"
	actual_sum="$(sha256_file "${binary_path}")"
	if [ "${actual_sum}" != "${expected_sum}" ]; then
		fail "SHA256 mismatch for ${asset}: expected ${expected_sum}, got ${actual_sum}"
	fi

	mkdir -p "${INSTALL_DIR}"
	STAGE_FILE="$(mktemp "${INSTALL_DIR}/.termcast-browser.XXXXXX")"
	cp "${binary_path}" "${STAGE_FILE}"
	chmod 0755 "${STAGE_FILE}"
	mv -f "${STAGE_FILE}" "${INSTALL_DIR}/termcast-browser"
	STAGE_FILE=""

	printf 'Installed termcast-browser to %s/termcast-browser\n' "${INSTALL_DIR}"
	case ":${PATH:-}:" in
		*":${INSTALL_DIR}:"*) ;;
		*) printf 'Add %s to your PATH to run termcast-browser directly.\n' "${INSTALL_DIR}" ;;
	esac
}

main "$@"
