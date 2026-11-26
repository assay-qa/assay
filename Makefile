BINARY := bin/assay
PKG := ./cmd/assay

.PHONY: all build test vet validate-examples doctor clean

all: vet test build

build:
	@mkdir -p bin
	go build -o $(BINARY) $(PKG)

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
