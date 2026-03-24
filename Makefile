.PHONY: test lint vuln

test:
	go test -race ./...

lint:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }
	go vet ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
