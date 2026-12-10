BINARY ?= ctr
GO ?= go

.PHONY: build test clean rootfs

build:
	$(GO) build -trimpath -o $(BINARY) .

test:
	$(GO) test ./...

clean:
	rm -f $(BINARY) coverage.out

# Run as root, for example: sudo make rootfs
rootfs:
	./scripts/make-rootfs.sh ./rootfs/ubuntu
