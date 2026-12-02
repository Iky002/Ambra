#!/bin/sh
set -eu

LC_ALL=C
export LC_ALL

PROC_CMDLINE="${AMBRA_PROC_CMDLINE:-/proc/1/cmdline}"
CMDLINE_ADDR=""
CMDLINE_DATA=""

if [ -r "$PROC_CMDLINE" ]; then
  CMDLINE_LINES="$(tr '\000' '\n' < "$PROC_CMDLINE" 2>/dev/null || true)"
  if [ -n "$CMDLINE_LINES" ]; then
    prev_flag=""
    while IFS= read -r arg || [ -n "$arg" ]; do
      if [ "$prev_flag" = "addr" ]; then
        CMDLINE_ADDR="$arg"
        prev_flag=""
        continue
      fi
      if [ "$prev_flag" = "data" ]; then
        CMDLINE_DATA="$arg"
        prev_flag=""
        continue
      fi
      case "$arg" in
        -addr|--addr)
          prev_flag="addr"
          ;;
        -addr=*)
          CMDLINE_ADDR="${arg#-addr=}"
          ;;
        --addr=*)
          CMDLINE_ADDR="${arg#--addr=}"
          ;;
        -data|--data)
          prev_flag="data"
          ;;
        -data=*)
          CMDLINE_DATA="${arg#-data=}"
          ;;
        --data=*)
          CMDLINE_DATA="${arg#--data=}"
          ;;
      esac
    done <<EOF
$CMDLINE_LINES
EOF
  fi
fi

EFFECTIVE_DATA_DIR="${DATA_DIR:-${CMDLINE_DATA:-/data}}"
CONFIG_FILE="${EFFECTIVE_DATA_DIR}/config/ambra.json"

RAW_ADDR="${AMBRA_HTTP_ADDR:-}"
if [ -z "$RAW_ADDR" ] && [ -n "$CMDLINE_ADDR" ]; then
  RAW_ADDR="$CMDLINE_ADDR"
fi
if [ -z "$RAW_ADDR" ] && [ ! -L "$CONFIG_FILE" ] && [ -f "$CONFIG_FILE" ] && [ -r "$CONFIG_FILE" ]; then
  RAW_ADDR="$(sed -n 's/.*"http_addr"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$CONFIG_FILE" 2>/dev/null | sed -n '1p' || true)"
fi
if [ -z "$RAW_ADDR" ]; then
  RAW_ADDR=":8096"
fi

raw_host=""
raw_port="8096"

case "$RAW_ADDR" in
  \[*\]:*)
    raw_host="${RAW_ADDR%%]:*}]"
    raw_port="${RAW_ADDR##*]:}"
    ;;
  \[*\])
    raw_host="$RAW_ADDR"
    raw_port="8096"
    ;;
  *:*:*)
    raw_host="$RAW_ADDR"
    raw_port="8096"
    ;;
  *:*)
    raw_host="${RAW_ADDR%:*}"
    raw_port="${RAW_ADDR##*:}"
    ;;
  ''|*[!0-9]*)
    raw_host="$RAW_ADDR"
    raw_port="8096"
    ;;
  *)
    raw_host=""
    raw_port="$RAW_ADDR"
    ;;
esac

case "$raw_port" in
  ''|*[!0-9]*|??????*)
    port=8096
    ;;
  *)
    if [ "$raw_port" -lt 1 ] || [ "$raw_port" -gt 65535 ]; then
      port=8096
    else
      port="$raw_port"
    fi
    ;;
esac

case "$raw_host" in
  ''|'0.0.0.0'|'[::]'|'[::0]'|'[0:0:0:0:0:0:0:0]'|'::'|'*')
    host="127.0.0.1"
    ;;
  \[*\])
    host="$raw_host"
    ;;
  *:*)
    host="[${raw_host}]"
    ;;
  *)
    host="$raw_host"
    ;;
esac

case "$host" in
  \[*\])
    host_inner="${host#\[}"
    host_inner="${host_inner%\]}"
    case "$host_inner" in
      ''|*[!0-9A-Fa-f:.]*)
        host="127.0.0.1"
        ;;
    esac
    ;;
  ''|*[!0-9A-Za-z._-]*)
    host="127.0.0.1"
    ;;
esac

case "$port" in
  ''|*[!0-9]*|??????*)
    port=8096
    ;;
esac

exec curl -g -fsS --max-time 4 "http://${host}:${port}/System/Ping"
