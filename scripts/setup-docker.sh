#!/usr/bin/env bash
# Installs and starts Docker Engine on a Linux host so cicd can build Linux
# stages. A Linux host runs Linux containers only; Windows stages need a Windows
# host (or Kubernetes, which is planned).
#
# It asks before each change that needs sudo, and does nothing if Docker already
# works. Safe to re-run.
#
#   scripts/setup-docker.sh [--yes] [--dry-run]
#   scripts/setup-docker.sh --listen-tcp PORT [--dry-run]      (inside a WSL distro, as root)
#
#   --yes             do not ask before installing or changing anything
#   --dry-run         print what would be done and change nothing
#   --listen-tcp PORT also make Docker listen on 127.0.0.1:PORT, so Windows can
#                     reach it. This is the Linux engine for a Windows host, and
#                     is normally run for you by scripts\setup-docker-wsl.ps1.

set -euo pipefail

assume_yes=no
dry_run=no
listen_port=""
while [ $# -gt 0 ]; do
  case "$1" in
    -y | --yes) assume_yes=yes ;;
    -n | --dry-run) dry_run=yes ;;
    --listen-tcp)
      [ $# -ge 2 ] || { echo "--listen-tcp needs a port" >&2; exit 2; }
      listen_port="$2"
      shift
      ;;
    -h | --help) sed -n '2,17p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "Unknown option: $1 (try --help)" >&2; exit 2 ;;
  esac
  shift
done
case "$listen_port" in
  "") ;;
  *[!0-9]*) echo "--listen-tcp needs a port number, not '$listen_port'" >&2; exit 2 ;;
  *) [ "$listen_port" -ge 1 ] && [ "$listen_port" -le 65535 ] || { echo "port $listen_port is out of range" >&2; exit 2; } ;;
esac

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

if [ -z "$listen_port" ] && [ -n "$docker_bin" ] && "$docker_bin" info >/dev/null 2>&1; then
  say "Docker Engine is already running and reachable by this user. Nothing to do."
  exit 0
fi
if grep -qi microsoft /proc/version 2>/dev/null && [ -z "$listen_port" ]; then
  say "WSL detected. This installs Docker Engine inside this distro; for the Windows tool use scripts\\setup-docker-wsl.ps1, which also makes it reachable from Windows."
fi

if [ "$(id -u)" -eq 0 ]; then
  sudo_cmd=()
elif command -v sudo >/dev/null 2>&1; then
  sudo_cmd=(sudo)
else
  die "this needs root. Run it as root or install sudo."
fi

# 0. The WSL engine mode makes Docker listen for Windows, so first refuse the
#    setups it cannot work with, before changing anything.
if [ -n "$listen_port" ]; then
  [ "$dry_run" = yes ] || [ "$(id -u)" -eq 0 ] || die "--listen-tcp must run as root inside the WSL distro (scripts\\setup-docker-wsl.ps1 does this)."
  grep -qi microsoft /proc/version 2>/dev/null || die "--listen-tcp is for the Linux engine inside a WSL distro; this is not WSL."
  [ "$(ps -p 1 -o comm= 2>/dev/null)" = systemd ] || die "systemd is not running in this distro. scripts\\setup-docker-wsl.ps1 enables it and restarts the distro."
  if [ -n "$docker_bin" ] && readlink -f "$docker_bin" | grep -q docker-desktop; then
    die "Docker Desktop's WSL integration provides its own docker command in this distro. Turn it off under Docker Desktop > Settings > Resources > WSL integration, or choose another distro."
  fi
  if grep -qs '"hosts"' /etc/docker/daemon.json; then
    # A listener made by hand is fine if it works. Stop here either way: the
    # drop-in below passes -H, and dockerd does not start with both.
    if [ -n "$docker_bin" ] && ss -ltn 2>/dev/null | grep -q "127.0.0.1:$listen_port " \
      && "$docker_bin" -H "tcp://127.0.0.1:$listen_port" info >/dev/null 2>&1; then
      say "Docker Engine already listens on 127.0.0.1:$listen_port through your own configuration. Nothing to do."
      say "Next, from Windows: cicd setup docker"
      exit 0
    fi
    die "/etc/docker/daemon.json sets \"hosts\", but Docker does not answer on 127.0.0.1:$listen_port. Make \"hosts\" include \"tcp://127.0.0.1:$listen_port\" and restart Docker, or remove that key and run this again to add the listener."
  fi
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
  docker_bin=/usr/bin/docker
else
  say "Docker is already installed: $docker_bin"
fi

# 2. WSL engine mode: listen on loopback TCP for Windows, through a systemd
#    drop-in. The stock unit passes -H fd://, and a second "hosts" source in
#    daemon.json would stop dockerd from starting, so the drop-in replaces
#    ExecStart. The drop-in's text and path are what `cicd setup docker` wrote
#    before this script took over, so an existing install sees no change and
#    dockerd is not restarted for nothing.
if [ -n "$listen_port" ]; then
  dropin=/etc/systemd/system/docker.service.d/wsl-tcp.conf
  if [ "$dry_run" = yes ]; then
    say "would write $dropin so dockerd listens on 127.0.0.1:$listen_port, then reload systemd and restart Docker if that changed anything"
  else
    mkdir -p "$(dirname "$dropin")"
    cat > "$dropin.new" <<DROPIN
# Managed by cicd setup docker.
[Service]
ExecStart=
ExecStart=/usr/bin/dockerd -H unix:///var/run/docker.sock -H tcp://127.0.0.1:$listen_port --containerd=/run/containerd/containerd.sock
DROPIN
    changed=no
    if ! cmp -s "$dropin.new" "$dropin" 2>/dev/null; then mv "$dropin.new" "$dropin"; changed=yes; else rm -f "$dropin.new"; fi
    systemctl daemon-reload
    systemctl enable docker >/dev/null 2>&1 || true
    if [ "$changed" = yes ] || ! systemctl is-active --quiet docker; then
      say "Restarting Docker so it listens on 127.0.0.1:$listen_port..."
      systemctl restart docker
    fi
    for _ in $(seq 1 30); do
      "$docker_bin" info >/dev/null 2>&1 && break
      sleep 1
    done
    "$docker_bin" info >/dev/null 2>&1 || die "Docker did not become ready. Check: journalctl -u docker -n 50"
    # Done only when dockerd itself is listening where Windows will look.
    ss -ltn 2>/dev/null | grep -q "127.0.0.1:$listen_port " || die "Docker is running but not listening on 127.0.0.1:$listen_port. Check: systemctl cat docker"
    say "Docker Engine is listening on 127.0.0.1:$listen_port."
  fi
fi

# 3. Make sure the daemon runs now and after a reboot.
if [ -z "$listen_port" ]; then
  if command -v systemctl >/dev/null 2>&1; then
    if ! systemctl is-active --quiet docker 2>/dev/null; then
      say "Starting the Docker service and enabling it at boot..."
      run "${sudo_cmd[@]}" systemctl enable --now docker
    fi
  else
    say "systemd was not found: start the Docker daemon with your init system, then re-run."
  fi
fi

# 4. Let this user talk to the daemon without sudo. Membership of the docker
#    group is root-equivalent on this machine, so this asks first. Not needed
#    for the WSL engine: Windows reaches it over TCP.
in_group=yes
if [ -z "$listen_port" ] && [ "$(id -u)" -ne 0 ] && ! id -nG "$USER" | tr ' ' '\n' | grep -qx docker; then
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
if [ -n "$listen_port" ]; then
  say "Next, from Windows: cicd setup docker"
  exit 0
fi

# 5. Verify. Until the group change applies, check through sudo instead.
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
# Windows PowerShell 5.1 appends a CRLF when it pipes this file into a distro; stop before it.
exit 0
