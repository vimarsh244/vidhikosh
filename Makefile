.PHONY: check build run live
# Everything that must pass before a push.
check:
	@test -z "$$(gofmt -l cmd internal)" || (gofmt -l cmd internal; exit 1)
	go vet ./...
	go test ./...

build:
	CGO_ENABLED=0 go build -trimpath -o bin/vidhikosh ./cmd/vidhikosh

# make live SOURCE=egazette : one run against the real site, storing nothing.
live:
	go run ./cmd/vidhikosh live $(ARGS) $(SOURCE)

# A throwaway instance on http://localhost:8080
run:
	BASE_URL=http://localhost:8080 SECRET_KEY=local-only-local-only-local-only-00 STORAGE_DRIVER=local CACHE_DIR=./cache ADMIN_USERNAME=admin ADMIN_PASSWORD=admin-local go run ./cmd/vidhikosh serve
