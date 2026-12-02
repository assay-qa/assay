BINARY := bin/assay
PKG := ./cmd/assay

.PHONY: all build build-studio studio-build studio-test test vet validate-examples doctor clean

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
	./$(BINARY) validate examples/web-checkout-promo.assay.json examples/hybrid-electron-export.assay.json

doctor: build
	./$(BINARY) doctor

clean:
	rm -rf bin/ coverage.out
