# Targets:
#   all         libperfagent-gpu-core.a
#   test        fast unit tests: batch, clock, drain, and the C11 ABI header
#   test-tsan   the concurrency case under ThreadSanitizer (clang++ only)
#   check-cupti-guard  issue #99: proves an unguarded CUPTI call site does not
#                   compile (needs the CUDA toolkit; a prerequisite of `nvidia`)
#   nvidia      libperfagent-gpu-nvidia.so, the CUPTI adapter (needs the CUDA toolkit)
#   nvidia-workload  the CUDA test workload the adapter is proven against
#   nvidia-concurrent the CONCURRENT CUDA workload the PC-sampling overhead
#                   benchmark is measured against (bench/ scenario gpu-pc-overhead)
#   clean
CXX ?= c++
CC ?= cc
# GCC's TSan runtime is not installed on the reference machine; clang++ is the
# one that links -fsanitize=thread here.
TSAN_CXX ?= clang++
# The two values that differ per architecture, defined ONCE.
#
# They were previously spelled out in four places -- CXXFLAGS here,
# nvidia-portable below, and twice inline in .github/workflows/ci.yml -- each
# hardcoding x86. Divergence between those copies is invisible until a shim is
# built with the wrong TLS dialect and fails to dlopen, which is exactly the
# failure #121 was: an unloadable artifact that passed every check.
#
# TLS_DIALECT selects TRADITIONAL TLS over TLS-descriptors. The two
# architectures name the same choice differently and the values are not
# interchangeable -- g++ rejects the other one outright, which is how the
# arm64 image build failed the first time it ran.
#
# CUDA_TARGET is NVIDIA's own directory name, which matches neither uname nor
# Debian's arch: x86_64-linux, and sbsa-linux for server-class ARM (the
# Grace/Graviton tree, not Jetson's aarch64-linux).
BUILD_ARCH := $(shell uname -m)
ifeq ($(BUILD_ARCH),x86_64)
  TLS_DIALECT ?= gnu
  CUDA_TARGET ?= x86_64-linux
else ifeq ($(BUILD_ARCH),aarch64)
  TLS_DIALECT ?= trad
  CUDA_TARGET ?= sbsa-linux
else
  $(error no TLS dialect or CUDA target directory known for $(BUILD_ARCH))
endif

# -mtls-dialect on EVERY build, not only the portable one.
#
# It removes GLIBC_ABI_GNU2_TLS, a marker satisfied only by glibc 2.42 however
# low the numeric requirements are. It is not a GCC default -- it is a distro
# configure choice, and Fedora makes the opposite one, which is precisely how
# an unloadable shim was produced and shipped from a Fedora workstation while
# passing every check on an Ubuntu runner.
#
# Applying it here rather than only in nvidia-portable removes that divergence:
# the local build now carries the same TLS dialect as the artifact, so a
# developer's shim behaves like the shipped one instead of differing in the one
# property that made the shipped one fail.
CXXFLAGS ?= -std=c++17 -O2 -Wall -Wextra -fPIC -fvisibility=hidden -mtls-dialect=$(TLS_DIALECT) -I core

# The CUDA toolkit is not a build dependency of perf-agent: only the `nvidia`
# targets need it, and they are not reachable from `all` or `test`.
CUDA_HOME ?= /usr/local/cuda-13.3
CUDA_INC := $(CUDA_HOME)/targets/$(CUDA_TARGET)/include
CUDA_LIB := $(CUDA_HOME)/targets/$(CUDA_TARGET)/lib
NVCC ?= $(CUDA_HOME)/bin/nvcc
# sm_86 is the RTX 3090 this adapter was proven on.
CUDA_ARCH ?= sm_86

CORE_SRC := core/activation.cc core/batch.cc core/clock.cc core/cubin.cc core/cubinqueue.cc core/drain.cc core/enroll.cc core/sampler.cc
CORE_OBJ := $(CORE_SRC:.cc=.o)

.PHONY: all test test-tsan check-cubin-defer check-cupti-guard check-grant-dormant nvidia nvidia-workload nvidia-concurrent clean
all: libperfagent-gpu-core.a

libperfagent-gpu-core.a: $(CORE_OBJ)
	ar rcs $@ $^

%.o: %.cc
	$(CXX) $(CXXFLAGS) -c $< -o $@

perfagent-gpu-stub: stub/stub.cc $(CORE_SRC)
	$(CXX) $(CXXFLAGS) -pthread -I core -o $@ stub/stub.cc $(CORE_SRC)

libperfagent-gpu-stub.so: stub/stub.cc $(CORE_SRC)
	$(CXX) $(CXXFLAGS) -pthread -I core -shared -o $@ stub/stub.cc $(CORE_SRC)

# The frame-pointer-less producer: the same records as perfagent-gpu-stub,
# reached through two frames with no FP link, so the consumer's walk has to
# cross FP-less frames exactly as it does in a CUDA process. gate_test.go
# drives this, not perfagent-gpu-stub, because the plain stub's stack is one
# a frame-pointer walk can follow -- a gate driven by it passes whether or not
# the DWARF walker works.
#
# The per-file flags ARE the test, not tidiness:
#   stub/fpless_bridge.cc   -fomit-frame-pointer      the FP-less frames
#   stub/fpless_main.cc     -fno-omit-frame-pointer   the frame the walk must
#                                                     reach across them
#   stub/stub.cc            -fno-omit-frame-pointer   the frame the probe
#                                                     fires in; its FP link is
#                                                     the walk's first step
# -fasynchronous-unwind-tables is explicit rather than left to the x86-64
# psABI default: .eh_frame is the ONLY way the walker can cross an FP-less
# frame, so a toolchain that quietly dropped it would turn this producer into
# one that proves nothing. -g is for the gate's by-name assertions.
#
# `make check-fpless` proves the flags took effect instead of assuming it.
perfagent-gpu-fpless: stub/fpless_bridge.cc stub/fpless_main.cc stub/stub.cc $(CORE_SRC)
	$(CXX) $(CXXFLAGS) -g -pthread -I core -fomit-frame-pointer \
		-fasynchronous-unwind-tables -c stub/fpless_bridge.cc -o stub/fpless_bridge.o
	$(CXX) $(CXXFLAGS) -g -pthread -I core -fno-omit-frame-pointer \
		-fasynchronous-unwind-tables -c stub/fpless_main.cc -o stub/fpless_main.o
	$(CXX) $(CXXFLAGS) -g -pthread -I core -fno-omit-frame-pointer \
		-fasynchronous-unwind-tables -DPERFAGENT_STUB_NO_MAIN \
		-c stub/stub.cc -o stub/fpless_stub.o
	$(CXX) $(CXXFLAGS) -g -pthread -fno-omit-frame-pointer -o $@ \
		stub/fpless_bridge.o stub/fpless_main.o stub/fpless_stub.o $(CORE_SRC)

# Fails the BUILD rather than the gate if the toolchain did not do what the
# flags asked. Three separate things are checked, because three separate
# things would each silently turn the gate green while proving nothing:
#
#   1. The two bridge functions must not open with `push %rbp; mov %rsp,%rbp`.
#      Fedora ships -fno-omit-frame-pointer in its RPM build flags, so a
#      toolchain that re-enables frame pointers is a real failure mode here,
#      not a theoretical one. With frame pointers they are followable by the
#      walker this phase replaces.
#   2. They must not WRITE %rbp at all. -fomit-frame-pointer frees rbp as a
#      general-purpose register; if either function used it, perfagent_stub_run
#      would save that garbage in its prologue and the walk would die at its
#      first FP step, never reaching an FP-less frame and never taking the
#      DWARF path.
#   3. perfagent_stub_run must KEEP its frame pointer, since the walk's first
#      step is an FP step out of its frame.
# The prologue check-fpless looks for is architecture-specific: x86-64
# establishes a frame pointer with `mov %rsp,%rbp`, AAPCS64 with `mov x29, sp`
# after `stp x29, x30, [sp, #-N]!`.
#
# Hard-coding the x86-64 spelling made checks 1 and 2 pass VACUOUSLY on
# aarch64 - they look for the ABSENCE of an x86 pattern, which is always
# absent there - while check 3 failed on a function that does have a frame
# pointer. Nothing noticed, because no CI job ran the GPU pipeline gate on
# either architecture until #183 added the step.
#
# uname -m rather than the ELF header: the shim is built natively per
# architecture (under QEMU for the container images, where uname still reports
# the emulated arch), so the host and the artifact always agree here.
FPLESS_ARCH := $(shell uname -m)
ifeq ($(FPLESS_ARCH),aarch64)
  FP_ESTABLISH := mov[[:space:]]+x29,[[:space:]]*sp|stp[[:space:]]+x29,[[:space:]]*x30
  FP_TOUCH     := x29
  FP_REGNAME   := x29
else
  FP_ESTABLISH := mov[[:space:]]+%rsp,%rbp
  FP_TOUCH     := ,%rbp|%rbp,|pop[[:space:]]+%rbp|push[[:space:]]+%rbp
  FP_REGNAME   := %rbp
endif

.PHONY: check-fpless
check-fpless: perfagent-gpu-fpless libperfagent-gpu-fpless.so
	@rc=0; for img in perfagent-gpu-fpless libperfagent-gpu-fpless.so; do \
	 echo "== $$img"; \
	 for fn in perfagent_fpless_bridge perfagent_fpless_caller; do \
	  objdump -d --no-show-raw-insn $$img \
	    | awk -v f="<$$fn>:" 'index($$0,f){g=1;next} g&&/^$$/{exit} g' > /tmp/fpless_$$fn.asm; \
	  if [ ! -s /tmp/fpless_$$fn.asm ]; then echo "$$img: $$fn: not found in the binary"; rc=1; continue; fi; \
	  if grep -qE '$(FP_ESTABLISH)' /tmp/fpless_$$fn.asm; then \
	    echo "$$fn: establishes a frame pointer; -fomit-frame-pointer did not take"; rc=1; fi; \
	  if grep -qE '$(FP_TOUCH)' /tmp/fpless_$$fn.asm; then \
	    echo "$$fn: touches $(FP_REGNAME); the FP chain into perfagent_stub_run would be poisoned"; \
	    grep -nE '$(FP_TOUCH)' /tmp/fpless_$$fn.asm; rc=1; fi; \
	  echo "$$img: $$fn: no frame pointer, $(FP_REGNAME) untouched"; \
	 done; \
	 objdump -d --no-show-raw-insn $$img \
	   | awk 'index($$0,"<perfagent_stub_run>:"){g=1;next} g&&/^$$/{exit} g' | head -10 > /tmp/fpless_stubrun.asm; \
	 grep -qE '$(FP_ESTABLISH)' /tmp/fpless_stubrun.asm || { \
	   echo "$$img: perfagent_stub_run: no frame pointer; the walk's first FP step would fail"; rc=1; }; \
	 readelf -S $$img | grep -q '\.eh_frame' || { \
	   echo "$$img: no .eh_frame: the DWARF walker has nothing to read"; rc=1; }; \
	done; \
	[ $$rc -eq 0 ] && echo "check-fpless: OK"; exit $$rc

# The CUDA shape without CUDA: a host that DLOPENS the producer .so instead of
# being it. stub/dlopen_host.cc explains why the gate needs this as well as
# perfagent-gpu-fpless -- an exec'd producer cannot exercise the kernel path on
# which issue #49's first fix silently did nothing.
#
# -fno-omit-frame-pointer and -g on both halves: the walk has to cross from the
# producer .so into the host executable for the #39 attribution guard to pass,
# which is the same boundary the CUDA run crosses and the plain stub has no
# equivalent of.
# The producer .so the dlopen host loads, with FP-LESS frames between the probe
# and the host's main -- the CUDA shape, and the reason this is a separate .so
# from libperfagent-gpu-stub.so.
#
# The first version of the dlopen gate loaded libperfagent-gpu-stub.so, which is
# built with frame pointers throughout, and reported dwarf=0 fp-only=63 with
# no-tables=0: the tables were installed and NO walk ever needed them. That is
# legitimate for that producer -- walk_step only sets WALKER_FLAG_DWARF_USED for
# a frame it classified FP_LESS -- but it means the gate proved the rendezvous
# fired and proved nothing about the DWARF unwinding the rendezvous exists to
# feed. A real CUDA stack crosses libcupti and libcudart, which have no frame
# pointers; this .so reproduces that with stub/fpless_bridge.cc.
#
#   host main                 frame pointer      <- the walk must reach here
#   perfagent_fpless_caller   NO frame pointer      DWARF only
#   perfagent_fpless_bridge   NO frame pointer      DWARF only
#   perfagent_stub_run        frame pointer      <- the probe fires here
#
# check-fpless proves the toolchain actually omitted those frame pointers, for
# this .so as well as for the executable.
libperfagent-gpu-fpless.so: stub/fpless_bridge.cc stub/stub.cc $(CORE_SRC)
	$(CXX) $(CXXFLAGS) -g -pthread -I core -fomit-frame-pointer \
		-fasynchronous-unwind-tables -c stub/fpless_bridge.cc -o stub/so_fpless_bridge.o
	$(CXX) $(CXXFLAGS) -g -pthread -I core -fno-omit-frame-pointer \
		-fasynchronous-unwind-tables -DPERFAGENT_STUB_NO_MAIN \
		-c stub/stub.cc -o stub/so_fpless_stub.o
	$(CXX) $(CXXFLAGS) -g -pthread -fno-omit-frame-pointer -shared -o $@ \
		stub/so_fpless_bridge.o stub/so_fpless_stub.o $(CORE_SRC)

# Grant-mode dormancy on the real CUPTI adapter, without a GPU: a worker the
# agent did not grant returns from InitializeInjection before CUPTI loads, so
# libcupti is never mapped. Needs only the CUDA headers, like the adapter.
perfagent-gpu-grant-host: stub/grant_host.cc
	$(CXX) $(CXXFLAGS) -o $@ stub/grant_host.cc -ldl

check-grant-dormant: libperfagent-gpu-nvidia.so perfagent-gpu-grant-host
	PERFAGENT_GPU_ACTIVATION=grant ./perfagent-gpu-grant-host ./libperfagent-gpu-nvidia.so --serve=none --expect=no-listener
	PERFAGENT_GPU_ACTIVATION=grant ./perfagent-gpu-grant-host ./libperfagent-gpu-nvidia.so --serve=D --expect=denied
	PERFAGENT_GPU_ACTIVATION=grant PERFAGENT_GPU_ENROLL_TIMEOUT_MS=300 ./perfagent-gpu-grant-host ./libperfagent-gpu-nvidia.so --serve=silent --expect=timeout
	env -u PERFAGENT_GPU_ACTIVATION ./perfagent-gpu-grant-host ./libperfagent-gpu-nvidia.so --serve=none --expect=n/a

perfagent-gpu-dlopen-host: stub/dlopen_host.cc
	$(CXX) $(CXXFLAGS) -g -fno-omit-frame-pointer -fasynchronous-unwind-tables \
		-o $@ stub/dlopen_host.cc -ldl

libperfagent-gpu-stub.so: CXXFLAGS += -g -fno-omit-frame-pointer -fasynchronous-unwind-tables

# The CUPTI adapter. The CUDA driver dlopens this through CUDA_INJECTION64_PATH
# into a process that links no CUPTI of its own, so the rpath is load-bearing:
# libcupti.so is not on the default loader path and the injected process has no
# reason to have it there.
#
# -fvisibility=hidden comes from CXXFLAGS and is what keeps core/ from leaking
# symbols into somebody else's address space; InitializeInjection carries an
# explicit default-visibility attribute to survive it (see cupti_adapter.cc).
# The portable build: what a release ships.
#
# The ordinary `nvidia' target builds against whatever toolchain this machine
# has, which is correct for local work and wrong for anything injected into
# someone else's process. Measured, the local build required glibc 2.42 and
# failed to dlopen on Ubuntu 22.04, 24.04 and 25.04 -- essentially every
# PyTorch image -- while loading perfectly here, which is why nothing caught
# it. See issue #121.
#
# Built in a container with an old glibc, because the floor is set by the
# oldest symbol the linker is willing to reference and there is no flag that
# lowers it after the fact: __isoc23_* comes from g++ predefining _GNU_SOURCE
# unconditionally, reproduced across every C++ std mode, so the baseline has
# to BE old. ubuntu:22.04 gives glibc 2.35 and takes the requirement to 2.34.
#
# -mtls-dialect=gnu removes GLIBC_ABI_GNU2_TLS, which is a marker rather than
# a version: it is satisfied only by glibc 2.42 however low the numeric
# requirements are, and it was the actual cause of the load failures. It is
# not a GCC default; it is a distro configure choice that Fedora makes.
#
# -static-libstdc++ -static-libgcc make the shim immune to the TARGET's C++
# runtime, which matters because conda and PyTorch ship their own, older one.
# Safe only alongside the visibility discipline already in CXXFLAGS and
# nvidia/export.map: without those, static linking leaks ~200 std:: symbols
# into the dynamic table where they are preemptible against the host's.
PORTABLE_IMAGE ?= ubuntu:22.04
PORTABLE_GLIBC ?= 2.34

# CONTAINER, because CI has docker and a workstation has podman, and the one
# thing that must NOT differ between them is the compile command below. Before
# this, CI carried its own copy of that command -- which is how it came to
# hardcode a TLS dialect that does not exist on aarch64.
CONTAINER ?= podman

nvidia-portable: check-cupti-guard
	$(CONTAINER) run --rm --security-opt label=disable \
		-v $(CURDIR)/..:/src:ro -v $(CUDA_HOME):/cuda:ro -v $(CURDIR):/out \
		$(PORTABLE_IMAGE) sh -c '\
		  export DEBIAN_FRONTEND=noninteractive; \
		  apt-get update -qq >/dev/null 2>&1 && apt-get install -y -qq g++ >/dev/null 2>&1; \
		  cd /src/shim && \
		  g++ -std=c++17 -O2 -Wall -Wextra -fPIC -fvisibility=hidden \
		      -mtls-dialect=$(TLS_DIALECT) -pthread -I core -I /cuda/targets/$(CUDA_TARGET)/include \
		      -shared -o /out/libperfagent-gpu-nvidia.portable.so \
		      nvidia/cupti_adapter.cc $(CORE_SRC) \
		      -Wl,--version-script=nvidia/export.map \
		      -Wl,-soname,libperfagent-gpu-nvidia.so.1 \
		      -static-libstdc++ -static-libgcc -Wl,--exclude-libs,ALL'
	@echo "checking the portable shim:"
	@./elfgate.sh libperfagent-gpu-nvidia.portable.so $(PORTABLE_GLIBC)

# The gate on its own, for the shim built however the caller built it.
elfgate: libperfagent-gpu-nvidia.so
	@./elfgate.sh $< $(PORTABLE_GLIBC)

nvidia: check-cupti-guard libperfagent-gpu-nvidia.so
# Makefile is a prerequisite on purpose: the flags live here, and without it a
# change to CXXFLAGS leaves a stale .so that looks rebuilt. That just produced
# a wrong reading -- the gate reported GLIBC_ABI_GNU2_TLS still present after
# the flag that removes it had been added.
libperfagent-gpu-nvidia.so: nvidia/cupti_adapter.cc nvidia/export.map $(CORE_SRC) Makefile
	$(CXX) $(CXXFLAGS) -pthread -I core -I $(CUDA_INC) -shared -o $@ \
		nvidia/cupti_adapter.cc $(CORE_SRC) \
		-Wl,--version-script=nvidia/export.map
	@# No -lcupti: cupti_dyn.h resolves it at runtime, so only the HEADERS
	@# are needed to build. That is what lets CI build the shim at all --
	@# the runners have no CUDA toolkit library, and without this there was
	@# no way to gate or ship it (issue #121).

# Not stripped, and built with -g: a sampled launch's CPU stack is symbolized
# against this binary's own symbols, so a stripped workload would prove the
# pipeline runs and name nothing in it.
nvidia-workload: nvidia/testdata/cuda_workload
nvidia/testdata/cuda_workload: nvidia/testdata/cuda_workload.cu
	$(NVCC) -O2 -g -lineinfo -arch=$(CUDA_ARCH) \
		-Xcompiler -fno-omit-frame-pointer -Xcompiler -rdynamic -o $@ $<

# The concurrent workload the PC-sampling overhead benchmark measures against.
# Same flags as cuda_workload for the same reasons (-lineinfo so a PC sample
# taken during a burst resolves to a line of it; -g and -rdynamic so a sampled
# launch's CPU stack names the submitting function; not stripped).
#
# It is a SECOND workload rather than a change to cuda_workload.cu because the
# two answer different questions: cuda_workload is the serial fixture the
# adapter, the join and the source resolution are proven against and the
# hardware gate asserts against ITS source lines, while a serialization
# measurement needs concurrency to destroy. See the header of the .cu.
nvidia-concurrent: nvidia/testdata/cuda_concurrent
nvidia/testdata/cuda_concurrent: nvidia/testdata/cuda_concurrent.cu
	$(NVCC) -O2 -g -lineinfo -arch=$(CUDA_ARCH) \
		-Xcompiler -fno-omit-frame-pointer -Xcompiler -rdynamic -o $@ $<

# Issue #214's reproducer: two threads loading, launching and unloading a
# module in a loop. The kernel is a cubin of its own so the host program can
# load it as often as it likes. -lcuda because it is a driver-API program.
nvidia-unload: nvidia/testdata/cuda_unload nvidia/testdata/cuda_unload_kernel.cubin
nvidia/testdata/cuda_unload: nvidia/testdata/cuda_unload.cu
	$(NVCC) -O2 -g -arch=$(CUDA_ARCH) -o $@ $< -lcuda
nvidia/testdata/cuda_unload_kernel.cubin: nvidia/testdata/cuda_unload_kernel.cu
	$(NVCC) -cubin -arch=$(CUDA_ARCH) -o $@ $<

# Hardware only: needs a GPU and CUPTI, so it is not part of `test` or CI.
#
# Runs the reproducer under the adapter in both PC tiers, three times each,
# and fails on a hang (timeout), on a failed exit, on any unload that was not
# drained, and on any activity flush made under the CUPTI guard. Before the
# fix, continuous hung every run. SIGTERM only: a CUDA process is never sent
# SIGKILL from here, because that can leave the GPU needing a reset.
UNLOAD_ITERS ?= 500
UNLOAD_RUNS ?= 3
UNLOAD_TIMEOUT ?= 60
.PHONY: check-nvidia-unload
check-nvidia-unload: libperfagent-gpu-nvidia.so nvidia-unload
	@set -e; log=$$(mktemp /tmp/perfagent-unload.XXXXXX); \
	want=$$(( 2 * $(UNLOAD_ITERS) )); \
	for tier in continuous serialized; do \
	  for run in $$(seq 1 $(UNLOAD_RUNS)); do \
	    : > $$log; \
	    if ! CUDA_INJECTION64_PATH=$(CURDIR)/libperfagent-gpu-nvidia.so \
	        PERFAGENT_GPU_PC_SAMPLING=$$tier PERFAGENT_GPU_LOG=$$log \
	        timeout -s TERM $(UNLOAD_TIMEOUT) nvidia/testdata/cuda_unload \
	        nvidia/testdata/cuda_unload_kernel.cubin $(UNLOAD_ITERS) >/dev/null; then \
	      echo "check-nvidia-unload: FAIL $$tier run $$run: hung or failed (issue #214)"; \
	      grep -h 'cupti_\|drains_unload' $$log || true; exit 1; \
	    fi; \
	    grep -q ' cupti_flush_under_guard=0 ' $$log || { \
	      echo "check-nvidia-unload: FAIL $$tier run $$run: activity flush made under the guard"; exit 1; }; \
	    grep -q " module_unload_drains=$$want " $$log || { \
	      echo "check-nvidia-unload: FAIL $$tier run $$run: want module_unload_drains=$$want"; \
	      grep -ho 'module_unload_drains=[0-9]*' $$log; exit 1; }; \
	    echo "check-nvidia-unload: $$tier run $$run ok"; \
	  done; \
	done; rm -f $$log

# Task 5's structural assertion, run as a BUILD step rather than asserted in a
# comment: the copy of a cubin must happen inside the vendor callback, so no
# deferral may sit between callback entry and the memcpy. core/cubinqueue.h
# enforces that by shape - CubinView has no copy, no move, no assignment, no
# operator new and NO ACCESSOR FOR ITS POINTER - and this target is the proof
# that the enforcement works, by trying to violate it five ways and requiring
# every one to be rejected by the compiler.
#
# Mode 6 guards the opposite direction (issue #211): capture() takes no CRC
# function, because the CRC is a guarded CUPTI call and the callback can run
# on an application thread holding a driver lock the guard's holder needs.
#
# Mode 0 is the control and it MUST compile. Without it the whole check would
# pass just as happily on a file that fails to build for an unrelated reason -
# a typo, a renamed header - and would then be proving nothing, which is the
# exact shape of the eleven counters this project has shipped reading green at
# the worst possible moment.
#
# 2>/dev/null on the negative arms: the compiler errors ARE the pass, and
# printing five screens of them would bury the one line that matters.
.PHONY: check-cubin-defer
check-cubin-defer: core/cubin_defer_test.cc core/cubinqueue.h
	@$(CXX) -std=c++17 -Wall -Werror -I core -fsyntax-only \
		-DPERFAGENT_CUBIN_DEFER=0 core/cubin_defer_test.cc || { \
	  echo "check-cubin-defer: the COMPLIANT capture does not compile; this check would"; \
	  echo "                   otherwise pass for the wrong reason. Fix core/cubinqueue.h."; \
	  exit 1; }
	@rc=0; for m in 1 2 3 4 5 6; do \
	  if $(CXX) -std=c++17 -Wall -Werror -I core -fsyntax-only \
		-DPERFAGENT_CUBIN_DEFER=$$m core/cubin_defer_test.cc 2>/dev/null; then \
	    echo "check-cubin-defer: mode $$m COMPILED. Modes 1-5: the vendor's pointer can escape"; \
	    echo "                   the callback, so the copy can be deferred past the buffer's"; \
	    echo "                   lifetime and a late reader gets silently WRONG bytes (spec"; \
	    echo "                   6.3 finding 2). Mode 6: the callback can take the CRC, a guarded"; \
	    echo "                   CUPTI call, which deadlocks (issue #211). See mode $$m."; \
	    rc=1; \
	  fi; \
	done; \
	[ $$rc -eq 0 ] && echo "check-cubin-defer: OK - the compliant capture compiles, all 6 violations do not"; \
	exit $$rc

# Issue #99's structural assertion, run as a BUILD step for the same reason
# check-cubin-defer is: the fix's claim is that a CUPTI call site which skips
# the one guard CANNOT BE WRITTEN in the adapter, and a guarantee nobody has
# tried to violate is a claim. nvidia/cupti_guard.h defines a guarded wrapper
# for every CUPTI entry point and then #defines the raw names to identifiers
# that exist nowhere; this target tries five ways round it and requires every
# one to be rejected by the compiler.
#
# It needs the CUDA headers, so it hangs off `nvidia` rather than off `test` --
# `test` runs on machines with no toolkit. Mode 0 is the control and it MUST
# compile: without it the check would pass just as happily on a file that fails
# to build for an unrelated reason, which is the exact shape of the defects
# this project has shipped reading green at the worst possible moment.
#
# 2>/dev/null on the negative arms: the compiler errors ARE the pass.
check-cupti-guard: nvidia/cupti_guard_test.cc nvidia/cupti_guard.h core/callguard.h
	@$(CXX) -std=c++17 -Wall -Werror -I core -I $(CUDA_INC) -fsyntax-only \
		-DPERFAGENT_CUPTI_UNGUARDED=0 nvidia/cupti_guard_test.cc || { \
	  echo "check-cupti-guard: the COMPLIANT call does not compile; this check would"; \
	  echo "                   otherwise pass for the wrong reason. Fix nvidia/cupti_guard.h."; \
	  exit 1; }
	@rc=0; for m in 1 2 3 4 5; do \
	  if $(CXX) -std=c++17 -Wall -Werror -I core -I $(CUDA_INC) -fsyntax-only \
		-DPERFAGENT_CUPTI_UNGUARDED=$$m nvidia/cupti_guard_test.cc 2>/dev/null; then \
	    echo "check-cupti-guard: unguarded mode $$m COMPILED. A CUPTI call site can reach"; \
	    echo "                   the vendor without perfagent::cupti::guard(), which is"; \
	    echo "                   exactly what issue #99 was: two of our threads inside"; \
	    echo "                   CUPTI at once deadlocked the profiled application"; \
	    echo "                   permanently. See nvidia/cupti_guard_test.cc mode $$m."; \
	    rc=1; \
	  fi; \
	done; \
	[ $$rc -eq 0 ] && echo "check-cupti-guard: OK - the guarded call compiles, all 5 unguarded do not"; \
	exit $$rc

# stub/pc_tier_test.cc is the "off means off" assertion, and it is built the
# same way probe_order_test is and for the same reason: it drives the real
# producer (stub/stub.cc with PERFAGENT_STUB_NO_MAIN) and reads its probe fires
# by patching the nops with int3, so it has to be the optimized build the gate
# runs. It asserts NEGATIVELY -- with the tier off, not one of the four
# PC-sampling probes may fire -- with the launch and exec probes trapped as
# controls so an inert producer cannot make it pass.
#
# core/probe_args_test.cc and stub/probe_order_test.cc are the two tests here
# built with -O2, and that is not a detail. probe_args_test checks that the
# record a probe points at has actually been written to memory when the probe
# fires, which only an optimizer can get wrong; at -O0 it cannot fail, so the
# flag is part of the test. probe_order_test drives the real producer
# (stub/stub.cc, with PERFAGENT_STUB_NO_MAIN) and reads the wire ORDER of its
# probe fires by patching their nops with int3 - so it has to be the same
# optimized build the gate runs, not a debug one that the compiler laid out
# differently.
#
# core/usdt_abi_test.c is built with a C compiler on purpose: usdt_abi.h is the
# ABI both the C++ shim and any C vendor adapter include, and its
# _Static_asserts are the test. Compiling it only as C++ leaves the C11 spelling
# unguarded -- which is how the header's validity broke earlier in this branch,
# when a C++ translation unit included it for the first time.
test: check-cubin-defer core/batch_test.cc core/clock_test.cc core/cubin_test.cc core/cubinqueue_test.cc core/drain_test.cc core/pcdrain_test.cc core/burst_test.cc core/callguard_test.cc core/tickplan_test.cc core/pctier_test.cc core/nvperfpin_test.cc core/enroll_test.cc core/activation_test.cc core/health_test.cc core/health.h core/usdt_abi_test.c core/sampler_test.cc core/probe_args_test.cc stub/probe_order_test.cc stub/pc_tier_test.cc stub/stub.cc $(CORE_SRC)
	$(CXX) -std=c++17 -pthread -I core -o /tmp/batch_test core/batch_test.cc core/batch.cc && /tmp/batch_test
	$(CXX) -std=c++17 -I core -o /tmp/clock_test core/clock_test.cc core/clock.cc && /tmp/clock_test
	$(CXX) -std=c++17 -pthread -I core -o /tmp/drain_test core/drain_test.cc core/drain.cc && /tmp/drain_test
	$(CXX) -std=c++17 -pthread -I core -o /tmp/pcdrain_test core/pcdrain_test.cc && /tmp/pcdrain_test
	$(CXX) -std=c++17 -Wall -Werror -pthread -I core -o /tmp/burst_test core/burst_test.cc && /tmp/burst_test
	$(CXX) -std=c++17 -Wall -Werror -pthread -I core -o /tmp/callguard_test core/callguard_test.cc && /tmp/callguard_test
	$(CXX) -std=c++17 -Wall -Werror -pthread -I core -o /tmp/tickplan_test core/tickplan_test.cc && /tmp/tickplan_test
	$(CXX) -std=c++17 -Wall -Werror -I core -o /tmp/pctier_test core/pctier_test.cc && /tmp/pctier_test
	$(CXX) -std=c++17 -Wall -Werror -I core -o /tmp/nvperfpin_test core/nvperfpin_test.cc && /tmp/nvperfpin_test
	$(CXX) -std=c++17 -pthread -I core -o /tmp/enroll_test core/enroll_test.cc core/enroll.cc && /tmp/enroll_test
	$(CXX) -std=c++17 -Wall -Werror -pthread -I core -o /tmp/health_test core/health_test.cc && /tmp/health_test
	$(CXX) -std=c++17 -Wall -Werror -pthread -I core -o /tmp/activation_test core/activation_test.cc core/activation.cc core/enroll.cc && /tmp/activation_test
	$(CXX) -std=c++17 -Wall -Werror -pthread -I core -o /tmp/cubin_test core/cubin_test.cc core/cubin.cc core/enroll.cc && /tmp/cubin_test
	$(CXX) -std=c++17 -Wall -Werror -pthread -I core -o /tmp/cubinqueue_test core/cubinqueue_test.cc core/cubinqueue.cc && /tmp/cubinqueue_test
	$(CC) -std=c11 -Wall -Werror -I core -o /tmp/usdt_abi_test core/usdt_abi_test.c && /tmp/usdt_abi_test
	$(CXX) -std=c++17 -pthread -I core -o /tmp/sampler_test core/sampler_test.cc core/sampler.cc && /tmp/sampler_test
	$(CXX) -std=c++17 -O2 -Wall -Werror -I core -o /tmp/probe_args_test core/probe_args_test.cc && /tmp/probe_args_test
	$(CXX) -std=c++17 -O2 -Wall -Werror -pthread -I core -DPERFAGENT_STUB_NO_MAIN \
		-o /tmp/probe_order_test stub/probe_order_test.cc stub/stub.cc $(CORE_SRC) && /tmp/probe_order_test
	$(CXX) -std=c++17 -O2 -Wall -Werror -pthread -I core -DPERFAGENT_STUB_NO_MAIN \
		-o /tmp/pc_tier_test stub/pc_tier_test.cc stub/stub.cc $(CORE_SRC) && /tmp/pc_tier_test

# Not a prerequisite of `test`: a TSan build is ~10x slower and `test` is the
# fast path. CI runs it as its own step of the shim-tests job. batch_test.cc's concurrent case asserts emitted + dropped == kAdds,
# which passes on most runs even with Batch's mutex deleted -- only the
# sanitizer actually proves the absence of the race. sampler_test.cc's
# concurrent case is the same shape, for Sampler's atomics.
#
# cubinqueue_test.cc belongs here for a third reason: its capture path runs on
# the APPLICATION's thread while drain() runs on the profiler's, and the whole
# design turns on drain() not holding the mutex across an offer. A test that
# only checks the counters passes with the lock held the wrong way round; only
# TSan sees the unsynchronized access if one is ever introduced.
# callguard_test is here for a fourth reason: its mutual-exclusion case
# increments a plain `long` under the guard, which comes out right on most runs
# even with the exclusion removed. Only the sanitizer proves the guard actually
# excludes -- and the guard is the whole of issue #99's fix.
test-tsan: core/health_test.cc core/health.h core/batch_test.cc core/batch.cc core/batch.h core/sampler_test.cc core/sampler.cc core/sampler.h core/cubinqueue_test.cc core/cubinqueue.cc core/cubinqueue.h core/callguard_test.cc core/callguard.h
	$(TSAN_CXX) -std=c++17 -g -O1 -fsanitize=thread -pthread -I core \
		-o /tmp/health_test_tsan core/health_test.cc && /tmp/health_test_tsan
	$(TSAN_CXX) -std=c++17 -g -O1 -fsanitize=thread -pthread -I core \
		-o /tmp/batch_test_tsan core/batch_test.cc core/batch.cc && /tmp/batch_test_tsan
	$(TSAN_CXX) -std=c++17 -g -O1 -fsanitize=thread -pthread -I core \
		-o /tmp/sampler_test_tsan core/sampler_test.cc core/sampler.cc && /tmp/sampler_test_tsan
	$(TSAN_CXX) -std=c++17 -g -O1 -fsanitize=thread -pthread -I core \
		-o /tmp/cubinqueue_test_tsan core/cubinqueue_test.cc core/cubinqueue.cc && /tmp/cubinqueue_test_tsan
	$(TSAN_CXX) -std=c++17 -g -O1 -fsanitize=thread -pthread -I core \
		-o /tmp/callguard_test_tsan core/callguard_test.cc && /tmp/callguard_test_tsan

clean:
	rm -f $(CORE_OBJ) libperfagent-gpu-core.a perfagent-gpu-stub libperfagent-gpu-stub.so \
		perfagent-gpu-dlopen-host libperfagent-gpu-fpless.so \
		stub/so_fpless_bridge.o stub/so_fpless_stub.o \
		perfagent-gpu-fpless stub/fpless_bridge.o stub/fpless_main.o stub/fpless_stub.o \
		libperfagent-gpu-nvidia.so nvidia/testdata/cuda_workload \
		nvidia/testdata/cuda_concurrent nvidia/testdata/cuda_unload \
		nvidia/testdata/cuda_unload_kernel.cubin
