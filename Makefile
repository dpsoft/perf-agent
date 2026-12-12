SHELL := /bin/bash
all: build
.PHONY: all

# Allow Go to fetch the toolchain pinned in go.mod (1.26+) instead of failing
# when the system Go is older. Override with `GOTOOLCHAIN=local make build`
# to enforce the locally-installed toolchain.
export GOTOOLCHAIN ?= auto

# blazesym checkout, by default a sibling of the main checkout (resolved
# through git's common dir so a linked worktree finds the same one).
# Override with `make LIBBLAZESYM_SRC=/path/to/blazesym`.
REPO_MAIN_DIR := $(dir $(shell git rev-parse --path-format=absolute --git-common-dir 2>/dev/null || echo $(CURDIR)/.git))
LIBBLAZESYM_SRC ?= $(abspath $(REPO_MAIN_DIR)../blazesym)
LIBBLAZESYM_INC := $(abspath $(LIBBLAZESYM_SRC)/capi/include)
LIBBLAZESYM_OBJ := $(abspath $(LIBBLAZESYM_SRC)/target/release/libblazesym_c.a)
LIBBLAZESYM_LINK_DIR := $(abspath .build/blazesym)
ALL_LDFLAGS := $(LDFLAGS) $(EXTRA_LDFLAGS)

.PHONY: blazesym-check
blazesym-check:
	@if ! grep -q 'process_dispatch' $(LIBBLAZESYM_INC)/blazesym.h; then \
		echo "*** blazesym header at $(LIBBLAZESYM_INC)/blazesym.h is too old"; \
		echo "*** missing process_dispatch — pull blazesym to a commit ≥ 8891e70"; \
		exit 1; \
	fi
	@if ! grep -q 'blaze_symbolize_kernel_abs_addrs' $(LIBBLAZESYM_INC)/blazesym.h; then \
		echo "*** blazesym header at $(LIBBLAZESYM_INC)/blazesym.h is too old"; \
		echo "*** missing blaze_symbolize_kernel_abs_addrs (kernel-mode + module DWARF symbolization)"; \
		echo "*** pull blazesym to a commit ≥ 29a609f"; \
		exit 1; \
	fi
	@want=$$(cat .blazesym-ref); have=$$(git -C $(LIBBLAZESYM_SRC) describe --tags --exact-match 2>/dev/null); \
	if [ "$$have" != "$$want" ]; then \
		echo "*** warning: blazesym at $(LIBBLAZESYM_SRC) is $${have:-not at a tag}; CI and release build $$want (.blazesym-ref)"; \
	fi
	@if [ -f $(LIBBLAZESYM_OBJ) ] && ! grep -qa lzma_auto_decoder $(LIBBLAZESYM_OBJ); then \
		echo "*** warning: $(LIBBLAZESYM_OBJ) was built without xz, so MiniDebugInfo is unreadable;"; \
		echo "*** rebuild with: LZMA_API_STATIC=1 cargo build --release --package blazesym-c --features blazesym/xz"; \
	fi

# Keep blazesym static even when its build directory also contains a .so.
# The process itself must remain dynamically linked so NVML can use dlopen.
.PHONY: blazesym-link
blazesym-link: $(LIBBLAZESYM_OBJ)
	mkdir -p $(LIBBLAZESYM_LINK_DIR)
	ln -sf $(LIBBLAZESYM_OBJ) $(LIBBLAZESYM_LINK_DIR)/libblazesym_c.a

build: blazesym-check blazesym-link
	CGO_LDFLAGS="-L $(LIBBLAZESYM_LINK_DIR)" CGO_CFLAGS="-I /usr/include/bpf -I /usr/include/pcap -I $(LIBBLAZESYM_INC)" go build .
	sh scripts/check-dynamic-symbols.sh perf-agent

.PHONY: generate
generate:
	go generate ./...
	@$(MAKE) --no-print-directory generate-guard

# Where CI checks the repo out. bpf2go passes clang an ABSOLUTE source path and
# runs it with the package directory as cwd, and clang's BTF forward-declaration
# ordering depends on both -- see generate-container. Must track the
# actions/checkout working directory, which is /home/runner/work/<repo>/<repo>.
CI_BUILD_PATH ?= /home/runner/work/perf-agent/perf-agent
CI_IMAGE      ?= ubuntu:24.04
CI_GO_VERSION ?= 1.26.0

# generate-container: regenerate the BPF objects so they match CI's byte for
# byte, with no CI round trip. Issues #114, #117.
#
# WHY THE BYTES MOVED, at last.
#
# The trailing BTF_KIND_FWD block of every object comes from one loop in
# llvm/lib/Target/BPF/BTFDebug.cpp (BTFDebug::endModule), over
#
#     std::map<const DICompositeType *, std::vector<...>> FixupDerivedTypes;
#
# -- a std::map keyed by a POINTER, so it iterates in malloc-address order of
# clang's debug-info metadata nodes, and the forward declarations get their BTF
# type IDs in that order. (Still pointer-keyed on llvm-project main.) Anything
# that shifts clang's allocation pattern permutes a few of them; every reference
# is renumbered to match. What comes out is an object of exactly the same size
# whose .BTF differs in a few hundred bytes, with identical section tables,
# symbol tables and relocations. That is the whole of issue #117.
#
# Measured 2026-09-02, same source, same clang 18.1.3, same flags, same
# container image:
#
#   built at /work                 5 objects differ from the committed set --
#                                  exactly offcpu_{x86,arm64}, perf_{x86,arm64},
#                                  perf_dwarf_x86, the set recorded above
#   built at /a/b                  the same 5
#   built at $(CI_BUILD_PATH)      0 differ; all 14 reproduce, repeatably
#
# The build directory string is the entire difference. So is the -o filename,
# and so is the length of a -D value: shortening -D__BPF_TARGET_MISSING alone
# moved perf_x86 from 39 to 63 differing bytes. cpu/'s custom -cflags perturb
# the same lottery rather than escaping it -- with them, perf_x86 differs from
# CI by 116 bytes instead of 39 -- so issue #114's "cpu/ compiles differently"
# is a coincidence of that package's allocation pattern, not a cause and not a
# fix. (-Werror there does not even survive vmlinux_arm64.h.)
#
# Run this instead of `make generate` when you have touched bpf/*.c or *.h.
.PHONY: generate-container
generate-container:
	@command -v podman >/dev/null 2>&1 || { echo "*** generate-container needs podman"; exit 1; }
	@tmp=$$(mktemp -d) && mkdir -p "$$tmp/out" && \
	tar -C . --exclude=./.git --exclude=./test --exclude='./bin-*' \
		--exclude='./perf-agent*' --exclude='./run-*' \
		--exclude='./integration.test' --exclude='./.worktrees' \
		-cf "$$tmp/src.tar" . && \
	gomod=$$(go env GOMODCACHE 2>/dev/null); \
	podman run --rm \
		-v "$$tmp/src.tar":/src.tar:Z,ro \
		-v "$$tmp/out":/out:Z \
		$$( [ -d "$$gomod" ] && echo -v "$$gomod":/gomod:Z,ro ) \
		$(CI_IMAGE) bash -c '\
		set -e; \
		apt-get update -qq && apt-get install -y -qq clang-18 llvm-18 libelf-dev libbpf-dev curl ca-certificates >/dev/null; \
		ln -sf /usr/bin/clang-18 /usr/local/bin/clang; \
		ln -sf /usr/bin/llvm-strip-18 /usr/local/bin/llvm-strip; \
		curl -sSL https://go.dev/dl/go$(CI_GO_VERSION).linux-amd64.tar.gz -o /tmp/go.tgz; \
		tar -C /usr/local -xzf /tmp/go.tgz; \
		export PATH=/usr/local/go/bin:/usr/local/bin:$$PATH; \
		export GOCACHE=/tmp/gocache GOTOOLCHAIN=local; \
		if [ -d /gomod ]; then export GOMODCACHE=/gomod GOFLAGS=-mod=mod GOPROXY=off; fi; \
		mkdir -p $(CI_BUILD_PATH); \
		tar -C $(CI_BUILD_PATH) -xf /src.tar; \
		cd $(CI_BUILD_PATH); \
		clang --version | head -1; \
		go generate ./...; \
		for f in $$(find . -name "*_bpfel.o" -o -name "*_bpfel.go"); do cp --parents "$$f" /out/; done' && \
	cp -a "$$tmp/out/." . && rm -rf "$$tmp"
	@echo "*** regenerated at $(CI_BUILD_PATH); diff against the committed objects:"
	@git diff --stat -- $(GENERATED_GLOBS) || true
	@git diff --quiet -- $(GENERATED_GLOBS) \
		&& echo "✓ byte-identical to the committed objects (which are CI's)" \
		|| echo "*** differs: a real source change (commit it), or -- if only .BTF moved -- CI_BUILD_PATH no longer matches CI's checkout directory"

# The committed bpf2go outputs. Scoped deliberately: the check must fire on a
# stale generated object and stay silent on whatever else is dirty in a
# contributor's tree, or it becomes the kind of check people learn to ignore.
GENERATED_GLOBS := '*_bpfel.go' '*_bpfel.o'

# generate-guard: a local regeneration must never SILENTLY replace a committed
# object. Issue #117.
#
# The committed .o files are the ones CI produced, not the ones this machine
# produces. Measured on 2026-08-30 against CI's own regenerated-objects
# artifact: this toolchain and the GitHub runner emit BTF types in a different
# ORDER for 5 of the 12 objects (offcpu_{x86,arm64}, perf_{x86,arm64},
# perf_dwarf_x86). The delta is `.BTF`-only, identical in size, with identical
# section tables, symbol tables and relocations — for perf_dwarf_x86 it was
# proven to be exactly a relabelling of two type IDs (forward declarations of
# `cfs_rq` and `rq` swapping slots, with both references updated), such that
# applying the permutation to our object reproduces CI's byte for byte. The
# programs are identical; only the numbering differs. Both sides run clang
# 18.1.3 with byte-identical libbpf 1.3.0 headers.
#
# The cause is now known: clang orders those forward declarations by the malloc
# address of its debug-info metadata nodes, so the build DIRECTORY decides the
# numbering. See generate-container above, which reproduces CI's bytes exactly
# by building at CI's path.
#
# The consequence is what matters here: a plain local regen still CANNOT produce
# a committable object set, because your checkout is not at CI's path. So this
# guard fails loudly rather than leaving a diff for a human to notice.
#
# There used to be a documented habit of reverting the unwanted files by hand
# to keep a commit scoped. That is deliberately gone. It matched CI by luck on
# four files, it hid this divergence for four review rounds, and it only works
# if you remember — which is the definition of the failure mode it caused. Use
# `make adopt-ci-objects` instead.
.PHONY: generate-guard
generate-guard:
	@changed=$$(git diff HEAD --name-only -- $(GENERATED_GLOBS)); \
	if [ -n "$$changed" ]; then \
		echo "*** local regeneration produced different bytes than the committed objects."; \
		echo "***"; \
		git diff HEAD --name-only -- $(GENERATED_GLOBS) | while read -r f; do \
			printf '***   %s committed=%s regenerated=%s\n' "$$f" \
				"$$(git show HEAD:"$$f" | wc -c)" "$$(wc -c < "$$f")"; \
		done; \
		echo "***"; \
		echo "*** The committed objects are CI's, not this machine's (issue #117), so a"; \
		echo "*** local regen cannot produce a committable object set even when your"; \
		echo "*** source change is correct. Do NOT commit these bytes and do NOT revert"; \
		echo "*** them by hand — hand-reverting is what hid this for four rounds."; \
		echo "***"; \
		echo "*** CI is the producer. Take its objects:"; \
		echo "***   1. commit your bpf/*.c / bpf/*.h source change on its own"; \
		echo "***   2. push; CI regenerates and uploads regenerated-objects-<arch>"; \
		echo "***   3. make adopt-ci-objects        # no RUN= needed; finds the run"; \
		echo "***   4. commit the objects CI produced"; \
		echo "***"; \
		echo "*** make generate-container previews what CI will produce, without the"; \
		echo "*** push. Useful, and not authoritative: it reproduces CI only for the"; \
		echo "*** command lines committed today, so treat a match as encouraging and"; \
		echo "*** a mismatch as inconclusive rather than as breakage."; \
		echo "***"; \
		echo "*** clang here: $$(clang --version 2>/dev/null | head -1)"; \
		echo "***"; \
		echo "*** To discard what this machine just produced:"; \
		echo "***   git checkout HEAD -- $(GENERATED_GLOBS)"; \
		echo "*** Deliberately NOT done for you: an automatic revert is the same"; \
		echo "*** silent hand-revert in a different costume, and it would destroy a"; \
		echo "*** set of objects you may have just adopted from CI."; \
		exit 1; \
	fi

# adopt-ci-objects: replace the committed generated files with the ones CI
# produced, from the artifact the Build job uploads on failure. Issue #117.
#
# This exists so the correct path is a command rather than a chore. A chore is
# what decays into a hand-revert.
.PHONY: adopt-ci-objects
adopt-ci-objects:
	@run="$(RUN)"; \
	if [ -z "$$run" ]; then \
		branch=$$(git rev-parse --abbrev-ref HEAD); \
		run=$$(gh run list --branch "$$branch" --limit 10 \
			--json databaseId,conclusion \
			--jq '[.[] | select(.conclusion=="failure")][0].databaseId' 2>/dev/null); \
		if [ -z "$$run" ] || [ "$$run" = "null" ]; then \
			echo "*** no failed run found on branch $$branch."; \
			echo "*** The objects are uploaded by the Build job's if: failure() step, so"; \
			echo "*** there is nothing to adopt until a run has failed the verify step."; \
			echo "*** Push the source change first, or pass RUN=<id> explicitly."; \
			exit 1; \
		fi; \
		echo "*** adopting from the most recent failed run on $$branch: $$run"; \
	fi; \
	tmp=$$(mktemp -d); \
	if ! gh run download "$$run" -n regenerated-objects-amd64 -D "$$tmp"; then \
		echo "*** could not download regenerated-objects-amd64 from run $$run"; \
		echo "*** the artifact is uploaded by the Build job's if: failure() step"; \
		rm -rf "$$tmp"; exit 1; \
	fi; \
	n=0; \
	for f in $$(git ls-files $(GENERATED_GLOBS)); do \
		if [ -f "$$tmp/$$f" ] && ! cmp -s "$$tmp/$$f" "$$f"; then \
			cp "$$tmp/$$f" "$$f"; echo "  adopted $$f"; n=$$((n+1)); \
		fi; \
	done; \
	rm -rf "$$tmp"; \
	echo "*** adopted $$n object(s) from run $$run; review with git diff --stat before committing"

# Regeneration must not change the committed objects. Issue #87.
#
# This is the same check CI runs, kept here so it can be run locally. A failure
# names the files and prints their sizes: same size with differing bytes is
# BTF type-ordering rather than a real code change, which is the distinction
# that decides whether the diff is a genuine regeneration or issue #117.
.PHONY: generate-check
generate-check: generate
	@if git diff --quiet -- $(GENERATED_GLOBS); then \
		echo "✓ generated objects match the committed ones"; \
	else \
		echo "*** go generate changed committed files:"; \
		git diff --stat -- $(GENERATED_GLOBS); \
		git diff --name-only -- $(GENERATED_GLOBS) | while read -r f; do \
			printf '    %s committed=%s regenerated=%s\n' "$$f" \
				"$$(git show HEAD:"$$f" | wc -c)" "$$(wc -c < "$$f")"; \
		done; \
		echo "*** clang: $$(clang --version | head -1)"; \
		exit 1; \
	fi

.PHONY: test-workloads
test-workloads:
	cd test/workloads/go && go build -o cpu_bound cpu_bound.go
	cd test/workloads/go && go build -o io_bound io_bound.go
	@if command -v cargo >/dev/null 2>&1; then \
		(cd test/workloads/rust && cargo build --release); \
		(cd test/workloads/rust/probe && cargo build --release); \
	else \
		echo "Rust/Cargo not found, skipping Rust workload"; \
	fi
	chmod +x test/workloads/python/*.py

.PHONY: test-unit
# Deliberately NOT depending on `generate`. Issue #87.
#
# It used to, which meant running the unit tests silently rewrote the committed
# eBPF objects with whatever clang happened to be installed — so drift entered
# the tree without anyone running `make generate` on purpose, and the person
# who introduced it had no reason to look. Tests now run against the committed
# objects, which is what `go build` and every user get. `make generate-check`
# is what says those objects are current.
test-unit:
	LD_LIBRARY_PATH="$(abspath $(LIBBLAZESYM_SRC)/target/release):$$LD_LIBRARY_PATH" \
	CGO_CFLAGS="-I /usr/include/bpf -I /usr/include/pcap -I $(LIBBLAZESYM_INC)" \
	CGO_LDFLAGS="-L$(abspath $(LIBBLAZESYM_SRC)/target/release) -Wl,-Bstatic -lblazesym_c -Wl,-Bdynamic" \
	go test -v ./cpu/... ./profile/... ./offcpu/... ./unwind/...

.PHONY: test-integration
test-integration: build test-workloads
	cd test && LD_LIBRARY_PATH="$(abspath $(LIBBLAZESYM_SRC)/target/release):$$LD_LIBRARY_PATH" \
		CGO_CFLAGS="-I /usr/include/bpf -I /usr/include/pcap -I$(LIBBLAZESYM_INC)" \
		CGO_LDFLAGS="-L$(abspath $(LIBBLAZESYM_SRC)/target/release) -Wl,-Bstatic -lblazesym_c -Wl,-Bdynamic" \
		bash run_tests.sh

.PHONY: test
test: test-unit test-integration

# TLA+ models of concurrent protocols, checked with TLC. The jar is pinned by
# version and sha256; java 11+ is the only other requirement.
TLA_VERSION := 1.7.4
TLA_SHA256 := 936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
TLA_JAR := .build/tla/tla2tools-$(TLA_VERSION).jar
TLA_MODELS := $(wildcard formal/tla/*.cfg)

$(TLA_JAR):
	mkdir -p $(dir $@)
	curl -sSLf -o $@.tmp https://github.com/tlaplus/tlaplus/releases/download/v$(TLA_VERSION)/tla2tools.jar
	echo "$(TLA_SHA256)  $@.tmp" | sha256sum -c -
	mv $@.tmp $@

.PHONY: tla
tla: $(TLA_JAR)
	@for cfg in $(TLA_MODELS); do \
		spec=$${cfg%.cfg}.tla; \
		echo "== TLC $$spec ($$cfg)"; \
		java -XX:+UseParallelGC -cp $(abspath $(TLA_JAR)) tlc2.TLC -workers auto \
			-metadir $(abspath .build/tla/states) -config $$cfg $$spec || exit 1; \
	done

.PHONY: clean
clean:
	rm -f perf-agent
	rm -f profile.pb.gz offcpu.pb.gz
	rm -f test/workloads/go/cpu_bound test/workloads/go/io_bound
	rm -rf test/workloads/rust/target
	rm -f /tmp/perf-agent-test-*.dat

.PHONY: bench-corpus bench-build bench-scenarios

bench-corpus:
	GOTOOLCHAIN=auto go test -bench=. -benchmem -run=^$$ ./unwind/ehcompile/...

bench-build:
	CGO_CFLAGS="-I /usr/include/bpf -I /usr/include/pcap -I $(LIBBLAZESYM_INC)" \
		CGO_LDFLAGS="-L$(abspath $(LIBBLAZESYM_SRC)/target/release) -Wl,-rpath,$(abspath $(LIBBLAZESYM_SRC)/target/release) -lblazesym_c" \
		GOTOOLCHAIN=auto go build -o bench/cmd/scenario/scenario ./bench/cmd/scenario
	GOTOOLCHAIN=auto go build -o bench/cmd/report/report ./bench/cmd/report

bench-scenarios: bench-build test-workloads
	@if ! getcap ./bench/cmd/scenario/scenario | grep -q cap_perfmon; then \
		echo "*** scenario binary missing caps; run: sudo setcap cap_perfmon,cap_bpf,cap_sys_admin,cap_sys_ptrace,cap_checkpoint_restore+ep ./bench/cmd/scenario/scenario"; \
		exit 1; \
	fi
	./bench/cmd/scenario/scenario --scenario pid-large --runs 5 --out bench-pid-large.json
	./bench/cmd/scenario/scenario --scenario system-wide-mixed --processes 30 --runs 5 --out bench-system-wide-mixed.json
	./bench/cmd/report/report --in bench-pid-large.json bench-system-wide-mixed.json > bench-report.md
	@echo "report written to bench-report.md"

# Self-profile scenario: a second perf-agent profiles the first while
# it captures a CPU workload. Catches perf-agent overhead regressions
# AND the v1.2.0-class lockdown bug at PR time (the kernel-resolution
# canary would have surfaced empty kernel-side flames in CI).
# Defaults:
#   --self-duration 10s  --runs 3
#   --cpu-budget 0.10        (perf-agent ≤ 10% of workload CPU)
#   --resolution-budget 0.50 (≥ 50% of kernel locations named)
# Override on the command line if needed.
.PHONY: bench-self
# Note: depends only on bench-build + test-workloads. The perf-agent
# binary is expected to be built AND setcap'd manually beforehand —
# adding `build` as a dep would wipe the file caps every invocation.
bench-self: bench-build test-workloads
	@# The scenario binary doesn't need caps for "self" — it's pure
	@# orchestration. perf-agent subprocesses each carry their own
	@# file caps and need to be capped explicitly.
	@if ! getcap ./perf-agent | grep -q cap_perfmon; then \
		echo "*** perf-agent binary missing caps; run: sudo setcap cap_perfmon,cap_bpf,cap_sys_admin,cap_sys_ptrace,cap_checkpoint_restore+ep ./perf-agent"; \
		exit 1; \
	fi
	@# Budget gates calibrated to catch regressions, not enforce a
	@# specific overhead target on this codebase as-of-today:
	@#   --cpu-budget 1.5 means agent CPU <= 150% of workload CPU.
	@#   --resolution-budget 0.5 means >=50% of kernel locations named.
	@# Tighten as perf-agent gets leaner; loosen on slow CI runners.
	./bench/cmd/scenario/scenario --scenario self --runs 3 --self-duration 10s \
		--cpu-budget 1.5 --resolution-budget 0.5 \
		--out bench-self.json
	@echo "self-profile bench written to bench-self.json"

# GPU PC-sampling overhead (plan Task 12): the marginal cost of Tier B and of
# Tier A at three duty fractions, against the shipping Phase 4 configuration
# with PC sampling off. Needs an NVIDIA GPU, the CUPTI adapter and the
# concurrent CUDA workload; reports BENCH_SKIPPED and exits 0 without any of
# them.
#
# The capability set is gpuprobe's own and is SMALLER than the one
# bench-scenarios needs. cap_sys_admin is deliberately not in it.
#
# Exit codes: 0 when the measurement completed (whatever the verdict — an
# honest TIER_A_UNSHIPPABLE is a successful run of this benchmark), 3 when an
# arm could not prove it ran in the mode it claims, in which case the numbers
# are not a tier decision and must not be recorded as one.
.PHONY: bench-gpu-pc-overhead
bench-gpu-pc-overhead: bench-build
	@$(MAKE) -C shim nvidia nvidia-concurrent
	@if ! getcap ./bench/cmd/scenario/scenario | grep -q cap_bpf; then \
		echo "*** scenario binary missing caps; run: sudo setcap cap_bpf,cap_perfmon,cap_checkpoint_restore+ep ./bench/cmd/scenario/scenario"; \
		exit 1; \
	fi
	./bench/cmd/scenario/scenario --scenario gpu-pc-overhead --runs 5 \
		--out bench-gpu-pc-overhead.json
	@echo "gpu pc-sampling overhead written to bench-gpu-pc-overhead.json"
