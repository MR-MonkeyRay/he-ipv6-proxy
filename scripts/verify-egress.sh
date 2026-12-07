#!/bin/sh
set -eu

setup_route=0
if [ "${1:-}" = "--setup" ]; then
  setup_route=1
  shift
fi

repo=$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd -P)
config=${1:-$repo/config.toml}
binary=${2:-$repo/bin/he-ipv6-proxy}
if [ $# -lt 2 ] && [ ! -f "$binary" ] && [ -x "$repo/he-ipv6-proxy" ]; then
  binary=$repo/he-ipv6-proxy
fi

if [ ! -f "$config" ] || [ ! -r "$config" ]; then
  printf '%s\n' "无法读取配置文件: $config" >&2
  exit 2
fi
if [ ! -f "$binary" ] || [ ! -x "$binary" ]; then
  printf '%s\n' "无法执行二进制: $binary；先运行 make build" >&2
  exit 1
fi

if [ "$setup_route" -eq 1 ]; then
  if [ "$(id -u)" -ne 0 ]; then
    printf '%s\n' "--setup 需要 root 权限: sudo $0 --setup [config] [binary]" >&2
    exit 1
  fi
  "$binary" env-setup -c "$config"
fi

out=$("$binary" doctor -c "$config") || {
  printf '%s\n' "$out"
  exit 3
}
printf '%s\n' "$out"

case "$out" in
  *"[skip] live dial"*)
    printf '%s\n' "注意: doctor.test_target 为空，回程出站拨号已跳过，未完成端到端网络验证。" >&2
    exit 3
    ;;
esac

printf '%s\n' "出站环境端到端检查通过。"
