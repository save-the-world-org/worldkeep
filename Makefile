.PHONY: verify run

# The gate: vet, then the tests.
verify:
	go vet ./...
	go test ./...

# Run it here: set HUB_SESSION_KEY first.
run:
	go run .
