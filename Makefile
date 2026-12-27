# nethttpomithttp2 and -l (no inlining) only shrink the binary, and with it the memory footprint.
BUILD = CGO_ENABLED=0 go build -trimpath -tags nethttpomithttp2 -gcflags=all=-l -ldflags "-s -w"

chat: $(wildcard *.go web/*) go.mod
	$(BUILD) -o $@ .

# Binaries for other machines, in dist/
SRC = $(wildcard *.go web/*) go.mod
dist: dist/chat-linux-amd64 dist/chat-linux-arm64 dist/chat-android-arm64 dist/chat-darwin-arm64 dist/chat-windows-amd64.exe
dist/chat-%: $(SRC)
	GOOS=$(word 1,$(subst -, ,$*)) GOARCH=$(basename $(word 2,$(subst -, ,$*))) $(BUILD) -o $@ .

test:
	go vet . && go test -race .

bench:
	go test -run xxx -bench . -cpu 1 .

.PHONY: dist test bench
