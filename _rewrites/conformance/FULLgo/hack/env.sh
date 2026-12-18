# Source this file: build environment for this sandbox (offline module cache, Go 1.27 toolchain from cache).
export GOFLAGS="-p=2 -mod=mod"
export GOPROXY="file:///root/go/pkg/mod/cache/download"
export GOSUMDB=off
export GOTOOLCHAIN=go1.27.0
