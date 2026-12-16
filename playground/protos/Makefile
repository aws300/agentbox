PROTO_DIR := $(shell pwd)
PY_OUT    := $(PROTO_DIR)/../backend/src/app/generated

.PHONY: all gen gen-python clean-python lint

all: gen

gen: gen-python

lint:
	buf lint

# Python stubs for the backend (gitignored; regenerate before running the Python checks).
# Every .proto of this module is discovered with `buf ls-files`, so a new package needs
# no edit here. buf resolves the module and its buf.lock-pinned dependencies into one
# image; protoc from the pinned grpcio-tools (the backend's dev group) turns it into
# _pb2.py / _pb2.pyi / _pb2_grpc.py. buf/validate is generated as well because the
# messages import it: the protovalidate runtime ships no google.protobuf flavour of it.
# google/api/* (the google.api.http annotations) is not generated: googleapis-common-protos,
# a runtime dependency of the backend, ships those modules.
# Requires buf and a Python with grpcio-tools; override the interpreter with PYTHON=...
PYTHON ?= python3
gen-python: clean-python
	@echo "Generating protobuf files (Python)..."
	@mkdir -p $(PY_OUT)
	cd $(PROTO_DIR) && export PATH="$$PATH:$$HOME/go/bin" && \
		buf build -o $(PY_OUT)/image.binpb && \
		$(PYTHON) -m grpc_tools.protoc --descriptor_set_in=$(PY_OUT)/image.binpb \
			--python_out=$(PY_OUT) --pyi_out=$(PY_OUT) --grpc_python_out=$(PY_OUT) \
			$$(buf ls-files) && \
		$(PYTHON) -m grpc_tools.protoc --descriptor_set_in=$(PY_OUT)/image.binpb \
			--python_out=$(PY_OUT) --pyi_out=$(PY_OUT) buf/validate/validate.proto
	@rm -f $(PY_OUT)/image.binpb
	@echo "Done."
	@echo "  Python -> $(PY_OUT)"

clean-python:
	@echo "Cleaning Python generated files..."
	rm -rf $(PY_OUT)
	@echo "Python clean done."
