# Local-devnet PoC. Needs Go 1.24+, Node 18+, Foundry (anvil).
build:
	cd facilitator && go build -o ../bin/poc-facilitator . && go build -o ../bin/delayproxy ./cmd/delayproxy

contracts:
	cd contracts && npm install --no-save solc@0.8.28 && SOLC_DIR=. node script/compile.mjs

bench: build
	bash scripts/bench.sh

.PHONY: build contracts bench
