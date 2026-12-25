.PHONY: test test-e2e lint vet race cover check-deps check-dag bench docs-check

test:
	GOWORK=off go test -race ./...
	GOWORK=off CGO_ENABLED=0 go test -tags=purego ./...

test-e2e:
	bash ./e2e/run.sh

lint:
	GOWORK=off golangci-lint run ./...

vet:
	GOWORK=off go vet ./...

race:
	GOWORK=off go test -race ./...

cover:
	GOWORK=off go test -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...

check-deps:
	@for pkg in . ./cktype ./internal/sqllex ./internal/chtype ./internal/ast ./internal/errcodes ./expr ./schema ./query ./cksql ./ckadmin ./ckexec ./ckexec/internal/drvutil ./ckexec/stdsql; do \
		bad=$$(GOWORK=off go list -deps "$$pkg" | grep -E '^[^/]*\.' | grep -v '^github.com/ecospec/go-ckom' || true); \
		if [ -n "$$bad" ]; then printf 'External dep violation in %s:\n%s\n' "$$pkg" "$$bad" >&2; exit 1; fi; \
	done
	GOWORK=off CGO_ENABLED=0 go build ./...

check-dag:
	@for pkg in ./cktype ./internal/sqllex ./internal/chtype ./internal/ast ./internal/errcodes ./expr ./schema ./query ./cksql ./ckadmin; do \
		bad=$$(GOWORK=off go list -deps "$$pkg" | grep -E '^(net$$|net/http|crypto/tls|crypto/x509|database/sql|log/slog|github.com/ecospec/go-ckom/ckexec|github.com/ClickHouse/)' || true); \
		if [ -n "$$bad" ]; then printf 'DAG violation in %s:\n%s\n' "$$pkg" "$$bad" >&2; exit 1; fi; \
	done
	@for pkg in ./ckexec ./ckexec/internal/drvutil ./ckexec/clickhousev2 ./ckexec/chgo ./ckexec/stdsql; do \
		bad=$$(GOWORK=off go list -f '{{join .Imports "\n"}}' "$$pkg" | grep -E '^github\.com/ecospec/go-ckom/internal/(ast|chtype|sqllex)$$' || true); \
		if [ -n "$$bad" ]; then printf 'Compiler-transport firewall violation in %s:\n%s\n' "$$pkg" "$$bad" >&2; exit 1; fi; \
	done

bench:
	cd e2e/bench && GOWORK=off go test -run='^$$' -bench=. -benchmem -benchtime=500ms ./...

docs-check:
	GOWORK=off go test ./docs/...
