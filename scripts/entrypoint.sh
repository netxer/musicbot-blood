#!/usr/bin/env bash
set -euo pipefail

export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/tmp/runtime-bot}"
mkdir -p "$XDG_RUNTIME_DIR"
chmod 700 "$XDG_RUNTIME_DIR"

export DISPLAY="${CHROME_DISPLAY:-:99}"
export PULSE_SERVER="unix:${XDG_RUNTIME_DIR}/pulse/native"
unset DBUS_SESSION_BUS_ADDRESS

case "$(uname -m)" in
  x86_64|amd64)
    WIDEVINE_ARCH="linux_x64"
    ;;
  aarch64|arm64)
    WIDEVINE_ARCH="linux_arm64"
    ;;
  *)
    echo "ERROR: Unsupported architecture: $(uname -m)" >&2
    exit 1
    ;;
esac

WIDEVINE_SO="/opt/google/chrome/WidevineCdm/_platform_specific/${WIDEVINE_ARCH}/libwidevinecdm.so"
if [ ! -f "$WIDEVINE_SO" ]; then
  echo "ERROR: Widevine CDM missing at $WIDEVINE_SO" >&2
  exit 1
fi
echo "Widevine CDM verified at $WIDEVINE_SO"

display_num="${DISPLAY#:}"
display_num="${display_num%%.*}"
rm -f "/tmp/.X${display_num}-lock" "/tmp/.X11-unix/X${display_num}"

xvfb_pid=""
pa_pid=""
bot_pid=""

cleanup() {
  local code=$?
  if [ -n "$bot_pid" ] && kill -0 "$bot_pid" 2>/dev/null; then
    kill -TERM "$bot_pid" 2>/dev/null || true
    wait "$bot_pid" 2>/dev/null || true
  fi
  if [ -n "$pa_pid" ] && kill -0 "$pa_pid" 2>/dev/null; then
    kill -TERM "$pa_pid" 2>/dev/null || true
    wait "$pa_pid" 2>/dev/null || true
  fi
  if [ -n "$xvfb_pid" ] && kill -0 "$xvfb_pid" 2>/dev/null; then
    kill -TERM "$xvfb_pid" 2>/dev/null || true
    wait "$xvfb_pid" 2>/dev/null || true
  fi
  exit "$code"
}
trap cleanup EXIT INT TERM

Xvfb "$DISPLAY" -screen 0 1280x720x24 -nolisten tcp &
xvfb_pid=$!

for _ in $(seq 1 30); do
  if [ -S "/tmp/.X11-unix/X${display_num}" ]; then
    break
  fi
  if ! kill -0 "$xvfb_pid" 2>/dev/null; then
    echo "ERROR: Xvfb exited unexpectedly" >&2
    exit 1
  fi
  sleep 0.1
done

PULSE_CONFIG_DIR="${HOME:-/home/bot}/.config/pulse"
rm -rf "${XDG_RUNTIME_DIR}/pulse" "$PULSE_CONFIG_DIR" 2>/dev/null || true
mkdir -p "$PULSE_CONFIG_DIR"

cat > "${PULSE_CONFIG_DIR}/daemon.conf" <<'EOF'
default-sample-format = float32le
default-sample-rate = 48000
alternate-sample-rate = 44100
default-fragments = 4
default-fragment-size-msec = 25
resample-method = soxr-hq
high-priority = no
realtime-scheduling = no
enable-shm = no
enable-memfd = no
EOF

cat > "${PULSE_CONFIG_DIR}/client.conf" <<'EOF'
autospawn = no
enable-shm = no
enable-memfd = no
EOF

env -u DISPLAY -u DBUS_SESSION_BUS_ADDRESS pulseaudio -n \
  --daemonize=no \
  --exit-idle-time=-1 \
  --disallow-exit \
  --resample-method=soxr-hq \
  --realtime=no \
  --high-priority=no \
  --load="module-native-protocol-unix auth-anonymous=1 auth-cookie-enabled=0" \
  --load="module-null-sink sink_name=default_null rate=48000 channels=2 format=float32le" \
  --load="module-always-sink" \
  --log-target=stderr \
  --log-level=error &
pa_pid=$!

pa_ready=0
for _ in $(seq 1 50); do
  if pactl info >/dev/null 2>&1; then
    pa_ready=1
    break
  fi
  if ! kill -0 "$pa_pid" 2>/dev/null; then
    echo "ERROR: PulseAudio exited unexpectedly" >&2
    exit 1
  fi
  sleep 0.1
done

if [ "$pa_ready" -ne 1 ]; then
  echo "ERROR: PulseAudio failed to become ready in time" >&2
  exit 1
fi

/usr/local/bin/musicbot &
bot_pid=$!
wait "$bot_pid"
