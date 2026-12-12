#!/usr/bin/env bash
# 重新生成迁移基线 server/migrations/baseline/{baseline.sql,manifest.json}（评审 R14）。
#
#   cd server && DOCKER_CONTEXT=colima scripts/gen-baseline.sh
#
# PG_IMAGE=... 可临时换镜像（只用于调试，提交的基线必须用默认镜像生成）。
# 起一个与生产同版本（取 deploy/docker-compose.yml 里业务库的 postgres 镜像）的临时容器，
# 在空库里依次执行 migrations/archive/ 全部文件，pg_dump 后处理成基线，最后删容器。
# 只有 archive/ 变了才需要重新生成（正常情况下 archive/ 不再变；新迁移放 migrations/ 根目录）。
# 生成后跑 go test ./internal/platform/migrate/ 做等价比对，并用 go run ./cmd/schemadoc 刷新 docs/表结构.md。
set -euo pipefail
cd "$(dirname "$0")/.."

IMAGE="${PG_IMAGE:-$(grep -m1 -E '^\s*image: postgres:' ../deploy/docker-compose.yml | awk '{print $2}')}"
[ -n "$IMAGE" ] || { echo "在 deploy/docker-compose.yml 里没找到 postgres 镜像" >&2; exit 1; }
NAME="st-baseline-gen-$$"
PW="gen-$(date +%s)"

cleanup() { docker rm -f "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

echo "镜像：$IMAGE"
docker run -d --name "$NAME" -e POSTGRES_PASSWORD="$PW" -e POSTGRES_DB=st -e TZ=UTC \
  -p 127.0.0.1::5432 "$IMAGE" >/dev/null
for _ in $(seq 1 60); do
  if docker exec "$NAME" pg_isready -U postgres -d st -h 127.0.0.1 >/dev/null 2>&1; then break; fi
  sleep 1
done
docker exec "$NAME" pg_isready -U postgres -d st -h 127.0.0.1 >/dev/null
PORT="$(docker port "$NAME" 5432/tcp | head -1 | awk -F: '{print $NF}')"
VER="$(docker exec "$NAME" postgres --version | awk '{print $NF}')"

go run ./cmd/genbaseline \
  -db "postgres://postgres:${PW}@127.0.0.1:${PORT}/st?sslmode=disable" \
  -pgdump "docker exec $NAME pg_dump -U postgres -d st" \
  -postgres "$VER" \
  -out migrations/baseline
