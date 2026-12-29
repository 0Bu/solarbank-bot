BINARY := solarbank-bot
VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)

.PHONY: all build test test-race vet fmt fmt-check lint helm-lint release-test check clean

all: check build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o bin/$(BINARY) ./cmd/solarbank-bot

test:
	go test -count=1 ./...

test-race:
	go test -race -count=1 ./...

vet:
	go vet ./...

fmt:
	gofmt -s -w .

fmt-check:
	@unformatted=$$(gofmt -s -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

lint:
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint config verify && golangci-lint run ./...; \
	else \
		echo "golangci-lint not installed; running go vet fallback"; \
		go vet ./...; \
	fi

helm-lint:
	helm lint --strict chart \
		--set solix.existingSecret=solarbank-bot \
		--set mqtt.host=mosquitto.default.svc.cluster.local
	helm template solarbank-bot chart \
		--set solix.existingSecret=solarbank-bot \
		--set mqtt.host=mosquitto.default.svc.cluster.local >/dev/null
	helm template solarbank-bot chart \
		--set solix.existingSecret=solarbank-bot \
		--set mqtt.host=mosquitto.default.svc.cluster.local \
		--set homeAssistant.entityIdMode=prefixed \
		--set replicaCount=0 >/dev/null
	helm template solarbank-bot chart \
		--set solix.email=bot@example.com \
		--set solix.password=dummy-test-pass \
		--set mqtt.host=mosquitto.default.svc.cluster.local >/dev/null
	helm template solarbank-bot chart \
		--set solix.existingSecret=solarbank-bot \
		--set mqtt.host=mosquitto.default.svc.cluster.local \
		--set logging.syslog.enabled=true \
		--set logging.syslog.address=victoria-logs-vector.default.svc.cluster.local:514 \
		--set logging.syslog.protocol=tcp \
		--set logging.syslog.hostname=solarbank-bot >/dev/null
	@! helm template solarbank-bot chart --set mqtt.host=mosquitto.default.svc.cluster.local >/dev/null 2>&1 || (echo "ERROR: missing credentials must fail" && exit 1)
	@! helm template solarbank-bot chart --set solix.existingSecret=solarbank-bot --set solix.email=bot@example.com --set solix.password=dummy --set mqtt.host=mosquitto.default.svc.cluster.local >/dev/null 2>&1 || (echo "ERROR: conflicting credentials must fail" && exit 1)
	@! helm template solarbank-bot chart --set solix.existingSecret=solarbank-bot --set solix.email=bot@example.com --set mqtt.host=mosquitto.default.svc.cluster.local >/dev/null 2>&1 || (echo "ERROR: partial inline + existingSecret must fail" && exit 1)
	@! helm template solarbank-bot chart --set solix.existingSecret=solarbank-bot >/dev/null 2>&1 || (echo "ERROR: missing mqtt.host must fail" && exit 1)
	@! helm template solarbank-bot chart --set solix.existingSecret=solarbank-bot --set mqtt.host=mosquitto.default.svc.cluster.local --set replicaCount=2 >/dev/null 2>&1 || (echo "ERROR: replicaCount=2 must fail" && exit 1)
	@! helm template solarbank-bot chart --set solix.existingSecret=solarbank-bot --set mqtt.host=mosquitto.default.svc.cluster.local --set logging.syslog.enabled=true >/dev/null 2>&1 || (echo "ERROR: syslog enabled without address must fail" && exit 1)
	@! helm template solarbank-bot chart --set solix.existingSecret=solarbank-bot --set mqtt.host=mosquitto.default.svc.cluster.local --set logging.syslog.enabled=true --set 'logging.syslog.address=   ' >/dev/null 2>&1 || (echo "ERROR: syslog enabled with whitespace address must fail" && exit 1)

release-test:
	/usr/bin/python3 scripts/test-release-scripts.py

check: fmt-check lint test-race helm-lint release-test

clean:
	rm -rf bin dist coverage.txt
