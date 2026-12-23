# Kubernetes test cluster setup and kubelet patching.
# Included from the main Makefile.

KIND_CLUSTER=receptor-test
KUBECONFIG_TEST_FILE=/tmp/receptor-$(shell id -un)-kubeconfig

# Container runtime used for the kind cluster and the kubelet builder:
# docker when a working docker daemon is available, otherwise podman.
# Lazily expanded so targets that do not need it do not pay for the detection.
KUBE_RUNTIME = $(shell if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then echo docker; elif command -v podman >/dev/null 2>&1 && podman info >/dev/null 2>&1; then echo podman; fi)

.PHONY: kube-setup kubeconfig-path kubelet-patch kubelet-patch-clean test-kubelet-timeout

# Prints the kubeconfig path of the test cluster, so callers (e.g. CI) can
# do: KUBECONFIG=$(make -s kubeconfig-path) ...
kubeconfig-path:
	@echo $(KUBECONFIG_TEST_FILE)

kube-setup:
	@if [ "$$SKIP_KUBE" = "1" ]; then \
		echo "SKIP_KUBE=1 set - skipping Kubernetes cluster setup"; \
		exit 0; \
	fi; \
	RUNTIME="$(KUBE_RUNTIME)"; \
	if [ -z "$$RUNTIME" ]; then \
		echo "error: no container runtime found - set SKIP_KUBE=1 to skip Kubernetes tests"; \
		exit 1; \
	fi; \
	if [ "$$RUNTIME" = podman ]; then \
		export KIND_EXPERIMENTAL_PROVIDER=podman; \
	fi; \
	if [ ! -x ./kind ]; then \
		curl --location --output ./kind \
			"https://kind.sigs.k8s.io/dl/latest/kind-linux-$$(case $$(uname -m) in x86_64) echo amd64;; aarch64) echo arm64;; *) echo amd64;; esac)" \
			&& chmod 0700 ./kind || { echo "error: failed to download kind"; exit 1; }; \
	fi; \
	if ./kind get clusters 2>/dev/null | grep -q '^$(KIND_CLUSTER)$$'; then \
		echo "using existing kind cluster $(KIND_CLUSTER)"; \
		if ! $$RUNTIME ps --filter label=io.x-k8s.kind.cluster=$(KIND_CLUSTER) \
			--format '{{.Status}}' 2>/dev/null | grep -q '^Up'; then \
			echo "cluster containers are stopped - starting them"; \
			for c in $$($$RUNTIME ps -a --filter label=io.x-k8s.kind.cluster=$(KIND_CLUSTER) \
				--format '{{.Names}}'); do \
				$$RUNTIME start $$c \
					|| { echo "error: failed to start cluster container $$c"; exit 1; }; \
			done; \
		fi; \
	else \
		./kind create cluster --name $(KIND_CLUSTER) --kubeconfig "$(KUBECONFIG_TEST_FILE)" --wait 60s \
			|| { echo "error: failed to create kind cluster"; exit 1; }; \
	fi; \
	./kind get kubeconfig --name $(KIND_CLUSTER) > "$(KUBECONFIG_TEST_FILE)" \
		|| { echo "error: failed to get kind cluster kubeconfig"; exit 1; }; \
	if ! command -v kubectl >/dev/null 2>&1; then \
		echo "error: kubectl not found in PATH - install kubectl or set SKIP_KUBE=1"; \
		exit 1; \
	fi; \
	KUBECONFIG="$(KUBECONFIG_TEST_FILE)" kubectl wait --for=condition=Ready nodes --all --timeout=60s \
		|| { echo "error: kind cluster nodes not ready in time"; exit 1; }

KUBELET_BUILDER_CONTAINER=receptor-kubelet-builder
# Replacement for kubelet's "4 * 60 * time.Minute" read/write timeouts,
# so the k8s API 4h stream timeout can be exercised quickly in tests.
KUBELET_TIMEOUT_PATCH ?= 5 * time.Second
# Kubernetes git tag to build kubelet from. Defaults to the kubelet version
# running on the cluster's node, normalized to the plain vX.Y.Z part (kind
# node images may report custom build labels like v1.36.7-dispatcher, which
# are not upstream git tags). Override with KUBELET_K8S_VERSION=vX.Y.Z if needed.
KUBELET_K8S_VERSION ?=

kubelet-patch: kube-setup
	@if [ "$$SKIP_KUBE" = "1" ]; then \
		echo "SKIP_KUBE=1 set - skipping kubelet patch"; \
		exit 0; \
	fi; \
	RUNTIME="$(KUBE_RUNTIME)"; \
	if [ -z "$$RUNTIME" ]; then \
		echo "error: no container runtime found - run make kube-setup first"; \
		exit 1; \
	fi; \
	KIND_NODE=$$($$RUNTIME ps -a --filter label=io.x-k8s.kind.cluster=$(KIND_CLUSTER) \
		--filter label=io.x-k8s.kind.role=control-plane --format '{{.Names}}' 2>/dev/null | head -1); \
	if [ -z "$$KIND_NODE" ]; then \
		echo "error: node container of kind cluster $(KIND_CLUSTER) not found in $$RUNTIME - run make kube-setup first"; \
		exit 1; \
	fi; \
	K8S_VERSION="$(KUBELET_K8S_VERSION)"; \
	if [ -z "$$K8S_VERSION" ]; then \
		K8S_VERSION=$$(KUBECONFIG="$(KUBECONFIG_TEST_FILE)" kubectl get nodes \
			-o jsonpath='{.items[0].status.nodeInfo.kubeletVersion}' 2>/dev/null \
			| sed 's/^\(v[0-9]*\.[0-9]*\.[0-9]*\).*/\1/'); \
	fi; \
	if [ -z "$$K8S_VERSION" ]; then \
		echo "error: could not determine kubernetes version of cluster $(KIND_CLUSTER) (set KUBELET_K8S_VERSION to override)"; \
		exit 1; \
	fi; \
	echo "Building kubelet $$K8S_VERSION with timeouts patched to '$(KUBELET_TIMEOUT_PATCH)'"; \
	if $$RUNTIME inspect $(KUBELET_BUILDER_CONTAINER) >/dev/null 2>&1; then \
		echo "reusing existing builder container $(KUBELET_BUILDER_CONTAINER)"; \
	else \
		$$RUNTIME run -d --name $(KUBELET_BUILDER_CONTAINER) \
			-e GOTOOLCHAIN=auto golang:bookworm sleep infinity \
			|| { echo "error: failed to start builder container"; exit 1; }; \
		$$RUNTIME exec $(KUBELET_BUILDER_CONTAINER) sh -c \
			'apt-get update && apt-get install -y git make rsync findutils file' \
			|| { echo "error: failed to prepare builder container"; exit 1; }; \
	fi; \
	$$RUNTIME exec -e K8S_VERSION="$$K8S_VERSION" $(KUBELET_BUILDER_CONTAINER) sh -c '\
		set -e; \
		cd /root; \
		if [ ! -d kubernetes ]; then \
			git clone https://github.com/kubernetes/kubernetes.git --branch "$$K8S_VERSION" --depth=1; \
		fi; \
		cd kubernetes; \
		git fetch --depth=1 origin tag "$$K8S_VERSION"; \
		git checkout --quiet "$$K8S_VERSION"; \
		git checkout --quiet -- pkg/kubelet/server/server.go; \
		if ! grep -q "4 \* 60 \* time.Minute" pkg/kubelet/server/server.go; then \
			echo "error: timeout pattern not found in pkg/kubelet/server/server.go"; \
			exit 1; \
		fi; \
		sed -i "s/4 \* 60 \* time\.Minute/$(KUBELET_TIMEOUT_PATCH)/g" pkg/kubelet/server/server.go; \
		make kubelet' \
		|| { echo "error: failed to build patched kubelet"; exit 1; }; \
	KUBELET_BIN=$$($$RUNTIME exec $(KUBELET_BUILDER_CONTAINER) sh -c \
		'find /root/kubernetes/_output -type f -name kubelet | head -1'); \
	if [ -z "$$KUBELET_BIN" ]; then \
		echo "error: could not find built kubelet binary"; \
		exit 1; \
	fi; \
	$$RUNTIME cp $(KUBELET_BUILDER_CONTAINER):$$KUBELET_BIN /tmp/receptor-kubelet \
		|| { echo "error: failed to copy kubelet binary out of the builder"; exit 1; }; \
	$$RUNTIME cp /tmp/receptor-kubelet $$KIND_NODE:/usr/bin/kubelet \
		|| { echo "error: failed to install kubelet binary into $$KIND_NODE"; exit 1; }; \
	$$RUNTIME exec $$KIND_NODE systemctl restart kubelet \
		|| { echo "error: failed to restart kubelet in $$KIND_NODE"; exit 1; }; \
	echo "kubelet in node $$KIND_NODE is now patched:"; \
	$$RUNTIME exec $$KIND_NODE kubelet --version; \
	echo "warning: cluster $(KIND_CLUSTER) now runs a nonstandard kubelet. Reset with: ./kind delete cluster --name $(KIND_CLUSTER)"

kubelet-patch-clean:
	@if [ -n "$(KUBE_RUNTIME)" ]; then \
		$(KUBE_RUNTIME) rm -f $(KUBELET_BUILDER_CONTAINER); \
	fi; \
	rm -fv /tmp/receptor-kubelet

# Targeted test for the k8s API 4h stream timeout. Requires a kind cluster
# whose kubelet has been patched with a very short read/write timeout
# (make kubelet-patch). The test itself is skipped unless KUBELET_PATCHED=1.
test-kubelet-timeout: kubelet-patch
	@if [ "$$SKIP_KUBE" = "1" ]; then \
		echo "SKIP_KUBE=1 set - skipping kubelet timeout test"; \
		exit 0; \
	fi; \
	KUBECONFIG="$(KUBECONFIG_TEST_FILE)" KUBELET_PATCHED=1 \
		$(GO) test ./tests/functional/mesh/ -run TestKubeAPIStreamTimeout -v -count=1
