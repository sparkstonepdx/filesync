BINARY  := filesync
LDFLAGS := -s -w

.PHONY: build test test-v vet fmt check clean install

build: ## Build a small stripped binary in the repo root
	go build -ldflags="$(LDFLAGS)" -o $(BINARY) .

test: ## Run the test suite
	go test ./...

test-v: ## Run the test suite with per-test output
	go test -v ./...

vet: ## Static checks
	go vet ./...

fmt: ## Format the source
	go fmt ./...

check: vet test ## Vet then test (run before committing)

install: ## Build and install to $(GOBIN) (or $(HOME)/go/bin)
	go install -ldflags="$(LDFLAGS)" .

clean: ## Remove the built binary
	rm -f $(BINARY)
