# FreeCode2API 常用命令。
# Windows 上 `go test -race` 需要 `ld.exe`；没有就只跑普通 go test。

BIN     := bin
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test race vet fmt live clean

all: build

## build: 构建网关
build:
	@mkdir -p $(BIN)
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/freecode2api .

## test: 跑测试
test:
	go test -count=1 ./...

## race: 竞态检测（需要可用的 C 工具链）
race:
	go test -race -count=1 ./...

## vet: 静态检查
vet:
	go vet ./...

## fmt: 格式化
fmt:
	gofmt -l -w .

## live: 真实上游冒烟（需 FREECODE_LIVE_CRED=<凭据文件路径>）
live:
	go test ./internal/freecode/ -run TestLiveUpstream -v

## clean: 清理构建产物
clean:
	rm -rf $(BIN)
