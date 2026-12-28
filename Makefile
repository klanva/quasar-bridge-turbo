VERSION ?= 0.8.2
LDFLAGS := -s -w -X github.com/skrashevich/quasar-bridge/internal/update.Version=$(VERSION)
SLIM_TAGS := noairplay,nomcp
DIST := dist
PKG ?= ./internal/bridge

.PHONY: all build build-arm64 build-armv7 build-slim-arm64 build-slim-armv7 build-amd64 build-darwin build-windows fast-ntp qb-fastpath build-all test test-device check clean

all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge ./cmd/quasar-bridge

build-arm64:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge-linux-arm64 ./cmd/quasar-bridge

build-armv7:
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge-linux-armv7 ./cmd/quasar-bridge

build-slim-arm64:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -tags "$(SLIM_TAGS)" -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge-slim-linux-arm64 ./cmd/quasar-bridge

build-slim-armv7:
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -tags "$(SLIM_TAGS)" -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge-slim-linux-armv7 ./cmd/quasar-bridge

build-amd64:
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge-linux-amd64 ./cmd/quasar-bridge

build-darwin:
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge-darwin-arm64 ./cmd/quasar-bridge

build-windows:
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(DIST)/quasar-bridge-windows-amd64.exe ./cmd/quasar-bridge

fast-ntp:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/fast-ntp-linux-arm64 ./cmd/fast-ntp
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/fast-ntp-linux-armv7 ./cmd/fast-ntp

qb-fastpath:
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/qb-fastpath-linux-arm64 ./cmd/qb-fastpath
	GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(DIST)/qb-fastpath-linux-armv7 ./cmd/qb-fastpath

build-all: build-arm64 build-armv7 build-slim-arm64 build-slim-armv7 build-amd64 build-darwin build-windows fast-ntp qb-fastpath

test:
	go test -race ./... -count=1 -timeout=60s

test-device:
	powershell -NoProfile -ExecutionPolicy Bypass -File scripts/test-on-device.ps1 -Package "$(PKG)"

check:
	python3 scripts/check-public-tree.py
	go vet ./...
	go vet -tags "$(SLIM_TAGS)" ./...

clean:
	rm -rf $(DIST)
