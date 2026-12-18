#!/usr/bin/env bash
# Installs and starts Docker Engine on a Linux host so cicd can build Linux
# stages. A Linux host runs Linux containers only; Windows stages need a Windows
# host (or Kubernetes, which is planned).
#
# It asks before each change that needs sudo, and does nothing if Docker already
# works. Safe to re-run.
#
#   scripts/setup-docker.sh [--yes] [--dry-run]
#
#   --yes      do not ask before installing or changing anything
#   --dry-run  print what would be done and change nothing

set -euo pipefail

assume_yes=no
dry_run=no
for arg in "$@"; do
  case "$arg" in
    -y | --yes) assume_yes=yes ;;
    -n | --dry-run) dry_run=yes ;;
    -h | --help) sed -n '2,12p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "Unknown option: $arg (try --help)" >&2; exit 2 ;;
  esac
done

say() { printf '[setup-docker] %s\n' "$*"; }
die() { printf '[setup-docker] ERROR: %s\n' "$*" >&2; exit 1; }

confirm() {
  # Nothing changes in a dry run, so there is nothing to ask about.
  [ "$assume_yes" = yes ] || [ "$dry_run" = yes ] && return 0
  [ -t 0 ] || die "$1 -- run this script from a terminal, or pass --yes."
  read -r -p "[setup-docker] $1 [y/N] " reply
  case "$reply" in y | Y | yes | YES) return 0 ;; *) return 1 ;; esac
}

# run prints a change and performs it, unless this is a dry run.
run() {
  if [ "$dry_run" = yes ]; then say "would run: $*"; return 0; fi
  "$@"
}

[ "$(uname -s)" = Linux ] || die "this script is for Linux hosts. On Windows run scripts\\setup-docker.ps1; on macOS use Docker Desktop."

# Inside WSL the Windows docker.exe is on PATH under /mnt; it is not an engine here.
docker_bin="$(command -v docker 2>/dev/null || true)"
case "$docker_bin" in /mnt/*) docker_bin="" ;; esac
if [ -n "$docker_bin" ] && "$docker_bin" info >/dev/null 2>&1; then
  say "Docker Engine is already running and reachable by this user. Nothing to do."
  exit 0
fi
if grep -qi microsoft /proc/version 2>/dev/null; then
  say "WSL detected. This installs Docker Engine inside this distro; cicd normally does that for you with 'cicd setup docker' on Windows."
fi

if [ "$(id -u)" -eq 0 ]; then
  sudo_cmd=()
elif command -v sudo >/dev/null 2>&1; then
  sudo_cmd=(sudo)
else
  die "this needs root. Run it as root or install sudo."
fi

# 1. Install Docker Engine from Docker's official convenience script.
if [ -z "$docker_bin" ]; then
  command -v curl >/dev/null 2>&1 || die "curl is required to download the Docker installer."
  confirm "Docker is not installed. Download https://get.docker.com and run it with ${sudo_cmd[*]:-root rights}?" \
    || die "Docker Engine is required. Install it from https://docs.docker.com/engine/install/ and re-run."
  installer="$(mktemp)"
  trap 'rm -f "$installer"' EXIT
  say "Downloading the Docker installer..."
  run curl -fsSL https://get.docker.com -o "$installer"
  say "Installing Docker Engine (this can take a few minutes)..."
  run "${sudo_cmd[@]}" sh "$installer"
else
  say "Docker is already installed: $docker_bin"
fi

# 2. Make sure the daemon runs now and after a reboot.
if command -v systemctl >/dev/null 2>&1; then
  if ! systemctl is-active --quiet docker 2>/dev/null; then
    say "Starting the Docker service and enabling it at boot..."
    run "${sudo_cmd[@]}" systemctl enable --now docker
  fi
else
  say "systemd was not found: start the Docker daemon with your init system, then re-run."
fi

# 3. Let this user talk to the daemon without sudo. Membership of the docker
#    group is root-equivalent on this machine, so this asks first.
in_group=yes
if [ "$(id -u)" -ne 0 ] && ! id -nG "$USER" | tr ' ' '\n' | grep -qx docker; then
  in_group=no
  if confirm "Add $USER to the docker group (lets $USER run Docker without sudo; this is root-equivalent)?"; then
    run "${sudo_cmd[@]}" usermod -aG docker "$USER"
    [ "$dry_run" = yes ] || say "Added $USER to the docker group. Log out and back in for it to apply (or run: newgrp docker)."
  else
    say "Skipped. cicd needs this user to reach Docker without sudo."
  fi
fi

if [ "$dry_run" = yes ]; then
  say "Dry run finished; nothing was changed."
  exit 0
fi

# 4. Verify. Until the group change applies, check through sudo instead.
if docker info >/dev/null 2>&1; then
  say "Docker Engine is running. This host builds Linux stages only."
elif "${sudo_cmd[@]}" docker info >/dev/null 2>&1; then
  if [ "$in_group" = yes ]; then
    die "Docker runs, but this user cannot reach it. Check the permissions of /var/run/docker.sock."
  fi
  say "Docker Engine is running, but this shell is not yet in the docker group. Log out and back in, then run: cicd setup docker"
  exit 0
else
  die "Docker did not start. Check: sudo journalctl -u docker -n 50"
fi
say "Next: run 'cicd setup docker' to confirm, then 'cicd serve'."
