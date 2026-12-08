//go:build !cgo

package main

// Without cgo there is no native CPA host. This keeps `CGO_ENABLED=0 go test`
// and `go vet` usable on machines without a C toolchain; the shipped plugin is
// always built with cgo (-buildmode=c-shared) from abi_cgo.go.
func hostCall(string, []byte) ([]byte, int, bool) { return nil, 0, false }
