PROTO_DIR := $(shell pwd)
GO_OUT    := $(PROTO_DIR)/../backend/pkg/pb

.PHONY: all gen gen-go lint clean

all: gen

gen: gen-go

# Go stubs via buf. The protoc plugins are not looked up on PATH: buf.gen.yaml runs
# them with `go tool` from backend/go.mod, so their versions are pinned there. Only
# buf itself has to be installed.
gen-go: clean
	PATH="$$PATH:$$(go env GOPATH)/bin:$$HOME/go/bin" buf generate
	@echo "Go -> $(GO_OUT)"

lint:
	buf lint

clean:
	find $(GO_OUT) -type f \( -name "*.pb.go" -o -name "*.connect.go" \) -delete 2>/dev/null || true
	find $(GO_OUT) -type d -empty -delete 2>/dev/null || true
