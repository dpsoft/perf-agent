// Package proctree follows a process and its descendants. The membership
// lives in a kernel map kept current by fork, exec and exit programs; this
// package loads it and drives the side work userspace owns.
package proctree

// The -I flags mirror the rest of the repository; see cpu/gen.go for why
// they stay exactly as they are.
//
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target amd64 -type followed_key -type followed_val -type proctree_event -type root_gen_val -type gen_rec -go-package=proctree proctree ../../bpf/proctree.bpf.c -- -I../../bpf/libbpf -I../../bpf
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -target arm64 -type followed_key -type followed_val -type proctree_event -type root_gen_val -type gen_rec -go-package=proctree proctree ../../bpf/proctree.bpf.c -- -I../../bpf/libbpf -I../../bpf
