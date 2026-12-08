.PHONY: build test test-nocgo bench clean
build:
	CGO_ENABLED=1 go build -buildmode=c-shared -o dist/cpa-mini-usage.so .
	rm -f dist/cpa-mini-usage.h
test:
	go test ./...
clean:
	rm -f dist/*.so dist/*.h
# Logic tests without a C toolchain (the cgo ABI shim is stubbed by abi_nocgo.go).
test-nocgo:
	CGO_ENABLED=0 go test ./...
bench:
	CGO_ENABLED=0 go test -run '^$$' -bench Snapshot -benchmem .
