.PHONY: build pack
build:
	mkdir -p bin
	go build -trimpath -o bin/history-worker ./cmd/history-worker

pack:
	bash scripts/pack.sh dist
