.PHONY: all build install test clean

all: build

build:
	CGO_ENABLED=0 go build -trimpath -o bin/pimux .

install:
	CGO_ENABLED=0 go install -trimpath .

test:
	go test ./...
	PYTHONDONTWRITEBYTECODE=1 python3 tests/run.py

clean:
	rm -f bin/pimux
