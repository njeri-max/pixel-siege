COMPOSE = docker-compose -f deploy/compose.yml
-include .env
export CANVAS GATEWAY TOKEN_KEY ANTHROPIC_API_KEY
export S3_ACCESS_KEY ?= siege
export S3_SECRET_KEY ?= siege-local-only
export POSTGRES_PASSWORD ?= siege-local-only

# Make runs this by itself when there is no .env yet.
.env:
	@umask 077 && echo "TOKEN_KEY=$$(openssl rand -hex 32)" > .env && echo "made .env with a fresh TOKEN_KEY"

.PHONY: proto run up watch down k8s k8s-down infra bots test crash web
run: web            ## play without Docker; the canvas is lost on exit
	go run ./cmd/solo
up:                 ## the full system in containers
	$(COMPOSE) up -d --build --remove-orphans
watch:              ## dashboards on :3000, traces on :16686, alerts on :9090
	$(COMPOSE) --profile watch up -d prometheus jaeger grafana
down:               ## stop everything, keeping the data
	$(COMPOSE) --profile watch down
infra:              ## only the event log, storage, redis, postgres and etcd
	$(COMPOSE) up -d --wait redpanda storage redis postgres etcd
KUBE = kubectl --context kind-siege
METRICS = https://github.com/kubernetes-sigs/metrics-server/releases/download/v0.8.0/components.yaml
k8s: .env           ## the same game on Kubernetes (needs kind and kubectl)
	$(COMPOSE) build canvas
	$(COMPOSE) --profile watch stop
	kind get clusters | grep -qx siege || kind create cluster --config deploy/k8s/kind.yaml
	kind load docker-image pixel-siege:local --name siege
	$(KUBE) apply -f $(METRICS)
	$(KUBE) -n kube-system patch deploy metrics-server --type=json -p '[{"op":"replace","path":"/spec/template/spec/containers/0/args","value":["--cert-dir=/tmp","--secure-port=10250","--kubelet-insecure-tls","--kubelet-preferred-address-types=InternalIP","--metric-resolution=15s"]}]'
	kubectl kustomize --load-restrictor=LoadRestrictionsNone deploy/k8s | $(KUBE) apply -f -
	$(KUBE) -n siege rollout status deploy/balancer --timeout=8m
	@echo "waiting for the canvas..."; for i in $$(seq 90); do curl -sf -o /dev/null http://127.0.0.1:8080/api/canvas && echo "ready: http://127.0.0.1:8080" && exit 0; sleep 2; done; echo "the canvas does not load"; exit 1
k8s-down:           ## remove the cluster and everything in it
	kind delete cluster --name siege
web:
	cd web && npm ci && npm run build
bots:
	go run ./cmd/swarm
test:
	go vet ./... && go test -race ./...
crash: infra        ## kill things mid-game and count lost pixels
	go test -tags integration -count=1 -v ./test
proto:              ## regenerate internal/pb (needs protoc)
	GOBIN=$(CURDIR)/bin go install google.golang.org/protobuf/cmd/protoc-gen-go google.golang.org/grpc/cmd/protoc-gen-go-grpc
	PATH=$(CURDIR)/bin:$$PATH protoc -I proto --go_out=. --go_opt=module=github.com/njeri-max/pixel-siege --go-grpc_out=. --go-grpc_opt=module=github.com/njeri-max/pixel-siege proto/siege.proto
