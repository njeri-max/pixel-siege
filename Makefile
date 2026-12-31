COMPOSE = docker-compose -f deploy/compose.yml
-include .env
export CANVAS GATEWAY TOKEN_KEY
export S3_ACCESS_KEY ?= siege
export S3_SECRET_KEY ?= siege-local-only
export POSTGRES_PASSWORD ?= siege-local-only

# Make runs this by itself when there is no .env yet.
.env:
	@umask 077 && echo "TOKEN_KEY=$$(openssl rand -hex 32)" > .env && echo "made .env with a fresh TOKEN_KEY"

.PHONY: proto run up watch down infra bots test crash web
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
