# If the current git commit has been tagged, use <tag> as the version. (e.g. v1.4.5)
# Otherwise the version is <tag>+git<short commit hash> (e.g. 1.4.5+f031d2)
OFFICIAL_VERSION := $(shell if VER=`git describe --exact-match --tags 2>/dev/null`; then echo $$VER; else echo ""; fi)
ifneq ($(OFFICIAL_VERSION),)
	VERSION := $(OFFICIAL_VERSION)
else ifneq ($(shell git tag --list),)
	VERSION := $(shell git describe --tags | cut -d - -f -1)+git$(shell git rev-parse --short HEAD)
else ifeq ($(VERSION),)
	VERSION := $(error No tags found in git repository)
# else VERSION was passed as a command-line argument to make
endif


# When building Receptor, tags can be used to remove undesired
# features.  This is primarily used for deploying Receptor in a
# security sensitive role, where it is desired to have no possibility
# of a service being accidentally enabled.  Features are controlled
# using the TAGS environment variable, which is a comma delimeted
# list of zero or more of the following:
#
# no_controlsvc:  Disable the control service
#
# no_backends:    Disable all backends (except external via the API)
# no_tcp_backend: Disable the TCP backend
# no_udp_backend: Disable the UDP backend
# no_websocket_backend: Disable the websocket backent
#
# no_services:    Disable all services
# no_proxies:     Disable the TCP, UDP and Unix proxy services
# no_ip_router:   Disable the IP router service
#
# no_tls_config:  Disable the ability to configure TLS server/client configs
#
# no_workceptor:  Disable the unit-of-work subsystem (be network only)
#
# no_cert_auth:   Disable commands related to CA and certificate generation

TAGS ?=
ifeq ($(TAGS),)
	TAGPARAM=
else
	TAGPARAM=--tags $(TAGS)
endif

DEBUG ?=
ifeq ($(DEBUG),1)
	DEBUGFLAGS=-gcflags=all="-N -l"
else
	DEBUGFLAGS=
endif

GO ?= go

receptor: $(shell find pkg -type f -name '*.go') ./cmd/receptor-cl/receptor.go
	CGO_ENABLED=0 GOFLAGS="-buildvcs=false" $(GO) build \
		-o receptor \
		$(DEBUGFLAGS) \
		-ldflags "-X 'github.com/ansible/receptor/internal/version.Version=$(VERSION)'" \
		$(TAGPARAM) \
		./cmd/receptor-cl

clean:
	@rm -fv .container-flag*
	@rm -fv .VERSION
	@rm -fv receptorctl/.VERSION
	@rm -fv receptor-python-worker/.VERSION
	@rm -rfv dist/
	@rm -fv $(KUBECTL_BINARY)
	@rm -fv packaging/container/receptor
	@rm -rfv packaging/container/RPMS/
	@rm -fv packaging/container/*.whl
	@rm -fv receptor receptor.exe receptor.app net
	@rm -fv receptorctl/dist/*
	@rm -fv receptor-python-worker/dist/*
	@rm -rfv receptorctl-test-venv/

ARCH ?= amd64
OS=linux

KUBECTL_BINARY=./kubectl
STABLE_KUBECTL_VERSION=$(shell curl --silent https://storage.googleapis.com/kubernetes-release/release/stable.txt)
kubectl:
	if [ "$(wildcard $(KUBECTL_BINARY))" != "" ]; \
	then \
		FOUND_KUBECTL_VERSION=$$(./kubectl version --client=true | head --lines=1 | cut --delimiter=' ' --field=3); \
	else \
		FOUND_KUBECTL_VERSION=; \
	fi
	if [ "${FOUND_KUBECTL_VERSION}" != "$(STABLE_KUBECTL_VERSION)" ]; \
	then \
		curl \
			--location \
			--output $(KUBECTL_BINARY) \
			https://storage.googleapis.com/kubernetes-release/release/$(STABLE_KUBECTL_VERSION)/bin/$(OS)/$(ARCH)/kubectl; \
		chmod 0700 $(KUBECTL_BINARY); \
	fi

include kube.mk

GOLANGCI_LINT_VERSION ?= v2.12.2
GOLANGCI_LINT_BINARY := $(shell go env GOPATH)/bin/golangci-lint

lint:
	@if [ ! -x "$(GOLANGCI_LINT_BINARY)" ] || \
		! "$(GOLANGCI_LINT_BINARY)" version 2>/dev/null | grep -qF "$(GOLANGCI_LINT_VERSION:v%=%)"; then \
		echo "Installing golangci-lint $(GOLANGCI_LINT_VERSION)..."; \
		tmp=$$(mktemp); \
		curl -sSfL -o "$$tmp" https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh; \
		rc=$$?; \
		if [ $$rc -eq 0 ]; then sh "$$tmp" -b "$(shell go env GOPATH)/bin" "$(GOLANGCI_LINT_VERSION)"; rc=$$?; fi; \
		rm -f "$$tmp"; \
		exit $$rc; \
	fi
	@$(GOLANGCI_LINT_BINARY) run ./...

receptorctl-lint: receptor
	@cd receptorctl && nox -s lint

format:
	@find cmd/ pkg/ -type f -name '*.go' -exec $(GO) fmt {} \;

fmt: format

generate:
	${GO} generate  ./...

generate-clean:
	@echo "Removing existing mocks"
	@find . -type d -name 'mock*' -prune -exec rm -rf {} +

build-all:
	@echo "Running Go builds..." && \
	GOOS=windows $(GO) build \
		-o receptor.exe \
		./cmd/receptor-cl && \
	GOOS=darwin $(GO) build \
		-o receptor.app \
		./cmd/receptor-cl && \
	$(GO) build \
		example/*.go && \
	$(GO) build \
		-o receptor \
		-ldflags "-X 'github.com/ansible/receptor/internal/version.Version=$(VERSION)'" \
		./cmd/receptor-cl

BINNAME='receptor'
CHECKSUM_PROGRAM='sha256sum'
GOARCH=$(ARCH)
GOOS=$(OS)
DIST := receptor_$(shell echo '$(VERSION)' | sed 's/^v//')_$(GOOS)_$(GOARCH)
build-package:
	@echo "Building and packaging binary for $(GOOS)/$(GOARCH) as dist/$(DIST).tar.gz" && \
	mkdir -p dist/$(DIST) && \
	GOOS=$(GOOS) GOARCH=$(GOARCH) CGO_ENABLED=0 $(GO) build \
		-o dist/$(DIST)/$(BINNAME) \
		$(DEBUGFLAGS) \
		-ldflags "-X 'github.com/ansible/receptor/internal/version.Version=$(VERSION)'" \
		$(TAGPARAM) \
		./cmd/receptor-cl && \
	tar -C dist/$(DIST) -zcf dist/$(DIST).tar.gz $(BINNAME) && \
	cd dist/ && \
	$(CHECKSUM_PROGRAM) $(DIST).tar.gz >> checksums.txt

RUNTEST ?=
ifeq ($(RUNTEST),)
TESTCMD =
else
TESTCMD = -run $(RUNTEST)
endif

BLOCKLIST='/tests/|mock_|example'
COVERAGE_FILE='coverage.txt'

coverage: build-all
	PATH="${PWD}:${PATH}" \
		$(GO) test $$($(GO) list ./... | grep -vE $(BLOCKLIST)) \
		$(TESTCMD) \
		-count=1 \
		-cover \
		-covermode=atomic \
		-coverprofile=$(COVERAGE_FILE) \
		-race \
		-timeout 5m

test: receptor kube-setup
	@SKIP="$$SKIP_KUBE"; \
	if [ "$$SKIP" != "1" ] \
		&& ! KUBECONFIG="$(KUBECONFIG_TEST_FILE)" kubectl config current-context 2>/dev/null | grep -q '^kind-$(KIND_CLUSTER)$$'; then \
		echo "warning: kind cluster $(KIND_CLUSTER) not available - skipping Kubernetes tests"; \
		SKIP=1; \
	fi; \
	PATH="${PWD}:${PATH}" \
	SKIP_KUBE="$$SKIP" \
	KUBECONFIG="$(KUBECONFIG_TEST_FILE)" \
	$(GO) test $$($(GO) list ./...) \
		$(TESTCMD) \
		-count=1 \
		-race \
		-timeout 5m

receptorctl-test: receptor
	@cd receptorctl && nox -s tests

testloop: receptor
	@i=1; while echo "------ $$i" && \
	  make test; do \
	  i=$$((i+1)); done

kubetest: kubectl
	./kubectl get nodes

version:
	@echo $(VERSION) > .VERSION
	@echo ".VERSION created for $(VERSION)"

RECEPTORCTL_WHEEL = receptorctl/dist/receptorctl-$(VERSION:v%=%)-py3-none-any.whl
$(RECEPTORCTL_WHEEL): $(shell find receptorctl/receptorctl -type f -name '*.py')
	@cd receptorctl && SETUPTOOLS_SCM_PRETEND_VERSION_FOR_RECEPTORCTL=$(VERSION) python3 -m build --wheel

receptorctl_wheel: $(RECEPTORCTL_WHEEL)

RECEPTORCTL_SDIST = receptorctl/dist/receptorctl-$(VERSION:v%=%).tar.gz
$(RECEPTORCTL_SDIST): $(shell find receptorctl/receptorctl -type f -name '*.py')
	@cd receptorctl && SETUPTOOLS_SCM_PRETEND_VERSION_FOR_RECEPTORCTL=$(VERSION) python3 -m build --sdist

receptorctl_sdist: $(RECEPTORCTL_SDIST)

RECEPTOR_PYTHON_WORKER_WHEEL = receptor-python-worker/dist/receptor_python_worker-$(VERSION:v%=%)-py3-none-any.whl
$(RECEPTOR_PYTHON_WORKER_WHEEL): $(shell find receptor-python-worker/receptor_python_worker -type f -name '*.py')
	@cd receptor-python-worker && SETUPTOOLS_SCM_PRETEND_VERSION_FOR_RECEPTOR_PYTHON_WORKER=$(VERSION) python3 -m build --wheel

# Container command can be docker or podman
CONTAINERCMD ?= podman

# Repo without tag
REPO := quay.io/ansible/receptor
# TAG is VERSION with a '-' instead of a '+', to avoid invalid image reference error.
TAG := $(subst +,-,$(VERSION))
# Set this to tag image as :latest in addition to :$(VERSION)
LATEST :=

EXTRA_OPTS ?=

space := $(subst ,, )
CONTAINER_FLAG_FILE = .container-flag-$(VERSION)$(subst $(space),,$(subst /,,$(EXTRA_OPTS)))
container: $(CONTAINER_FLAG_FILE)
$(CONTAINER_FLAG_FILE): $(RECEPTORCTL_WHEEL) $(RECEPTOR_PYTHON_WORKER_WHEEL)
    # Developer Note: only committed files are included with git archive.
	@git archive --format tar.gz HEAD > packaging/container/source.tar.gz
	@cp $(RECEPTORCTL_WHEEL) packaging/container
	@cp $(RECEPTOR_PYTHON_WORKER_WHEEL) packaging/container
	$(CONTAINERCMD) build $(EXTRA_OPTS) packaging/container --build-arg VERSION=$(VERSION:v%=%) -t $(REPO):$(TAG) $(if $(LATEST),-t $(REPO):latest,)
	touch $@

.PHONY: lint format fmt build-all test clean testloop container version receptorctl-tests kubetest
