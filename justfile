# Recipes use Go commands so they run on all six native targets.
core_ref := env_var_or_default("CORE_COVERGATE_REF", "v0.1.0")

build:
    go build ./...

test:
    go test ./... -count=1 -timeout=15m

format:
    gofmt -w .

lint:
    go vet ./...
    go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run

coverage:
    go run "github.com/outelier/core/cmd/covergate@{{core_ref}}" collect --out coverage

check: lint test coverage

audit:
    go mod verify
    go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...

release-check: check audit
