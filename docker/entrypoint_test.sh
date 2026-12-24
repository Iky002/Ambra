#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
ENTRYPOINT="${SCRIPT_DIR}/entrypoint.sh"
ORIG_PATH="${PATH:-/usr/bin:/bin}"

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

MOCK_BIN="${TMP_DIR}/bin"
mkdir -p "$MOCK_BIN"

cat > "${MOCK_BIN}/id" <<'EOF'
#!/bin/sh
case "${1:-}" in
  -u) printf '%s\n' "${MOCK_ID_U:-0}" ;;
  -g) printf '%s\n' "${MOCK_ID_G:-0}" ;;
  -G) printf '%s\n' "${MOCK_ID_GROUPS:-0}" ;;
  *) printf 'uid=%s gid=%s\n' "${MOCK_ID_U:-0}" "${MOCK_ID_G:-0}" ;;
esac
EOF

cat > "${MOCK_BIN}/setpriv" <<'EOF'
#!/bin/sh
printf 'SETPRIV|HOME=%s|ARGS=%s\n' "${HOME:-}" "$*" > "${MOCK_OUT}"
exit 0
EOF

cat > "${MOCK_BIN}/stat" <<'EOF'
#!/bin/sh
if [ "${1:-}" = "-c" ] && [ "${2:-}" = "%u:%g" ]; then
  target="${3:-}"
  if [ -n "${MOCK_MISMATCH_PATH:-}" ] && [ "$target" = "$MOCK_MISMATCH_PATH" ]; then
    printf '%s\n' "${MOCK_MISMATCH_OWNER:-0:0}"
  else
    printf '%s\n' "${MOCK_STAT_OWNER:-1000:1000}"
  fi
  exit 0
fi
exit 1
EOF

cat > "${MOCK_BIN}/chown" <<'EOF'
#!/bin/sh
printf 'CHOWN|%s\n' "$*" >> "${MOCK_CHOWN_LOG}"
if [ "${MOCK_CHOWN_FAIL:-0}" = "1" ]; then
  exit 1
fi
exit 0
EOF

cat > "${MOCK_BIN}/fake-ambra" <<'EOF'
#!/bin/sh
printf 'DIRECT|HOME=%s|ARGS=%s\n' "${HOME:-}" "$*" > "${MOCK_OUT}"
exit 0
EOF

chmod +x "${MOCK_BIN}/id" "${MOCK_BIN}/setpriv" "${MOCK_BIN}/stat" "${MOCK_BIN}/chown" "${MOCK_BIN}/fake-ambra"

assert_contains() {
  haystack="$1"
  needle="$2"
  label="$3"
  case "$haystack" in
    *"$needle"*) ;;
    *)
      printf 'FAIL [%s]: expected to contain %s, got:\n%s\n' "$label" "$needle" "$haystack" >&2
      exit 1
      ;;
  esac
}

run_case() {
  case_name="$1"
  shift
  OUT_FILE="${TMP_DIR}/${case_name}.out"
  ERR_FILE="${TMP_DIR}/${case_name}.err"
  CHOWN_FILE="${TMP_DIR}/${case_name}.chown"
  DATA_DIR="${TMP_DIR}/data_${case_name}"
  rm -f "$OUT_FILE" "$ERR_FILE" "$CHOWN_FILE"
  mkdir -p "$DATA_DIR"
  : > "$CHOWN_FILE"
  env -i \
    PATH="${MOCK_BIN}:${ORIG_PATH}" \
    MOCK_OUT="$OUT_FILE" \
    MOCK_CHOWN_LOG="$CHOWN_FILE" \
    "$@" \
    sh "$ENTRYPOINT" fake-ambra -data "$DATA_DIR" 2>"$ERR_FILE"
}

# 1. No env vars -> fallback 1000:1000, HOME=$DATA_DIR
run_case default_fallback MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0
out="$(cat "${TMP_DIR}/default_fallback.out")"
err="$(cat "${TMP_DIR}/default_fallback.err")"
assert_contains "$out" "SETPRIV|HOME=${TMP_DIR}/data_default_fallback|ARGS=--reuid=1000 --regid=1000 --clear-groups -- fake-ambra -data ${TMP_DIR}/data_default_fallback" "default_fallback exec"
assert_contains "$err" "ambra entrypoint: running as uid=1000 gid=1000" "default_fallback log"

# 2. PUID=0 PGID=0 -> 0:0 direct exec with HOME=$DATA_DIR
run_case puid_root MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 PUID=0 PGID=0
out="$(cat "${TMP_DIR}/puid_root.out")"
err="$(cat "${TMP_DIR}/puid_root.err")"
assert_contains "$out" "DIRECT|HOME=${TMP_DIR}/data_puid_root|ARGS=-data ${TMP_DIR}/data_puid_root" "puid_root exec"
assert_contains "$err" "ambra entrypoint: running as uid=0 gid=0" "puid_root log"

# 2b. PUID=0 PGID=0 with GIDLIST -> setpriv 0:0 with HOME=$DATA_DIR
run_case puid_root_gidlist MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 PUID=0 PGID=0 GIDLIST=44
out="$(cat "${TMP_DIR}/puid_root_gidlist.out")"
assert_contains "$out" "SETPRIV|HOME=${TMP_DIR}/data_puid_root_gidlist|ARGS=--reuid=0 --regid=0 --groups=0,44 -- fake-ambra -data ${TMP_DIR}/data_puid_root_gidlist" "puid_root_gidlist exec"

# 3. UID=0 GID=0 (without PUID/PGID) -> 0:0 direct exec with HOME=$DATA_DIR
run_case env_uid_root MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 UID=0 GID=0
out="$(cat "${TMP_DIR}/env_uid_root.out")"
err="$(cat "${TMP_DIR}/env_uid_root.err")"
assert_contains "$out" "DIRECT|HOME=${TMP_DIR}/data_env_uid_root|ARGS=-data ${TMP_DIR}/data_env_uid_root" "env_uid_root exec"
assert_contains "$err" "ambra entrypoint: running as uid=0 gid=0" "env_uid_root log"

# 4. PUID=1026 PGID=100 GIDLIST=44,109 -> 1026:100 with supplementary groups 44,109
run_case custom_uid_gidlist MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 PUID=1026 PGID=100 GIDLIST=44,109
out="$(cat "${TMP_DIR}/custom_uid_gidlist.out")"
err="$(cat "${TMP_DIR}/custom_uid_gidlist.err")"
assert_contains "$out" "SETPRIV|HOME=${TMP_DIR}/data_custom_uid_gidlist|ARGS=--reuid=1026 --regid=100 --groups=44,109 -- fake-ambra -data ${TMP_DIR}/data_custom_uid_gidlist" "custom_uid_gidlist exec"
assert_contains "$err" "ambra entrypoint: running as uid=1026 gid=100" "custom_uid_gidlist log"

# 5. GIDLIST glob safety & unknown group warning
run_case gidlist_warn MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 PUID=1026 PGID=100 GIDLIST="44,no_such_group_xyz,*"
out="$(cat "${TMP_DIR}/gidlist_warn.out")"
err="$(cat "${TMP_DIR}/gidlist_warn.err")"
assert_contains "$out" "--groups=44 --" "gidlist_warn valid group kept"
assert_contains "$err" "unable to resolve group 'no_such_group_xyz'" "gidlist_warn unknown group"
assert_contains "$err" "unable to resolve group '*'" "gidlist_warn glob not expanded"

# 6. needs_chown detects nested cache/images mismatch & warns when chown fails
DATA_NESTED="${TMP_DIR}/data_nested_chown"
mkdir -p "${DATA_NESTED}/cache/images"
run_case nested_chown \
  MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 \
  PUID=1000 PGID=1000 \
  MOCK_STAT_OWNER=1000:1000 \
  MOCK_MISMATCH_PATH="${DATA_NESTED}/cache/images" \
  MOCK_MISMATCH_OWNER=0:0 \
  MOCK_CHOWN_FAIL=1
chown_log="$(cat "${TMP_DIR}/nested_chown.chown")"
err="$(cat "${TMP_DIR}/nested_chown.err")"
assert_contains "$chown_log" "CHOWN|-RP -h 1000:1000 ${DATA_NESTED}" "nested_chown triggered"
assert_contains "$err" "warning: failed to chown '${DATA_NESTED}' to 1000:1000" "nested_chown failure warning"

# 6b. Symlink inside DATA_DIR (including dangling symlink and symlink pointing to external root file)
# MUST NOT be dereferenced to alter external target ownership (H-07).
DATA_SYMLINK="${TMP_DIR}/data_dangling_symlink"
mkdir -p "${DATA_SYMLINK}"
ln -s "/nonexistent/external/target" "${DATA_SYMLINK}/ambra.db"
run_case dangling_symlink \
  MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 \
  PUID=1000 PGID=1000 \
  MOCK_STAT_OWNER=1000:1000 \
  MOCK_MISMATCH_PATH="${DATA_SYMLINK}/ambra.db" \
  MOCK_MISMATCH_OWNER=0:0
chown_log="$(cat "${TMP_DIR}/dangling_symlink.chown")"
assert_contains "$chown_log" "CHOWN|-RP -h 1000:1000 ${DATA_SYMLINK}" "dangling_symlink detected via -L and chowned safely"

REAL_UID="$(PATH="$ORIG_PATH" id -u)"
REAL_GID="$(PATH="$ORIG_PATH" id -g)"
REAL_CHOWN="$(PATH="$ORIG_PATH" command -v chown)"
MOCK_BIN_REAL_CHOWN="${TMP_DIR}/bin_real_chown"
mkdir -p "$MOCK_BIN_REAL_CHOWN"
ln -s "${MOCK_BIN}/id" "${MOCK_BIN_REAL_CHOWN}/id"
ln -s "${MOCK_BIN}/setpriv" "${MOCK_BIN_REAL_CHOWN}/setpriv"
ln -s "${MOCK_BIN}/stat" "${MOCK_BIN_REAL_CHOWN}/stat"
ln -s "${MOCK_BIN}/fake-ambra" "${MOCK_BIN_REAL_CHOWN}/fake-ambra"
ln -s "$REAL_CHOWN" "${MOCK_BIN_REAL_CHOWN}/chown"

DATA_REAL_SYM="${TMP_DIR}/data_real_symlink"
EXT_DIR="${TMP_DIR}/external_outside_data"
mkdir -p "$DATA_REAL_SYM" "$EXT_DIR"
# Point symlinks inside /data to root-owned /etc/hosts (file) and /etc (directory).
# If chown ever followed symlinks instead of using -RP -h, chowning root-owned /etc/hosts as an
# unprivileged user (or changing target owner as root) would either fail with EPERM or mutate /etc/hosts!
if [ -e /etc/hosts ]; then
  ln -s /etc/hosts "${DATA_REAL_SYM}/linked_hosts"
  ln -s /etc "${DATA_REAL_SYM}/linked_etc_dir"
  ORIG_HOSTS_UID="$(PATH="$ORIG_PATH" ls -ln /etc/hosts | awk '{print $3}')"
  OUT_REAL="${TMP_DIR}/real_symlink.out"
  ERR_REAL="${TMP_DIR}/real_symlink.err"
  env -i \
    PATH="${MOCK_BIN_REAL_CHOWN}:${ORIG_PATH}" \
    MOCK_OUT="$OUT_REAL" \
    MOCK_ID_U=0 MOCK_ID_G=0 MOCK_ID_GROUPS=0 \
    PUID="$REAL_UID" PGID="$REAL_GID" \
    MOCK_STAT_OWNER="${REAL_UID}:${REAL_GID}" \
    MOCK_MISMATCH_PATH="$DATA_REAL_SYM" \
    MOCK_MISMATCH_OWNER="99999:99999" \
    sh "$ENTRYPOINT" fake-ambra -data "$DATA_REAL_SYM" 2>"$ERR_REAL"
  AFTER_HOSTS_UID="$(PATH="$ORIG_PATH" ls -ln /etc/hosts | awk '{print $3}')"
  if [ "$ORIG_HOSTS_UID" != "$AFTER_HOSTS_UID" ]; then
    printf 'FAIL [real_symlink]: external symlink target /etc/hosts owner changed from %s to %s\n' "$ORIG_HOSTS_UID" "$AFTER_HOSTS_UID" >&2
    exit 1
  fi
  case "$(cat "$ERR_REAL")" in
    *"failed to chown"*)
      printf 'FAIL [real_symlink]: real chown followed symlink into root-owned target:\n%s\n' "$(cat "$ERR_REAL")" >&2
      exit 1
      ;;
  esac
fi

# 7. Non-root startup logs uid/gid and sets HOME=$DATA_DIR
run_case non_root MOCK_ID_U=1026 MOCK_ID_G=100 MOCK_ID_GROUPS="100 44"
out="$(cat "${TMP_DIR}/non_root.out")"
err="$(cat "${TMP_DIR}/non_root.err")"
assert_contains "$out" "DIRECT|HOME=${TMP_DIR}/data_non_root|ARGS=-data ${TMP_DIR}/data_non_root" "non_root exec"
assert_contains "$err" "ambra entrypoint: running as uid=1026 gid=100" "non_root log"

# 8. Invalid PUID fails fast with error
ERR_INVALID="${TMP_DIR}/invalid_puid.err"
if env -i PATH="${MOCK_BIN}:${ORIG_PATH}" MOCK_ID_U=0 MOCK_ID_G=0 PUID=notanumber \
  sh "$ENTRYPOINT" fake-ambra -data "${TMP_DIR}/data_invalid" 2>"$ERR_INVALID"; then
  printf 'FAIL [invalid_puid]: expected non-zero exit status\n' >&2
  exit 1
fi
assert_contains "$(cat "$ERR_INVALID")" "invalid PUID/UID 'notanumber'" "invalid_puid error"

# 9. docker/healthcheck.sh unit tests (L-07)
HEALTHCHECK="${SCRIPT_DIR}/healthcheck.sh"
if [ ! -x "$HEALTHCHECK" ]; then
  printf 'FAIL [healthcheck_exec]: expected %s to be executable\n' "$HEALTHCHECK" >&2
  exit 1
fi

cat > "${MOCK_BIN}/curl" <<'EOF'
#!/bin/sh
printf 'CURL|%s\n' "$*" > "${MOCK_CURL_OUT}"
if [ "${MOCK_CURL_FAIL:-0}" = "1" ]; then
  exit 22
fi
exit 0
EOF
chmod +x "${MOCK_BIN}/curl"

EMPTY_CMDLINE="${TMP_DIR}/cmdline_empty"
printf '/usr/local/bin/ambra\000-data\000/nonexistent_default_data\000' > "$EMPTY_CMDLINE"

run_hc_case() {
  hc_name="$1"
  shift
  HC_OUT="${TMP_DIR}/hc_${hc_name}.out"
  rm -f "$HC_OUT"
  env -i \
    PATH="${MOCK_BIN}:${ORIG_PATH}" \
    MOCK_CURL_OUT="$HC_OUT" \
    AMBRA_PROC_CMDLINE="$EMPTY_CMDLINE" \
    "$@" \
    sh "$HEALTHCHECK"
  cat "$HC_OUT"
}

# 9a. Default fallback -> http://127.0.0.1:8096/System/Ping
hc_out="$(run_hc_case default_port)"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:8096/System/Ping" "hc default_port"

# 9b. AMBRA_HTTP_ADDR wildcard mappings ("", 0.0.0.0, [::], ::, *)
hc_out="$(run_hc_case wildcard_colon AMBRA_HTTP_ADDR=":9090")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:9090/System/Ping" "hc wildcard :9090"

hc_out="$(run_hc_case wildcard_ipv4 AMBRA_HTTP_ADDR="0.0.0.0:9091")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:9091/System/Ping" "hc wildcard 0.0.0.0"

hc_out="$(run_hc_case wildcard_ipv6_bracket AMBRA_HTTP_ADDR="[::]:9092")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:9092/System/Ping" "hc wildcard [::]"

hc_out="$(run_hc_case wildcard_ipv6_bare AMBRA_HTTP_ADDR="::")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:8096/System/Ping" "hc wildcard ::"

hc_out="$(run_hc_case wildcard_star AMBRA_HTTP_ADDR="*:9093")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:9093/System/Ping" "hc wildcard *"

# 9c. Explicit IPv4 and bracketed IPv6 bind hosts preserved
hc_out="$(run_hc_case explicit_ipv4 AMBRA_HTTP_ADDR="192.168.10.25:8123")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://192.168.10.25:8123/System/Ping" "hc explicit IPv4"

hc_out="$(run_hc_case explicit_ipv6 AMBRA_HTTP_ADDR="[::1]:8124")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://[::1]:8124/System/Ping" "hc explicit bracketed IPv6"

# 9d. /proc/1/cmdline (-addr / --addr=...) resolution
CMDLINE_SEPARATE="${TMP_DIR}/cmdline_sep"
printf '/usr/local/bin/ambra\000-data\000/data\000-addr\0000.0.0.0:8899\000' > "$CMDLINE_SEPARATE"
hc_out="$(run_hc_case cmdline_sep AMBRA_PROC_CMDLINE="$CMDLINE_SEPARATE")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:8899/System/Ping" "hc cmdline -addr"

CMDLINE_EQ="${TMP_DIR}/cmdline_eq"
printf '/usr/local/bin/ambra\000--addr=[fd00::1]:8877\000' > "$CMDLINE_EQ"
hc_out="$(run_hc_case cmdline_eq AMBRA_PROC_CMDLINE="$CMDLINE_EQ")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://[fd00::1]:8877/System/Ping" "hc cmdline --addr="

# 9d2. CLI -addr from /proc/1/cmdline takes precedence over AMBRA_HTTP_ADDR (matching cmd/ambra/main.go)
hc_out="$(run_hc_case cmdline_overrides_env AMBRA_PROC_CMDLINE="$CMDLINE_SEPARATE" AMBRA_HTTP_ADDR=":9090")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:8899/System/Ping" "hc cmdline -addr overrides AMBRA_HTTP_ADDR"

# 9e. ${DATA_DIR}/config/ambra.json "http_addr" resolution
HC_DATA_DIR="${TMP_DIR}/hc_data"
mkdir -p "${HC_DATA_DIR}/config"
cat > "${HC_DATA_DIR}/config/ambra.json" <<'EOF'
{
  "server_name": "Ambra Test",
  "http_addr": "127.0.0.2:7096"
}
EOF
hc_out="$(run_hc_case config_json DATA_DIR="$HC_DATA_DIR")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.2:7096/System/Ping" "hc ambra.json http_addr"

# 9f. Rejects URL path/fragment injection in ambra.json and symlinked ambra.json
HC_INJ_DIR="${TMP_DIR}/hc_inj"
mkdir -p "${HC_INJ_DIR}/config"
cat > "${HC_INJ_DIR}/config/ambra.json" <<'EOF'
{
  "http_addr": "169.254.169.254/latest/meta-data#:80"
}
EOF
hc_out="$(run_hc_case config_inj DATA_DIR="$HC_INJ_DIR")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:80/System/Ping" "hc ambra.json injection sanitized"

HC_SYM_DIR="${TMP_DIR}/hc_sym"
mkdir -p "${HC_SYM_DIR}/config"
ln -s "${HC_DATA_DIR}/config/ambra.json" "${HC_SYM_DIR}/config/ambra.json"
hc_out="$(run_hc_case config_sym DATA_DIR="$HC_SYM_DIR")"
assert_contains "$hc_out" "CURL|-g -fsS --max-time 4 http://127.0.0.1:8096/System/Ping" "hc symlink ambra.json ignored"

# 9g. Propagates non-zero exit when curl fails
if env -i PATH="${MOCK_BIN}:${ORIG_PATH}" MOCK_CURL_OUT="${TMP_DIR}/hc_fail.out" MOCK_CURL_FAIL=1 AMBRA_PROC_CMDLINE="$EMPTY_CMDLINE" \
  sh "$HEALTHCHECK"; then
  printf 'FAIL [hc_curl_fail]: expected non-zero exit status when curl fails\n' >&2
  exit 1
fi

printf 'PASS: all entrypoint and healthcheck tests passed\n'
