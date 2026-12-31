COMPOSE = docker-compose -f deploy/compose.yml
export S3_ACCESS_KEY ?= siege
export S3_SECRET_KEY ?= siege-local-only

.PHONY: run up down infra bots test crash web
run: web            ## play without Docker; the canvas is lost on exit
	go run ./cmd/server
up:                 ## the full system in containers
	$(COMPOSE) up -d --build
down:               ## stop everything, keeping the data
	$(COMPOSE) down
infra:              ## only the event log and storage
	$(COMPOSE) up -d --wait redpanda storage
web:
	cd web && npm ci && npm run build
bots:
	go run ./cmd/swarm
test:
	go vet ./... && go test -race ./...
crash: infra        ## kill things mid-game and count lost pixels
	go test -tags integration -count=1 -v ./test
