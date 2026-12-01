BINARY  := rakdan-automati
CMD     := ./cmd/server
VERSION ?= v0.1.0
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build run-demo test test-race build-rpi-arm64 build-rpi-armv7 build-rpi-armv6 release-artifacts clean

build:
	go build -ldflags="$(LDFLAGS)" -o bin/$(BINARY) $(CMD)

run-demo:
	go run $(CMD) -addr :8080 -demo

test:
	go test -v ./...

test-race:
	go test -v -race ./...

# Cross-compile zero-CGo static binaries for Raspberry Pi (Pi 4/5 64-bit, Pi 2/3/4 32-bit, Pi Zero) and x86_64
build-rpi-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o bin/$(BINARY)-linux-arm64 $(CMD)

build-rpi-armv7:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -ldflags="$(LDFLAGS)" -o bin/$(BINARY)-linux-armv7 $(CMD)

build-rpi-armv6:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build -ldflags="$(LDFLAGS)" -o bin/$(BINARY)-linux-armv6 $(CMD)

release-artifacts:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64       go build -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-linux-arm64 $(CMD)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-linux-armv7 $(CMD)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=6 go build -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-linux-armv6 $(CMD)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64       go build -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-linux-amd64 $(CMD)
	cd dist && sha256sum $(BINARY)-* > checksums.txt

clean:
	rm -rf bin/ dist/
