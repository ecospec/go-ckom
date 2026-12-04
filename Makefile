.PHONY: test race cover vet check-zerodep e2e e2e-proxy bench docs-check

test vet:
	@packages=$$(go list ./...) || exit $$?; \
	if [ -n "$$packages" ]; then \
		go $@ ./...; \
	else \
		printf 'Skipping go %s because the scaffold has no Go packages.\n' '$@'; \
	fi

race:
	go test -race ./...

cover:
	go test -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...

check-zerodep:
	@awk '/^[[:blank:]]*require([[:space:](]|$$)/ { print "go.mod contains a require directive"; exit 1 }' go.mod
	@modules=$$(GOWORK=off go list -m all && printf '.') || exit $$?; \
	expected=$$(printf 'github.com/MunMunMiao/go-ckom\n.'); \
	if [ "$$modules" != "$$expected" ]; then \
		printf '%s\n' 'Expected exactly one module line for github.com/MunMunMiao/go-ckom' >&2; \
		exit 1; \
	fi
	GOWORK=off CGO_ENABLED=0 go build ./...

e2e:
	bash ./e2e/run.sh

e2e-proxy:
	bash ./e2e/run-proxy.sh

bench:
	bash ./e2e/bench/run.sh

docs-check:
	go run ./cmd/docgen --check && go run ./cmd/docgen --check-i18n && go test ./docs/...
