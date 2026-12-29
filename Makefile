GO ?= go
MYGO ?= $(GO) run github.com/egoist/mygo/cmd/mygo
NPM ?= npm
UV ?= uv
PYTHON ?= python3

APP_NAME := tacet
BIN_DIR := bin
MAIN_PKG := ./cmd/tacet-desktop
CLI_PKG := ./cmd/tacet
BINDINGS_OUT := frontend/src/mygo.ts

HOST_OS := $(shell $(GO) env GOHOSTOS)
HOST_ARCH := $(shell $(GO) env GOHOSTARCH)
TARGET_OS := $(if $(GOOS),$(GOOS),$(HOST_OS))
TARGET_ARCH := $(if $(ARCH),$(ARCH),$(HOST_ARCH))
EXE_EXT := $(if $(filter windows,$(TARGET_OS)),.exe,)

# Release builds (default) pass -tags production so workspace/bundleID use
# production identity (Tacet / com.sophinova.tacet). DEV=true omits -tags
# production so development builds stay isolated in Tacet-dev /
# com.sophinova.tacet.dev (see LESSONS.md).
ifeq ($(DEV),true)
DESKTOP_BUILD_FLAGS := -buildvcs=false -gcflags=all="-l"
CLI_BUILD_FLAGS := -buildvcs=false
FRONTEND_BUILD_SCRIPT := build:dev
MYGO_PACKAGE_ENV :=
MYGO_PACKAGE_FLAGS := -debug
else
DESKTOP_BUILD_FLAGS := -tags production -trimpath -buildvcs=false -ldflags="-w -s$(if $(filter windows,$(TARGET_OS)), -H windowsgui,)"
CLI_BUILD_FLAGS := -tags production -trimpath -buildvcs=false -ldflags="-w -s"
FRONTEND_BUILD_SCRIPT := build
# mygo build merges -tags from GOFLAGS with its own production tags
# (mygo_nodownload, mygo_noinspector).
MYGO_PACKAGE_ENV := GOFLAGS="-tags=production"
MYGO_PACKAGE_FLAGS :=
endif

RACE_FLAGS := -race -gcflags=github.com/ncruces/go-sqlite3-wasm/v6=-race=false
# Go 1.26+ supports -race with CGO_ENABLED=0 on macOS (cmd/go/internal/work/init.go);
# non-darwin platforms still require CGO_ENABLED=1 for the race detector runtime.
RACE_CGO := $(if $(filter darwin,$(HOST_OS)),0,1)

.DEFAULT_GOAL := help

.PHONY: help ensure-dist dev dev-frontend run build build-cli build-all package bindings deps \
	lint test test-race test-frontend test-python check clean clean-all

help: ## 显示可用命令
	@awk 'BEGIN {FS = ":.*##[ \t]*"; printf "Usage:\n  make <target> [DEV=true] [GOOS=...] [ARCH=...]\n\nTargets:\n"} \
		/^[a-zA-Z0-9_-]+:.*##/ { printf "  %-16s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

ensure-dist:
	@if [ ! -f frontend/dist/index.html ]; then \
		mkdir -p frontend/dist && \
		echo '<!doctype html><title>Tacet</title>' > frontend/dist/index.html; \
	fi

dev: ensure-dist ## 开发模式启动桌面应用（热重载）
	CGO_ENABLED=0 GOOS=$(HOST_OS) GOARCH=$(HOST_ARCH) $(MYGO) dev

dev-frontend: ## 仅启动前端 Vite 开发预览（Mock 数据）
	cd frontend && $(NPM) run dev

run: ## 运行 bin/ 中已编译的桌面应用（不重新编译）
	./$(BIN_DIR)/$(APP_NAME)$(EXE_EXT)

build: bindings ## 编译桌面应用到 bin/（默认正式构建；传 DEV=true 为开发构建）
	cd frontend && $(NPM) run $(FRONTEND_BUILD_SCRIPT)
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=$(TARGET_OS) GOARCH=$(TARGET_ARCH) $(GO) build $(DESKTOP_BUILD_FLAGS) -o $(BIN_DIR)/$(APP_NAME)$(EXE_EXT) $(MAIN_PKG)

build-cli: ## 编译 CLI 到 bin/cli/（默认正式构建；传 DEV=true 为开发构建）
	mkdir -p $(BIN_DIR)/cli
	CGO_ENABLED=0 GOOS=$(TARGET_OS) GOARCH=$(TARGET_ARCH) $(GO) build $(CLI_BUILD_FLAGS) -o $(BIN_DIR)/cli/$(APP_NAME)$(EXE_EXT) $(CLI_PKG)

build-all: build build-cli ## 同时编译桌面应用与 CLI

package: ensure-dist ## 构建并打包桌面应用（macOS .app/.dmg / Windows 安装程序）
	CGO_ENABLED=0 GOOS=$(HOST_OS) GOARCH=$(HOST_ARCH) $(MYGO_PACKAGE_ENV) $(MYGO) build -platform $(TARGET_OS)/$(TARGET_ARCH) $(MYGO_PACKAGE_FLAGS)

bindings: ensure-dist ## 生成桌面服务的 TypeScript 绑定
	CGO_ENABLED=0 GOOS=$(HOST_OS) GOARCH=$(HOST_ARCH) MYGO_GENERATE=$(BINDINGS_OUT) $(GO) run $(MAIN_PKG)

deps: ## 安装/同步 Python 插件环境与前端依赖
	cd python && $(UV) sync --locked --all-packages
	cd frontend && $(NPM) ci

lint: bindings ## 运行 gofmt、零 CGO 检查、go vet、bindings 与前端类型检查
	@bad=$$(gofmt -l $$(git ls-files '*.go')); \
	if [ -n "$$bad" ]; then echo "not gofmt'd:"; echo "$$bad"; exit 1; fi
	@cgo_deps=$$(CGO_ENABLED=0 $(GO) list -deps -f '{{if .CgoFiles}}{{.ImportPath}}: {{.CgoFiles}}{{end}}' $(CLI_PKG) $(MAIN_PKG) ./internal/...); \
	if [ -n "$$cgo_deps" ]; then echo "unexpected cgo dependencies:"; echo "$$cgo_deps"; exit 1; fi
	CGO_ENABLED=0 $(GO) vet ./...
	cd frontend && $(NPM) run typecheck

test: ensure-dist ## 运行 Go 测试（含模块依赖架构检查与插件环境校验）
	cd python && $(UV) sync --locked --all-packages
	CGO_ENABLED=0 TACET_REQUIRE_PLUGINS=1 $(GO) test -count=1 -timeout 30m ./...

test-race: ensure-dist ## 带 -race 运行 Go 全量测试
	cd python && $(UV) sync --locked --all-packages
	CGO_ENABLED=$(RACE_CGO) TACET_REQUIRE_PLUGINS=1 $(GO) test $(RACE_FLAGS) -count=1 -timeout 30m ./...

test-frontend: bindings ## 运行前端 Vitest 单元测试
	cd frontend && $(NPM) test

test-python: ## 运行 Python SDK 与内建插件测试
	cd python && $(UV) run --locked --all-packages python -m unittest discover -s tests

check: ## 运行与 CI 一致的全量检查（追踪、lint、前端、Go、Python）
	$(PYTHON) tools/backend_trace.py --check
	$(MAKE) lint
	$(MAKE) test-frontend
ifeq ($(HOST_OS),darwin)
	$(MAKE) test-race
else
	$(MAKE) test
endif
	$(MAKE) test-python

clean: ## 清理构建产物与生成文件（保留依赖环境）
	rm -rf $(BIN_DIR) .task .mygo frontend/dist frontend/bindings $(BINDINGS_OUT) frontend/artifacts
	rm -f cmd/tacet-desktop/*.syso \
		build/icons/macos.png build/icons/macos-dev.png \
		build/icons/windows.png build/icons/windows-dev.png \
		build/darwin/icons.icns build/darwin/icons.dev.icns build/darwin/Assets.car \
		build/windows/icon.ico build/windows/icon.dev.ico

clean-all: clean ## 清理构建产物及本地依赖环境（node_modules 与 python/.venv）
	rm -rf frontend/node_modules python/.venv
