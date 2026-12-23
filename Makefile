.PHONY: test test\:unit test-unit test\:e2e test-e2e lint race cover vet check-zerodep check-dag e2e e2e-proxy bench docs-check

test: test\:unit

test\:unit test-unit:
	GOWORK=off go test -race ./...
	GOWORK=off CGO_ENABLED=0 go test -tags=purego ./...

test\:e2e test-e2e e2e:
	bash ./e2e/run.sh

lint:
	GOWORK=off golangci-lint run ./...

vet:
	@packages=$$(go list ./...) || exit $$?; \
	if [ -n "$$packages" ]; then \
		go vet ./...; \
	else \
		printf 'Skipping go vet because the scaffold has no Go packages.\n'; \
	fi

race:
	go test -race ./...

cover:
	go test -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...

check-zerodep:
	@awk '/^[[:blank:]]*require([[:space:](]|$$)/ { print "go.mod contains a require directive"; exit 1 }' go.mod
	@modules=$$(GOWORK=off go list -m all && printf '.') || exit $$?; \
	expected=$$(printf 'github.com/ecospec/go-ckom\n.'); \
	if [ "$$modules" != "$$expected" ]; then \
		printf '%s\n' 'Expected exactly one module line for github.com/ecospec/go-ckom' >&2; \
		exit 1; \
	fi
	GOWORK=off CGO_ENABLED=0 go build ./...

check-dag:
	@for pkg in ./cktype ./internal/bufpool ./internal/sqllex ./internal/ast ./internal/ir ./expr ./schema ./query ./cksql ./ckadmin; do \
		if [ -d "$$pkg" ]; then \
			bad=$$(GOWORK=off go list -deps "$$pkg" | grep -E '^(net$$|net/http|crypto/tls|crypto/x509|database/sql|log/slog|github.com/ecospec/go-ckom/ckexec|github.com/ecospec/go-ckom/internal/pool)' || true); \
			if [ -n "$$bad" ]; then \
				printf 'DAG violation in %s:\n%s\n' "$$pkg" "$$bad" >&2; \
				exit 1; \
			fi; \
		fi; \
	done
	@printf 'DAG isolation verified.\n'

e2e-proxy:
	bash ./e2e/run-proxy.sh

bench:
	bash ./e2e/bench/run.sh

docs-check:
	go run ./cmd/docgen --check && go run ./cmd/docgen --check-i18n && go test ./docs/...
