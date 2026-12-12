#!/usr/bin/env bash
# 本地 KMS 密钥环（00 D75 / A406：前期不买阿里云 KMS，env/{api,worker,probe}.env 里 ST_KMS_PROVIDER=local）。在服务器上以 root 运行：
#
#   sudo deploy/prod/scripts/kms-keyring.sh generate --init         # 首次部署：生成 v1，并按进程分发（已有密钥环时拒绝）
#   sudo deploy/prod/scripts/kms-keyring.sh generate [--version v2] # 轮换第一步：暂存新版本（只分发私钥，current 不变），并重新分发
#   sudo deploy/prod/scripts/kms-keyring.sh promote v2              # 轮换第二步：三个进程都带着新私钥重建后，把 current 切到新版本
#   sudo deploy/prod/scripts/kms-keyring.sh layout                  # 只按进程重新分发（例如从离线备份恢复了完整密钥环之后）
#   sudo deploy/prod/scripts/kms-keyring.sh add-purpose             # 在当前版本里补生成新增的用途（00 D78 / A409：channel_secret），
#                                                                   # 不换版本、不动已有密钥，然后重新分发；没有缺的用途时什么都不做
#
# 分发或轮换后要重建业务层容器才生效（进程只在启动时读密钥环）：docker compose up -d --no-deps --force-recreate --wait api-a && sleep 15 && docker compose up -d --no-deps --force-recreate --wait api-b worker probe。
# 轮换分两步，是为了谁先重启都不会用别的进程还没有的私钥加密：第一步之后三个进程都持有新版本私钥、仍按旧版本加密；
# 第二步之后才按新版本加密。两步之间三个进程都要重建一次，第二步之后再重建一次。
#
# 恢复服务器：先从离线备份把完整密钥环放回 <根>/keyring 再 layout，**不要** generate --init（会生成一套同名 v1 的新密钥，
# 新旧两套 v1 无法同时加载，期间写入的数据会解不开）。没有 --init 时 generate 发现没有密钥环会拒绝。
#
# 目录（ST_KMS_KEYRING_ROOT，默认 /srv/speedtoken/kms，.env 里可改；根目录 root 所有、700）：
#   <根>/keyring/                完整密钥环：keyring.pub + <版本>/<用途>.key（全部 8 个用途的私钥；v1 上线时是 7 个，add-purpose 补 channel_secret）。root 所有、目录 700、文件 400；
#                                只用于分发与离线备份，不挂进任何容器
#   <根>/api/  worker/  probe/   各进程的挂载目录（docker-compose.yml 只读挂到容器的 /run/kms，ST_KMS_KEYRING_DIR=/run/kms）：
#                                keyring.pub（全部用途的公钥：都能加密）+ 本进程允许解包的用途的私钥（全部版本）。
#                                属主 10001（业务层容器用户）、目录 500、文件 400
#
# 每个用途、每个版本一对随机 X25519 密钥（不从单一主密钥派生）；格式与 `speedtoken kms-keygen` 相同（server/internal/platform/crypto/keyring.go）。
# 各进程的私钥名单（下面的 POLICY_*）与 server/cmd/speedtoken/prod.go 的 unwrapPurposes 一致，Go 测试逐字对照；
# 进程启动时发现多了不该有的私钥、缺了要用的私钥、权限过宽，一律拒绝启动。
#
# 备份：密钥环**不能**和数据放在一起——<根> 不能在 ST_BACKUP_DIR 里（本脚本、backup/pg-backup.sh、preflight 都会拒绝）；
# 完整密钥环 <根>/keyring 离线备份两份、分人保管（丢了全部密文解不开；泄露等于数据库里的敏感字段全部泄露）。
# 不在终端打印任何私钥。
set -euo pipefail
umask 077
shopt -s nullglob

HERE="$(cd "$(dirname "$0")/.." && pwd)"   # deploy/prod
ENV_FILE="${ST_COMPOSE_ENV_FILE:-$HERE/.env}"
read_env() { sed -n "s/^$1=//p" "$ENV_FILE" 2>/dev/null | tail -1; }
abs() { case "$1" in /*) echo "${1%/}" ;; *) echo "$HERE/${1#./}" ;; esac; }
ROOT="${ST_KMS_KEYRING_ROOT:-$(read_env ST_KMS_KEYRING_ROOT)}"; ROOT="$(abs "${ROOT:-/srv/speedtoken/kms}")"
BACKUP_DIR="${ST_BACKUP_DIR:-$(read_env ST_BACKUP_DIR)}";       BACKUP_DIR="$(abs "${BACKUP_DIR:-/srv/speedtoken/backup}")"
MASTER="$ROOT/keyring"
SERVER_UID=10001   # deploy/prod/Dockerfile.server 的 USER
FORMAT="speedtoken-kms-keyring/1"

# 全部用途（= crypto.KnownPurposes，顺序相同）与各进程允许解包的用途（= unwrapPurposes：api 四个；worker 去掉 content_hit；
# probe 再去掉 channel_secret）。OPTIONAL_PURPOSES = crypto.OptionalPurposes：首批 v1 之后新增、当前版本可以暂缺的用途（add-purpose 补）
PURPOSES=(upstream_key engine_user_key totp_secret id_no account_no verify_question content_hit channel_secret)
OPTIONAL_PURPOSES="channel_secret"
POLICY_API="engine_user_key totp_secret content_hit channel_secret"
POLICY_WORKER="upstream_key engine_user_key totp_secret id_no account_no verify_question channel_secret"
POLICY_PROBE="upstream_key engine_user_key totp_secret id_no account_no verify_question"
PROCS=(api worker probe)

die() { echo "kms-keyring: $*" >&2; exit 1; }
policy() { case "$1" in api) echo "$POLICY_API" ;; worker) echo "$POLICY_WORKER" ;; probe) echo "$POLICY_PROBE" ;; esac; }
canon() { if [ -d "$1" ]; then (cd "$1" && pwd -P); else echo "$1"; fi; }
inside() { case "$(canon "$1")/" in "$(canon "$2")"/*) return 0 ;; *) return 1 ;; esac; }
valid_version() { [[ "$1" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$ ]]; }

guard_location() {
  if inside "$ROOT" "$BACKUP_DIR"; then
    die "密钥环目录 $ROOT 在备份目录 $BACKUP_DIR 里：密钥会和数据库备份一起被异地同步。请把 ST_KMS_KEYRING_ROOT 改到备份目录之外"
  fi
}

# versions_in <公钥环>：按出现顺序列出版本（去重）
versions_in() { awk '!/^#/ && NF == 3 && !seen[$1]++ { print $1 }' "$1"; }
current_in() { awk '$1 == "current" { print $2 }' "$1"; }
# staged_in <公钥环>：排在 current 之后的版本（已暂存、还没 promote）
staged_in() { awk '$1 == "current" { c = $2 } !/^#/ && NF == 3 && !seen[$1]++ { v[++n] = $1 } END { f = 0; for (i = 1; i <= n; i++) { if (f) print v[i]; if (v[i] == c) f = 1 } }' "$1"; }

generate() {
  local ver="" init=0
  while [ $# -gt 0 ]; do
    case "$1" in
      --version) [ $# -ge 2 ] || die "--version 需要一个值"; ver="$2"; shift 2 ;;
      --init) init=1; shift ;;
      *) die "不认识的参数 $1（用法：generate --init [--version vN] | generate [--version vN]）" ;;
    esac
  done
  command -v openssl >/dev/null || die "需要 openssl"
  guard_location
  local pub="$MASTER/keyring.pub" cur="" existing=""
  if [ "$init" = 1 ]; then
    [ ! -e "$pub" ] || die "已有密钥环 ${pub}：--init 只用于首次部署（轮换去掉 --init）"
    if [ -d "$MASTER" ] && [ -n "$(ls -A "$MASTER" 2>/dev/null)" ]; then
      die "$MASTER 不是空目录但没有 keyring.pub：先查清来源（恢复失败的残留？），不要在上面生成"
    fi
  else
    [ -f "$pub" ] || die "没有现有密钥环 ${pub}：首次部署用 generate --init；恢复服务器请先从离线备份恢复 $MASTER 再 layout（不要新生成，否则新旧两套同名版本冲突，期间写入的数据解不开）"
  fi
  mkdir -p "$ROOT" "$MASTER"
  chmod 700 "$ROOT" "$MASTER"
  if [ -f "$pub" ]; then
    cur="$(current_in "$pub")"
    existing="$(versions_in "$pub")"
    local staged; staged="$(staged_in "$pub" | tr '\n' ' ')"
    [ -z "${staged// /}" ] || die "已有暂存、还没启用的版本 ${staged% }：先重建 api worker probe 再 promote，然后才能再生成新版本"
  fi
  if [ -z "$ver" ]; then
    if [ -z "$cur" ]; then
      ver=v1
    elif [[ "$cur" =~ ^v([0-9]+)$ ]]; then
      local n="${BASH_REMATCH[1]}"
      ver="v$((10#$n + 1))"
      while grep -qx -- "$ver" <<<"$existing"; do n="${ver#v}"; ver="v$((10#$n + 1))"; done
    else
      die "当前版本 $cur 不是 vN 形式，无法自动递增：请用 --version 指定新版本号"
    fi
  fi
  valid_version "$ver" || die "版本号 $ver 不合法（字母数字开头，只含字母数字 . _ -，最长 32）"
  if grep -qx -- "$ver" <<<"$existing" || [ -e "$MASTER/$ver" ]; then
    die "版本 $ver 已存在（或 $MASTER/$ver 是退役后没移走的目录），不覆盖：轮换请用新的版本号"
  fi

  local tmp; tmp="$(mktemp -d "$MASTER/.gen.XXXXXX")"
  trap 'rm -rf "$tmp"' EXIT
  mkdir "$tmp/$ver"
  local lines="" p priv pubk
  for p in "${PURPOSES[@]}"; do
    # 与 gen-secrets.sh 的 egress 封装密钥同一做法：PKCS#8 / SPKI 的 DER 最后 32 字节就是原始私钥 / 公钥
    openssl genpkey -algorithm X25519 -out "$tmp/k.pem" 2>/dev/null
    priv="$(openssl pkey -in "$tmp/k.pem" -outform DER | tail -c 32 | base64 | tr -d '\n')"
    pubk="$(openssl pkey -in "$tmp/k.pem" -pubout -outform DER | tail -c 32 | base64 | tr -d '\n')"
    rm -f "$tmp/k.pem"
    { [ "${#priv}" -eq 44 ] && [ "${#pubk}" -eq 44 ]; } || die "生成 X25519 密钥失败（openssl 不支持 X25519？）"
    printf '%s\n' "$priv" > "$tmp/$ver/$p.key"
    chmod 400 "$tmp/$ver/$p.key"
    lines+="$ver $p $pubk"$'\n'
  done
  priv=""
  {
    echo "# SpeedToken 本地 KMS 公钥环（00 D75 / A406）。只有公钥，不保密；私钥在 <版本>/<用途>.key，不要放进备份。"
    echo "format $FORMAT"
    # 首次：current 就是新版本；轮换：current 不变（暂存），promote 再切
    if [ -z "$cur" ]; then echo "current $ver"; else echo "current $cur"; fi
    [ ! -f "$pub" ] || awk '!/^#/ && NF == 3' "$pub"
    printf '%s' "$lines"
  } > "$tmp/keyring.pub"
  chmod 400 "$tmp/keyring.pub"
  chmod 700 "$tmp/$ver"
  sync
  mv "$tmp/$ver" "$MASTER/$ver"
  # 公钥环换不过去就把刚放进去的版本目录删掉：不留公钥环里没有的孤儿目录（layout 会把它当退役目录跳过，但下次生成同名版本会被挡）
  if ! mv -f "$tmp/keyring.pub" "$pub"; then
    chmod -R u+w "$MASTER/$ver"; rm -rf "${MASTER:?}/$ver"
    die "替换 $pub 失败，已撤销版本 $ver"
  fi
  rm -rf "$tmp"; trap - EXIT
  layout
  if [ -z "$cur" ]; then
    echo "已生成本地 KMS 密钥环版本 ${ver}（${#PURPOSES[@]} 个用途，当前版本）：$MASTER/${ver}。没有打印任何私钥。"
  else
    echo "已暂存本地 KMS 密钥环新版本 ${ver}（${#PURPOSES[@]} 个用途）：各进程已带上它的私钥，但仍按 $cur 加密。没有打印任何私钥。"
    echo "下一步：docker compose up -d --no-deps --force-recreate --wait api-a && sleep 15 && docker compose up -d --no-deps --force-recreate --wait api-b worker probe（三个都要重建），确认都起来后：sudo $0 promote $ver"
  fi
}

promote() {
  [ $# -eq 1 ] || die "用法：promote <版本>"
  local ver="$1" pub="$MASTER/keyring.pub" proc p cur
  valid_version "$ver" || die "版本号 $ver 不合法"
  [ -f "$pub" ] || die "缺少 $pub"
  guard_location
  cur="$(current_in "$pub")"
  [ "$cur" != "$ver" ] || die "$ver 已经是当前版本"
  versions_in "$pub" | grep -qx -- "$ver" || die "公钥环 $pub 里没有版本 ${ver}（先 generate 暂存）"
  for p in "${PURPOSES[@]}"; do
    if ! awk -v v="$ver" -v p="$p" '$1 == v && $2 == p { f = 1 } END { exit !f }' "$pub"; then
      # 旧脚本暂存的版本没有新增用途：promote 后用 add-purpose 补
      case " $OPTIONAL_PURPOSES " in *" $p "*) continue ;; esac
      die "公钥环里版本 $ver 缺 $p 的公钥，不能设为当前版本"
    fi
    [ -f "$MASTER/$ver/$p.key" ] || die "缺少 $MASTER/$ver/$p.key，不能设为当前版本"
  done
  # 各进程的挂载目录必须已经带着这个版本（否则 promote 后谁先重启谁就用别人没有的私钥加密）
  for proc in "${PROCS[@]}"; do
    [ -f "$ROOT/$proc/keyring.pub" ] && versions_in "$ROOT/$proc/keyring.pub" | grep -qx -- "$ver" ||
      die "$ROOT/$proc 还没有版本 ${ver}：先 layout 并重建 api worker probe，再 promote"
  done
  local tmp; tmp="$(mktemp "$MASTER/.keyring.pub.XXXXXX")"
  trap 'rm -f "$tmp"' EXIT
  awk -v v="$ver" '$1 == "current" { print "current " v; next } { print }' "$pub" > "$tmp"
  chmod 400 "$tmp"
  sync
  mv -f "$tmp" "$pub"; trap - EXIT
  layout
  echo "当前版本已从 $cur 切到 ${ver}。重建业务层容器后按 $ver 加密：docker compose up -d --no-deps --force-recreate --wait api-a && sleep 15 && docker compose up -d --no-deps --force-recreate --wait api-b worker probe（旧版本私钥保留，用于解旧数据）"
}

# add-purpose：当前版本缺 PURPOSES 里的哪个用途就补生成哪个（00 D78 / A409：线上 v1 只有 7 个用途，没有 channel_secret）。
# 只新增 <根>/keyring/<当前版本>/<用途>.key 与公钥环里的一行，已有密钥一个字节都不动、current 不变；之后 layout 重新分发。
add_purpose() {
  [ $# -eq 0 ] || die "add-purpose 不带参数"
  command -v openssl >/dev/null || die "需要 openssl"
  guard_location
  local pub="$MASTER/keyring.pub" cur staged p priv pubk lines="" added=()
  [ -f "$pub" ] || die "缺少 ${pub}：先 generate --init（或从离线备份恢复完整密钥环）"
  cur="$(current_in "$pub")"
  [ -n "$cur" ] || die "$pub 里没有 current 行"
  staged="$(staged_in "$pub" | tr '\n' ' ')"
  [ -z "${staged// /}" ] || die "有暂存、还没启用的版本 ${staged% }：先 promote 再补用途"
  [ -d "$MASTER/$cur" ] || die "缺少 $MASTER/${cur}/"
  local tmp; tmp="$(mktemp -d "$MASTER/.gen.XXXXXX")"
  trap 'rm -rf "$tmp"' EXIT
  for p in "${PURPOSES[@]}"; do
    awk -v v="$cur" -v p="$p" '$1 == v && $2 == p { f = 1 } END { exit !f }' "$pub" && continue
    [ ! -e "$MASTER/$cur/$p.key" ] || die "$MASTER/$cur/$p.key 已存在但公钥环里没有对应公钥（上次中断的残留？）：确认来源后移走再执行"
    openssl genpkey -algorithm X25519 -out "$tmp/k.pem" 2>/dev/null
    priv="$(openssl pkey -in "$tmp/k.pem" -outform DER | tail -c 32 | base64 | tr -d '\n')"
    pubk="$(openssl pkey -in "$tmp/k.pem" -pubout -outform DER | tail -c 32 | base64 | tr -d '\n')"
    rm -f "$tmp/k.pem"
    { [ "${#priv}" -eq 44 ] && [ "${#pubk}" -eq 44 ]; } || die "生成 X25519 密钥失败（openssl 不支持 X25519？）"
    printf '%s\n' "$priv" > "$tmp/$p.key"
    chmod 400 "$tmp/$p.key"
    lines+="$cur $p $pubk"$'\n'
    added+=("$p")
  done
  priv=""
  if [ "${#added[@]}" -eq 0 ]; then
    rm -rf "$tmp"; trap - EXIT
    echo "当前版本 $cur 已有全部 ${#PURPOSES[@]} 个用途，不需要补。"
    return 0
  fi
  { cat "$pub"; printf '%s' "$lines"; } > "$tmp/keyring.pub"
  chmod 400 "$tmp/keyring.pub"
  local mode; mode="$(stat -c %a "$MASTER/$cur" 2>/dev/null || stat -f %Lp "$MASTER/$cur")"
  chmod u+w "$MASTER/$cur"
  for p in "${added[@]}"; do mv "$tmp/$p.key" "$MASTER/$cur/$p.key"; done
  chmod "$mode" "$MASTER/$cur"
  sync
  if ! mv -f "$tmp/keyring.pub" "$pub"; then
    chmod u+w "$MASTER/$cur"; for p in "${added[@]}"; do rm -f "$MASTER/$cur/$p.key"; done; chmod "$mode" "$MASTER/$cur"
    die "替换 $pub 失败，已撤销"
  fi
  rm -rf "$tmp"; trap - EXIT
  echo "已在当前版本 $cur 补上用途：${added[*]}（已有密钥未改动）。没有打印任何私钥。"
  layout
  echo "下一步：docker compose up -d --no-deps --force-recreate --wait api-a && sleep 15 && docker compose up -d --no-deps --force-recreate --wait api-b worker probe；并把更新后的完整密钥环 $MASTER 重新离线备份（多了 ${added[*]} 的私钥）"
}

layout() {
  [ -f "$MASTER/keyring.pub" ] || die "缺少 $MASTER/keyring.pub：先运行 generate（或从离线备份恢复完整密钥环）"
  guard_location
  local chown_todo=() proc new old v p vdir vers
  # 只分发公钥环里列出的版本：从 keyring.pub 删掉（退役）的版本目录不复制（进程会把公钥环外的版本目录当多余而拒绝启动）
  vers="$(versions_in "$MASTER/keyring.pub")"
  [ -n "$vers" ] || die "$MASTER/keyring.pub 里没有任何版本"
  for v in $vers; do
    valid_version "$v" || die "公钥环里的版本号 $v 不合法"
    [ -d "$MASTER/$v" ] || die "公钥环列出了版本 ${v}，但没有 $MASTER/${v}/（从离线备份恢复完整密钥环）"
  done
  for vdir in "$MASTER"/*/; do
    v="$(basename "$vdir")"
    grep -qx -- "$v" <<<"$vers" ||
      echo "注意：$MASTER/$v 不在 keyring.pub 里（已退役？），不分发；确认数据都已迁走后移到离线介质并从服务器删除" >&2
  done
  for proc in "${PROCS[@]}"; do
    new="$ROOT/.$proc.new.$$"; old="$ROOT/.$proc.old.$$"
    rm -rf "$new"; mkdir -m 700 "$new"
    cp "$MASTER/keyring.pub" "$new/keyring.pub"
    for v in $vers; do
      mkdir -m 700 "$new/$v"
      for p in $(policy "$proc"); do
        [ ! -f "$MASTER/$v/$p.key" ] || cp "$MASTER/$v/$p.key" "$new/$v/$p.key"
      done
    done
    find "$new" -type f -exec chmod 400 {} +
    find "$new" -type d -exec chmod 500 {} +
    if [ "$(id -u)" = 0 ]; then
      chown -R "$SERVER_UID:$SERVER_UID" "$new"
    else
      chown_todo+=("sudo chown -R $SERVER_UID:$SERVER_UID $ROOT/$proc")
    fi
    if [ -e "$ROOT/$proc" ]; then
      mv "$ROOT/$proc" "$old"
    fi
    mv "$new" "$ROOT/$proc"
    if [ -e "$old" ]; then chmod -R u+w "$old"; rm -rf "$old"; fi
    echo "  $ROOT/${proc}：公钥环 + $(policy "$proc" | wc -w | tr -d ' ') 个用途的私钥（$(policy "$proc")）"
  done
  echo "已按进程分发。重建业务层容器后生效：docker compose up -d --no-deps --force-recreate --wait api-a && sleep 15 && docker compose up -d --no-deps --force-recreate --wait api-b worker probe"
  cat >&2 <<EOF
提醒：完整密钥环 $MASTER 要离线备份两份、分人保管（丢了全部密文解不开）；不要放进 ST_BACKUP_DIR、不要传到异地备份。
EOF
  if [ "${#chown_todo[@]}" -gt 0 ]; then
    echo "注意：当前不是 root，没能把各进程目录的属主改成容器用户 ${SERVER_UID}（容器读不到会启动失败、preflight FAIL）。请执行：" >&2
    printf '  %s\n' "${chown_todo[@]}" >&2
  fi
}

case "${1:-}" in
  generate) shift; generate "$@" ;;
  promote)  shift; promote "$@" ;;
  layout)   shift; [ $# -eq 0 ] || die "layout 不带参数"; layout ;;
  add-purpose) shift; add_purpose "$@" ;;
  *) echo "用法: $0 generate --init [--version vN] | generate [--version vN] | promote <版本> | layout | add-purpose" >&2; exit 2 ;;
esac
