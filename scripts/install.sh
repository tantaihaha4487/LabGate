#!/usr/bin/env bash
set -euo pipefail
release=$(cd -- "$(dirname -- "$0")" && pwd)
case $(uname -s) in Linux) ;; *) printf 'LabGate currently supports Linux.\n' >&2; exit 1;; esac
case $(uname -m) in x86_64) arch=amd64;; aarch64|arm64) arch=arm64;; *) printf 'Unsupported architecture.\n' >&2; exit 1;; esac
[[ -f ${release}/SHA256SUMS ]] || { printf 'Run this installer from the extracted release archive.\n' >&2; exit 1; }
(cd "${release}" && sha256sum --check --quiet SHA256SUMS)
[[ ${release##*/} == "labgate-linux-${arch}" ]] || { printf 'Download the %s release for this machine.\n' "${arch}" >&2; exit 1; }
[[ -r /etc/os-release ]] || { printf 'Cannot detect Linux distribution.\n' >&2; exit 1; }
source /etc/os-release
source "${release}/machine-setup/labgate-platform.sh"
family=$(labgate_classify_platform "${ID:-}" "${ID_LIKE:-}" || true)
[[ -n ${family} ]] || { printf 'Supported distributions: Debian/Raspberry Pi OS, Ubuntu, and Arch families.\n' >&2; exit 1; }
printf 'Detected %s (%s).\n' "${PRETTY_NAME:-${ID}}" "${arch}"
role=${1:-}
if [[ -z ${role} ]]; then
  printf 'Install LabGate:\n  1) Pi / server\n  2) Admin client\n  3) Lab machine\n'
  read -r -p 'Choose [1–3]: ' role
fi

protect_server_files() {
  local file owner service_uid staged
  service_uid=$(id -u labgate-server)
  for file in /etc/labgate/server.json /etc/labgate/provisioner_key; do
    [[ -e ${file} || -L ${file} ]] || continue
    if [[ ! -f ${file} || -L ${file} || $(stat -c '%h' -- "${file}") != 1 ]]; then
      printf 'Server setup requires a regular, unlinked file: %s\n' "${file}" >&2
      return 1
    fi
    owner=$(stat -c '%u' -- "${file}")
    if [[ ${owner} != 0 && ${owner} != "${service_uid}" ]]; then
      printf 'Unexpected ownership for server file: %s\n' "${file}" >&2
      return 1
    fi
    if [[ ${owner} == 0 && $(stat -c '%G:%a' -- "${file}") == labgate-server:640 ]]; then
      continue
    fi
    staged=$(mktemp /etc/labgate/.adopt.XXXXXX) || return 1
    # The old inode may still have a writable descriptor held by the service.
    if ! install -o root -g labgate-server -m 0640 -- "${file}" "${staged}" \
      || ! mv -fT -- "${staged}" "${file}"; then
      rm -f -- "${staged}"
      return 1
    fi
  done
}

case ${role} in
  1|server)
    [[ ${EUID} -eq 0 ]] || exec sudo -- "$0" server
    command -v systemctl >/dev/null || { printf 'systemd is required.\n' >&2; exit 1; }
    command -v systemd-sysusers >/dev/null || { printf 'systemd-sysusers is required.\n' >&2; exit 1; }
    install -d -m 0755 /etc/sysusers.d
    install -m 0755 "${release}/labgate" "${release}/labgate-migrate" /usr/local/bin/
    printf 'u labgate-server - "LabGate server" /var/lib/labgate-server /usr/sbin/nologin\n' >/etc/sysusers.d/labgate-server.conf
    systemd-sysusers /etc/sysusers.d/labgate-server.conf
    install -d -o labgate-server -g labgate-server -m 0700 /var/lib/labgate-server
    if [[ -e /etc/labgate || -L /etc/labgate ]]; then
      if [[ ! -d /etc/labgate || -L /etc/labgate || $(stat -c '%u' -- /etc/labgate) != 0 ]] \
        || (( (8#$(stat -c '%a' -- /etc/labgate) & 8#022) != 0 )); then
        printf 'Server setup requires a root-controlled /etc/labgate directory.\n' >&2
        exit 1
      fi
    fi
    install -d -o root -g labgate-server -m 0750 /etc/labgate
    protect_server_files
    /usr/local/bin/labgate setup --server --config /etc/labgate/server.json
    protect_server_files
    cat >/etc/systemd/system/labgate.service <<'UNIT'
[Unit]
Description=LabGate server
After=network-online.target tailscaled.service
Wants=network-online.target
[Service]
User=labgate-server
Group=labgate-server
ExecStart=/usr/local/bin/labgate serve
WorkingDirectory=/var/lib/labgate-server
Restart=on-failure
RestartSec=5
UMask=0077
NoNewPrivileges=yes
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes
ReadWritePaths=/var/lib/labgate-server
[Install]
WantedBy=multi-user.target
UNIT
    systemctl daemon-reload
    if runuser -u labgate-server -- /usr/local/bin/labgate check --config /etc/labgate/server.json >/dev/null 2>&1; then
      systemctl enable --now labgate
      printf 'Installed and started with the existing prepared database.\n'
      exit 0
    fi
    printf '\nInstalled. Database creation/upgrade is ALWAYS a separate explicit operation:\n  sudo -u labgate-server labgate-migrate\nThen start the prepared service:\n  sudo systemctl enable --now labgate\n'
    ;;
  2|client)
    [[ ${EUID} -eq 0 ]] || exec sudo -- "$0" client
    command -v systemd-sysusers >/dev/null || { printf 'systemd-sysusers is required.\n' >&2; exit 1; }
    install -d -m 0755 /etc/sysusers.d
    install -m 0755 "${release}/labgate" /usr/local/bin/labgate
    printf 'Installed. Run labgate as your normal user to connect and sign in.\n'
    ;;
  3|machine)
    [[ ${EUID} -eq 0 ]] || exec sudo -- "$0" machine
    install -m 0755 "${release}/labgate" /usr/local/bin/labgate
    exec bash "${release}/machine-setup/install-machine.sh" --local
    ;;
  *) printf 'Choose server, client, or machine.\n' >&2; exit 1;;
esac
