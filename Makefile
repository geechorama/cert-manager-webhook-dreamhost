GO ?= $(shell which go)
OS ?= $(shell $(GO) env GOOS)
ARCH ?= $(shell $(GO) env GOARCH)

IMAGE_NAME := "webhook"
IMAGE_TAG := "latest"

OUT := $(shell pwd)/_out

# Kubernetes version of the etcd/kube-apiserver/kubectl binaries the
# conformance test runs against, fetched by setup-envtest. (The old
# go.kubebuilder.io/test-tools download URL no longer works.)
ENVTEST_K8S_VERSION ?= 1.30.x
SETUP_ENVTEST ?= sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.22

HELM_FILES := $(shell find deploy/dreamhost-webhook)

.PHONY: test
test: | _test
	ASSETS="$$($(GO) run $(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(shell pwd)/_test/envtest -p path)" && \
	TEST_ASSET_ETCD=$$ASSETS/etcd \
	TEST_ASSET_KUBE_APISERVER=$$ASSETS/kube-apiserver \
	TEST_ASSET_KUBECTL=$$ASSETS/kubectl \
	$(GO) test -cover -covermode=atomic --coverprofile=./_test/coverage.out -v -coverpkg=./... ./...

GOBIN ?= $$($(GO) env GOPATH)/bin

.PHONY: install-go-test-coverage
install-go-test-coverage:
	$(GO) install github.com/vladopajic/go-test-coverage/v2@latest

.PHONY: check-coverage
check-coverage: test install-go-test-coverage
	${GOBIN}/go-test-coverage --config=./.testcoverage.yml

.PHONY: coverage-report
coverage-report: test
	$(GO) tool cover -html=./_test/coverage.out -o ./_test/test-coverage.html

.PHONY: clean
clean:
	chmod -R u+w _test 2>/dev/null; rm -rf _test $(OUT)

.PHONY: build
build:
	docker build -t "$(IMAGE_NAME):$(IMAGE_TAG)" .

.PHONY: rendered-manifest.yaml
rendered-manifest.yaml: $(OUT)/rendered-manifest.yaml

$(OUT)/rendered-manifest.yaml: $(HELM_FILES) | $(OUT)
	helm template dreamhost-webhook \
            --set image.repository=$(IMAGE_NAME) \
            --set image.tag=$(IMAGE_TAG) \
            deploy/dreamhost-webhook > $@

_test $(OUT):
	mkdir -p $@
