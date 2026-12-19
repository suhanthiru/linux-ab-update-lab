GO ?= go
BIN := bin/updatelab
OUT ?= results/local

.PHONY: build test vet race demo compare crash-matrix validate validate-system clean

build:
	mkdir -p bin
	$(GO) build -o $(BIN) ./cmd/updatelab

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

race:
	$(GO) test -race ./...

demo: build
	./$(BIN) demo -out $(OUT)

compare: build
	./$(BIN) benchmark -out $(OUT)

crash-matrix: build
	./$(BIN) crash-matrix -out $(OUT)

validate: test vet race build
	./$(BIN) demo -out $(OUT)
	./$(BIN) benchmark -trials 2 -size 1048576 -interrupt-after 393216 -read-delay 0 -out $(OUT)
	./$(BIN) crash-matrix -out $(OUT)
	./$(BIN) system-validate -passes 2 -work-dir .lab/system-validation -out $(OUT)

validate-system: build
	./$(BIN) system-validate -passes 4 -work-dir .lab/system-validation -out $(OUT)

clean:
	rm -f $(BIN)
