BINARY := qbit-audit
VERSION ?= 0.2.0
LDFLAGS := -s -w

.PHONY: build run test fmt vet docker mock clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) .

run: build
	./$(BINARY) -addr 127.0.0.1:18099 -qbit http://127.0.0.1:10001

test:
	go test ./...

fmt:
	gofmt -w *.go

vet:
	go vet ./...

docker:
	docker build -t qbit-audit:$(VERSION) .

docker-runtime: build
	docker build -f Dockerfile.runtime -t qbit-audit:$(VERSION) .

mock:
	python3 mock/qbit_mock.py

clean:
	rm -f $(BINARY)
