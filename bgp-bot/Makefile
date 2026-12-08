BINARY = bgp-bot

.PHONY: build run test clean fmt vet check

clean:
	rm -f $(BINARY)

build:
	go build -o $(BINARY) .

run: build
	./$(BINARY)

fmt:
	gofmt -l -w .

vet:
	go vet ./...

test:
	go test ./...

check: fmt vet
	go test ./... -race
