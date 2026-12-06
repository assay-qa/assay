BINARY := bin/assay
PKG := ./cmd/assay

.PHONY: all build build-studio studio-build studio-test test vet validate-examples release-check doctor clean

all: vet test build

build:
	@mkdir -p bin
	go build -o $(BINARY) $(PKG)

studio-build:
	cd studio && npm run build

studio-test:
	cd studio && npm run typecheck && npm test

build-studio: studio-build
	@mkdir -p bin
	go build -tags embed_studio -o $(BINARY) $(PKG)

test:
	go test -race -v ./...

vet:
	go vet ./...

validate-examples: build
	./$(BINARY) validate examples/*.assay.json

release-check: studio-build
	@mkdir -p bin/release
	CGO_ENABLED=0 GOOS=darwin  GOARCH=arm64 go build -tags embed_studio -trimpath -o bin/release/assay-darwin-arm64 $(PKG)
	CGO_ENABLED=0 GOOS=darwin  GOARCH=amd64 go build -tags embed_studio -trimpath -o bin/release/assay-darwin-amd64 $(PKG)
	CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -tags embed_studio -trimpath -o bin/release/assay-linux-amd64 $(PKG)
	CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -tags embed_studio -trimpath -o bin/release/assay-linux-arm64 $(PKG)
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -tags embed_studio -trimpath -o bin/release/assay-windows-amd64.exe $(PKG)

doctor: build
	./$(BINARY) doctor

clean:
	rm -rf bin/ coverage.out
