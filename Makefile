PYTHON ?= python3
PNPM ?= pnpm
COMPOSE = docker compose --env-file deploy/.env -f deploy/docker-compose.yml

.PHONY: help setup up down check test build web-release

help:
	@echo "make setup | up | down | check | test | build | web-release SOURCE_ARCHIVE=/path/source.tar.gz"

setup:
	$(PYTHON) -I tools/init_dev.py

up:
	$(COMPOSE) up -d --build

down:
	$(COMPOSE) down

check:
	$(PYTHON) -I tools/test_init_dev.py
	$(MAKE) -C server vet tsgen-check
	cd web && $(PNPM) typecheck && $(PNPM) test

test: check
	$(MAKE) -C server test
	cd tools/devproxy && go test ./...
	cd tools/mockupstream && go test ./...

build:
	$(MAKE) -C server build
	cd web && $(PNPM) build

# 将已审核的对应源码放到静态目录。不要把整个工作目录打包对外提供。
web-release:
	@test ! -f tools/oss_export.py || { echo "请先解压公开源码包，并在解压后的项目根目录构建。"; exit 1; }
	@test -s "$(SOURCE_ARCHIVE)" || { echo "请指定 SOURCE_ARCHIVE 指向与本次构建对应的公开源码包。"; exit 1; }
	cd web && VITE_SOURCE_URL=/source.tar.gz $(PNPM) build
	cp "$(SOURCE_ARCHIVE)" web/dist/source.tar.gz
	chmod 0644 web/dist/source.tar.gz
