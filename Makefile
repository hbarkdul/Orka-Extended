VERSION ?= 0.3.0
test:
	go test ./...
dist:
	for t in darwin/arm64 darwin/amd64; do GOOS=$${t%/*} GOARCH=$${t#*/} go build -ldflags "-s -w -X main.version=$(VERSION)" -o dist/orkaee-$${t%/*}-$${t#*/} . ; done
