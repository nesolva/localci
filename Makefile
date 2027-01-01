VERSION ?= dev

# Pinned so a new release of a checker never fails a pull request by itself.
STATICCHECK ?= honnef.co/go/tools/cmd/staticcheck@2026.2.2
GOVULNCHECK ?= golang.org/x/vuln/cmd/govulncheck@v1.10.0

.PHONY: build test generate check ci ci-go ci-playwright ci-sample ci-pytest
build:
	go build -ldflags "-X main.version=$(VERSION)" -o bin/localci ./cmd/localci

# Empty by default. Set it to make the tests take their place in this machine's line, see CONTRIBUTING.md.
LEASE =

test:
	$(LEASE) go test ./...

generate:
	go generate ./...

check:
	go vet ./... && go test ./...

# What every pull request must pass. The workflow calls the parts as
# separate jobs; run `make ci` to get all of them.
ci: ci-go ci-playwright ci-sample ci-pytest

ci-go:
	@test -z "$$(gofmt -l .)" || { echo "gofmt: these files need formatting:"; gofmt -l .; exit 1; }
	@scripts/check-config-docs.sh
	go vet ./...
	go run $(STATICCHECK) ./...
	go test -race ./...
	go run $(GOVULNCHECK) ./...

ci-playwright:
	npm ci
	npx playwright install --with-deps chromium
	npm run build -w packages/playwright
	npm test -w packages/playwright

# localci itself driving a real browser: the tests named after the sample, the Playwright package on the example shop.
# One package at a time, since some compare durations. ci-playwright installs what they need, and without it they fail
# here instead of skipping.
SAMPLE ?= ./internal/suite ./internal/triage ./internal/memo ./internal/flow ./internal/worker ./cmd/localci
ci-sample:
	LOCALCI_TEST_SAMPLE=require go test -p 1 -count=1 -run Sample $(SAMPLE)

# The pytest plugin's own tests, in a throwaway virtualenv (needs Python 3.9 or newer). CI also runs them on the oldest
# pytest the plugin supports: `make ci-pytest PYTEST_REQ=pytest==7.0.1`.
PYTEST_REQ ?= pytest
ci-pytest:
	python3 -m venv packages/pytest/.venv
	packages/pytest/.venv/bin/pip install -q -e "packages/pytest[test]" "$(PYTEST_REQ)"
	packages/pytest/.venv/bin/python -m pytest -q packages/pytest/tests

# The TLA+ models in specs/. Nothing else runs them; set TLA_JAR (see specs/README.md).
.PHONY: model model-nightly
model:
	@scripts/model.sh

model-nightly:
	@scripts/model.sh --all
