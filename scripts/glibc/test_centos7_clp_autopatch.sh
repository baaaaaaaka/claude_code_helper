#!/usr/bin/env bash
set -euo pipefail

# End-to-end smoke for CentOS 7:
# - starts local sshd
# - runs claude-proxy run ... claude --version
# - verifies claude-proxy prepares a host-local glibc compat launch path
# - confirms the shared Claude source binary remains unchanged
# - confirms the compat launch path can still enter Claude's TUI

CLAUDE_PROXY_BIN="${CLAUDE_PROXY_BIN:-/dist/claude-proxy}"
CLAUDE_CLI_TEST_BIN="${CLAUDE_CLI_TEST_BIN:-/dist/claude_cli_test}"
CLAUDE_VERSION="${CLAUDE_VERSION:-${CLAUDE_PATCH_VERSION:-2.1.38}}"
CLAUDE_BUCKET="${CLAUDE_BUCKET:-https://storage.googleapis.com/claude-code-dist-86c565f3-f756-42ad-8dfa-d59b1c096819/claude-code-releases}"
TEST_USER="${TEST_USER:-testuser}"
SSHD_PORT="${SSHD_PORT:-2222}"
GLIBC_COMPAT_REPO="${GLIBC_COMPAT_REPO:-}"
GLIBC_COMPAT_TAG="${GLIBC_COMPAT_TAG:-}"
GLIBC_COMPAT_BUNDLE="${GLIBC_COMPAT_BUNDLE:-}"
HOST_ID="${CLAUDE_PROXY_HOST_ID:-centos7-smoke}"
CACHE_ROOT="${XDG_CACHE_HOME:-/tmp/claude-proxy-cache}"

sshd_pid=""

patch_base_repo() {
  if [[ -f /etc/yum.repos.d/CentOS-Base.repo ]]; then
    sed -i 's/^mirrorlist=/#mirrorlist=/g' /etc/yum.repos.d/CentOS-Base.repo || true
    sed -i 's|^#\?baseurl=http://mirror.centos.org|baseurl=https://vault.centos.org|g' /etc/yum.repos.d/CentOS-Base.repo || true
    sed -i \
      -e 's|/centos/\$releasever|/7.9.2009|g' \
      -e 's|/centos/7|/7.9.2009|g' \
      /etc/yum.repos.d/CentOS-Base.repo || true
    sed -i 's|https://vault.centos.org|https://archive.kernel.org/centos-vault|g' /etc/yum.repos.d/CentOS-Base.repo || true
  fi
}

install_deps() {
  patch_base_repo
  yum -y install ca-certificates curl openssh-server openssh-clients epel-release $([[ -n "$GLIBC_COMPAT_BUNDLE" ]] && printf '%s' tar)
  yum -y install patchelf
}

setup_sshd() {
  if ! id "$TEST_USER" >/dev/null 2>&1; then
    useradd -m -s /bin/bash "$TEST_USER"
  fi
  if command -v chpasswd >/dev/null 2>&1; then
    echo "$TEST_USER:ci-password" | chpasswd
  fi

  mkdir -p /run/sshd || true
  ssh-keygen -A
  ssh-keygen -t ed25519 -N "" -f /tmp/claude_proxy_test_key >/dev/null

  mkdir -p "/home/$TEST_USER/.ssh"
  cat /tmp/claude_proxy_test_key.pub > "/home/$TEST_USER/.ssh/authorized_keys"
  chown -R "$TEST_USER:$TEST_USER" "/home/$TEST_USER/.ssh" /tmp/claude_proxy_test_key /tmp/claude_proxy_test_key.pub
  chmod 700 "/home/$TEST_USER/.ssh"
  chmod 600 "/home/$TEST_USER/.ssh/authorized_keys" /tmp/claude_proxy_test_key
  chmod 644 /tmp/claude_proxy_test_key.pub

  cat > /tmp/sshd_config <<EOF
Port ${SSHD_PORT}
ListenAddress 127.0.0.1
HostKey /etc/ssh/ssh_host_ed25519_key
PidFile /tmp/sshd.pid
PermitRootLogin no
PasswordAuthentication no
ChallengeResponseAuthentication no
KbdInteractiveAuthentication no
UsePAM yes
PubkeyAuthentication yes
AuthorizedKeysFile %h/.ssh/authorized_keys
StrictModes no
Subsystem sftp internal-sftp
AllowUsers ${TEST_USER}
LogLevel ERROR
EOF

  /usr/sbin/sshd -t -f /tmp/sshd_config
  /usr/sbin/sshd -D -e -f /tmp/sshd_config >/tmp/sshd.log 2>&1 &
  sshd_pid=$!

  for _ in $(seq 1 50); do
    if ssh -p "$SSHD_PORT" \
      -o BatchMode=yes \
      -o StrictHostKeyChecking=no \
      -o UserKnownHostsFile=/dev/null \
      -i /tmp/claude_proxy_test_key \
      "${TEST_USER}@127.0.0.1" exit >/dev/null 2>&1; then
      return
    fi
    if ! kill -0 "$sshd_pid" 2>/dev/null; then
      echo "sshd exited early" >&2
      wait "$sshd_pid" || true
      exit 1
    fi
    sleep 0.1
  done

  if [[ -f /tmp/sshd.log ]]; then
    echo "--- sshd log ---" >&2
    sed -n '1,120p' /tmp/sshd.log >&2
  fi
  echo "sshd did not become ready in time" >&2
  exit 1
}

prepare_runtime() {
  if [[ ! -x "$CLAUDE_PROXY_BIN" ]]; then
    echo "missing claude-proxy binary at $CLAUDE_PROXY_BIN" >&2
    exit 1
  fi

  mkdir -p /tmp/claude

  CLAUDE_URL="${CLAUDE_BUCKET}/${CLAUDE_VERSION}/linux-x64/claude"
  curl -fsSL "$CLAUDE_URL" -o /tmp/claude/claude
  chmod +x /tmp/claude/claude
}

run_clp_smoke() {
  cat > /tmp/config.json <<EOF
{
  "version": 1,
  "profiles": [
    {
      "id": "p1",
      "name": "p1",
      "host": "127.0.0.1",
      "port": ${SSHD_PORT},
      "user": "${TEST_USER}",
      "sshArgs": [
        "-i",
        "/tmp/claude_proxy_test_key",
        "-o",
        "StrictHostKeyChecking=no",
        "-o",
        "UserKnownHostsFile=/dev/null",
        "-o",
        "IdentitiesOnly=yes",
        "-o",
        "GSSAPIAuthentication=no"
      ],
      "createdAt": "2026-02-10T00:00:00Z"
    }
  ],
  "instances": []
}
EOF

  local source_path="/tmp/claude/claude"
  local source_sha_before
  source_sha_before="$(sha256sum "$source_path" | awk '{print $1}')"

  local -a run_env=(
    "CLAUDE_PROXY_GLIBC_COMPAT=1"
    "CLAUDE_PROXY_HOST_ID=${HOST_ID}"
    "XDG_CACHE_HOME=${CACHE_ROOT}"
  )
  if [[ -n "$GLIBC_COMPAT_BUNDLE" ]]; then
    local compat_root="/tmp/glibc-compat-root"
    rm -rf "$compat_root"
    mkdir -p "$compat_root"
    tar -C "$compat_root" -xJf "$GLIBC_COMPAT_BUNDLE"
    run_env+=("CLAUDE_PROXY_GLIBC_COMPAT_ROOT=$compat_root")
  elif [[ -n "$GLIBC_COMPAT_REPO" ]]; then
    run_env+=("CLAUDE_PROXY_GLIBC_COMPAT_REPO=$GLIBC_COMPAT_REPO")
  fi
  if [[ -z "$GLIBC_COMPAT_BUNDLE" && -n "$GLIBC_COMPAT_TAG" ]]; then
    run_env+=("CLAUDE_PROXY_GLIBC_COMPAT_TAG=$GLIBC_COMPAT_TAG")
  fi

  set +e
  run_out="$(
    env "${run_env[@]}" \
      timeout 180s "$CLAUDE_PROXY_BIN" --config /tmp/config.json run p1 -- "$source_path" --version 2>&1
  )"
  run_ec=$?
  set -e

  echo "[clp run exit=${run_ec}]"
  echo "$run_out"

  if [[ "$run_ec" -ne 0 ]]; then
    echo "claude-proxy run failed" >&2
    exit 1
  fi
  if ! grep -q "(Claude Code)" <<<"$run_out"; then
    echo "expected Claude Code version output, got: $run_out" >&2
    exit 1
  fi
  if grep -q "GLIBC_" <<<"$run_out"; then
    echo "unexpected GLIBC symbol errors after clp patch" >&2
    exit 1
  fi

  local source_sha_after
  source_sha_after="$(sha256sum "$source_path" | awk '{print $1}')"
  echo "[source sha before] ${source_sha_before}"
  echo "[source sha after ] ${source_sha_after}"
  if [[ "$source_sha_before" != "$source_sha_after" ]]; then
    echo "shared Claude source binary was modified" >&2
    exit 1
  fi
  if [[ -e "${source_path}.claude-proxy.bak" ]]; then
    echo "unexpected source-side backup file created at ${source_path}.claude-proxy.bak" >&2
    exit 1
  fi

  local mirror_root="${CACHE_ROOT}/claude-proxy/hosts/${HOST_ID}/claude"
  local mirror_path
  mirror_path="$(find "$mirror_root" -type f -name "$(basename "$source_path")" | head -n 1 || true)"
  if [[ -z "$mirror_path" ]]; then
    echo "expected host-local glibc compat mirror under ${mirror_root}" >&2
    exit 1
  fi
  if [[ "$mirror_path" == "$source_path" ]]; then
    echo "mirror path unexpectedly points at the shared source binary" >&2
    exit 1
  fi

  local compat_mode="mirror"
  local interp=""
  local rpath=""
  set +e
  interp="$(patchelf --print-interpreter "$mirror_path" 2>/dev/null)"
  local interp_ec=$?
  if [[ "$interp_ec" -eq 0 ]]; then
    rpath="$(patchelf --print-rpath "$mirror_path" 2>/dev/null || true)"
  fi
  set -e

  echo "[compat path] ${mirror_path}"
  if [[ "$interp" == */glibc-2.31/lib/ld-linux-x86-64.so.2 ]]; then
    echo "[compat mode] mirror"
    echo "[mirror interpreter] ${interp}"
    echo "[mirror rpath] ${rpath}"
    local glibc_lib_dir
    glibc_lib_dir="$(dirname "$interp")"
    if [[ ! -f "${glibc_lib_dir}/libc.so.6" ]]; then
      echo "patched glibc runtime missing libc.so.6 in ${glibc_lib_dir}" >&2
      exit 1
    fi
    if grep -q "${glibc_lib_dir}" <<<"$rpath" || \
      { [[ "$rpath" == '$ORIGIN/glibc-lib' || "$rpath" == '$ORIGIN/glibc-lib:'* ]] && \
        [[ "$(readlink "$(dirname "$mirror_path")/glibc-lib")" == "$glibc_lib_dir" ]]; }; then
      echo "[mirror launch] rpath includes glibc lib dir"
    else
      echo "mirror RPATH does not resolve to the compatibility libraries" >&2
      exit 1
    fi
  elif grep -q "using glibc compat wrapper" <<<"$run_out"; then
    compat_mode="wrapper"
    echo "[compat mode] wrapper"
    local wrapper_path
    wrapper_path="$(printf '%s\n' "$run_out" | sed -n 's/.*using glibc compat wrapper \([^ ]*\) for.*/\1/p' | tail -n 1)"
    if [[ -n "$wrapper_path" ]]; then
      echo "[wrapper path] ${wrapper_path}"
      if [[ ! -x "$wrapper_path" ]]; then
        echo "wrapper fallback path is not executable: ${wrapper_path}" >&2
        exit 1
      fi
    fi
  else
    echo "expected patched mirror or wrapper fallback, got interpreter: ${interp}" >&2
    exit 1
  fi

  if [[ ! -x "$CLAUDE_CLI_TEST_BIN" ]]; then
    echo "missing claude CLI test binary at $CLAUDE_CLI_TEST_BIN" >&2
    exit 1
  fi

  echo "[centos7 tui] verifying patched Claude enters TUI via Go integration test"
  env \
    "${run_env[@]}" \
    CLAUDE_PATCH_TEST=1 \
    CLAUDE_PATCH_SKIP_PRECHECK=1 \
    CLAUDE_PATCH_VERSION="$CLAUDE_VERSION" \
    CLAUDE_PATCH_BUCKET="$CLAUDE_BUCKET" \
    "$CLAUDE_CLI_TEST_BIN" -test.run '^TestClaudePatch(Integration(|RetriesKnownFailure)|RulesIntegration|BypassRuntimeIntegration|PermissionEngineIntegration)$' -test.count=1 -test.v

  echo "PASS: claude-proxy used a host-local glibc compat ${compat_mode} path on CentOS 7."
}

cleanup() {
  if [[ -n "$sshd_pid" ]]; then
    kill "$sshd_pid" 2>/dev/null || true
  fi
}
trap cleanup EXIT

install_deps
setup_sshd
prepare_runtime
run_clp_smoke
