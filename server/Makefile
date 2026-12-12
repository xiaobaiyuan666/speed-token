# SpeedToken 业务层。所有目标在 server/ 目录下执行；开发环境自动读取 server/.env。
BIN := bin/speedtoken
GO  ?= go

.PHONY: build test test-integration vet fmt migrate seed run-api run-worker run-probe tsgen tsgen-check baseline schemadoc

build:
	$(GO) build -o $(BIN) ./cmd/speedtoken

vet:
	$(GO) vet ./...

fmt:
	gofmt -w cmd internal migrations

# 单元测试（platform 里依赖 Redis / Postgres 的用例连本机 16379 / 15432，连不上自动跳过）
test:
	$(GO) test ./...

# 集成测试：连本机 LiteLLM（14000）与假上游实跑
test-integration:
	$(GO) test -tags integration -run '^TestIntegration' -p 1 -count=1 -v \
		./internal/engine ./internal/account ./internal/admin ./internal/asset \
		./internal/billing ./internal/gateway ./internal/verification

migrate: build
	./$(BIN) migrate

# 重新生成迁移基线（只在 migrations/archive/ 变了时需要；要 docker，colima 用户先 export DOCKER_CONTEXT=colima）
baseline:
	scripts/gen-baseline.sh

# 重新生成 docs/表结构.md（新增迁移后跑）
schemadoc:
	mkdir -p ../docs
	$(GO) run ./cmd/schemadoc

seed: build
	./$(BIN) seed

run-api: build
	./$(BIN) api

run-worker: build
	ST_HEALTH_ADDR=$${ST_HEALTH_ADDR-127.0.0.1:18091} ./$(BIN) worker

run-probe: build
	ST_HEALTH_ADDR=$${ST_HEALTH_ADDR-127.0.0.1:18092} ./$(BIN) probe

# 按后端响应 DTO 生成 web/src/api/generated/*.ts（见 cmd/tsgen/main.go）。改了 DTO 后执行并提交生成文件
tsgen:
	$(GO) run ./cmd/tsgen

# 只比对不写（CI 用；go test ./cmd/tsgen 做同样的比对）
tsgen-check:
	$(GO) run ./cmd/tsgen -check
