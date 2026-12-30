GOHOSTOS:=$(shell go env GOHOSTOS)
GOPATH:=$(shell go env GOPATH)
VERSION?=$(shell git describe --tags --always 2>/dev/null || echo dev)
COVERAGE_MIN?=100

.PHONY: init
# 初始化环境
init:
	go install github.com/google/wire/cmd/wire@latest
	go install github.com/bufbuild/buf/cmd/buf@latest
	go install go.uber.org/mock/mockgen@latest

.PHONY: config
# 生成 internal proto
config:
	buf generate --template buf.gen.config.yaml

.PHONY: api
# 生成 api proto 与 OpenAPI 文档
api:
	buf generate --template buf.gen.yaml
	@tmp=$$(mktemp); trap 'rm -f "$$tmp"' EXIT; \
		buf build --as-file-descriptor-set -o "$$tmp" api && \
		go run ./cmd/openapi-envelope -input openapi.yaml -descriptor "$$tmp"
	mkdir -p internal/server/docs
	cp openapi.yaml internal/server/docs/openapi.yaml

.PHONY: build
# 构建
build:
	mkdir -p bin/ && go build -ldflags "-X main.Version=$(VERSION)" -o ./bin/ ./...

.PHONY: build-server
# 仅构建服务端二进制
build-server:
	mkdir -p bin/ && go build -ldflags "-X main.Version=$(VERSION)" -o ./bin/server ./cmd/kratos-wsx-layout

.PHONY: generate
# 生成 Wire、mock 与整理依赖
generate:
	go run -mod=mod github.com/google/wire/cmd/wire ./cmd/kratos-wsx-layout
	go generate ./...
	go mod tidy

.PHONY: all
# 生成全部
all:
	make api
	make config
	make generate

.PHONY: mocks
# 生成 mock
mocks:
	go generate ./internal/biz/...


.PHONY: lint
# 静态检查与 proto lint
lint:
	buf lint
	go vet ./...

.PHONY: lint-openapi
# 校验 OpenAPI 契约
lint-openapi:
	go test ./internal/server -run TestOpenAPISpec -count=1

.PHONY: check-configmap
# 校验 K8s ConfigMap 与 configs/ 生产配置一致（离线，需要 python3 + PyYAML）
check-configmap:
	python3 scripts/check-configmap

.PHONY: check-k8s
# 校验 K8s 清单结构（PDB、反亲和/拓扑分散、安全上下文等，离线）
check-k8s:
	python3 scripts/check-k8s

.PHONY: lint-deploy
# 校验部署清单与 ConfigMap 一致性，并在工具可用时渲染 Kustomize
lint-deploy: check-configmap check-k8s
	@if command -v kustomize >/dev/null 2>&1; then \
		kustomize build deploy/k8s >/dev/null && echo "kustomize build: OK"; \
	elif command -v kubectl >/dev/null 2>&1; then \
		kubectl kustomize deploy/k8s >/dev/null && echo "kubectl kustomize: OK"; \
	else \
		echo "kustomize/kubectl not found; structural checks only"; \
	fi

.PHONY: check-single-config
# 校验单文件 -conf 配置的关键安全分区（用法：make check-single-config FILE=path）
check-single-config:
	@test -n "$(FILE)" || (echo "usage: make check-single-config FILE=path/to/config.yaml" && exit 2)
	python3 scripts/check-single-config $(FILE)

.PHONY: test
# 运行单元测试（含竞态检测与覆盖率门禁）
test:
	go test -race -coverprofile=coverage.out -covermode=atomic ./...
	@grep -v -E '^kratos-wsx-layout/(api/|cmd/|example/|internal/data/ent/|.*mocks/)|\.pb\.go:' coverage.out > coverage.filtered.out || true
	@coverage=$$(go tool cover -func=coverage.filtered.out | awk '/total:/ {gsub("%","",$$3); print $$3}'); \
	echo "Total coverage (excluding generated code): $$coverage%"; \
	awk "BEGIN {exit !($$coverage >= $(COVERAGE_MIN))}" || (echo "coverage below $(COVERAGE_MIN)%" && exit 1)

.PHONY: test-integration
# 运行集成测试
test-integration:
	go test -race -tags=integration ./test/integration/...

.PHONY: test-containers
# 使用 testcontainers 运行 PostgreSQL/Redis 集成测试（需要 Docker）
test-containers:
	go test -v -race -tags='integration containers' ./test/integration/...

# 显示帮助
help:
	@echo ''
	@echo 'Usage:'
	@echo ' make [target]'
	@echo ''
	@echo 'Targets:'
	@awk '/^[a-zA-Z\-\_0-9]+:/ { \
	helpMessage = match(lastLine, /^# (.*)/); \
		if (helpMessage) { \
			helpCommand = substr($$1, 0, index($$1, ":")); \
			helpMessage = substr(lastLine, RSTART + 2, RLENGTH); \
			printf "\033[36m%-22s\033[0m %s\n", helpCommand,helpMessage; \
		} \
	} \
	{ lastLine = $$0 }' $(MAKEFILE_LIST)

.DEFAULT_GOAL := help
