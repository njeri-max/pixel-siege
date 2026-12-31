.PHONY: run bots test web
run: web
	go run ./cmd/server
web:
	cd web && npm ci && npm run build
bots:
	go run ./cmd/swarm
test:
	go vet ./... && go test -race ./...
