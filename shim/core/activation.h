// Grant-mode activation: ask the agent for permission before loading CUPTI.
//
// # Why
//
// Every CUDA worker that inherits CUDA_INJECTION64_PATH initialises its own
// CUPTI, and an active worker costs tens of MiB of host memory, GPU memory,
// and agent work. An operator who caps how many workers are profiled needs
// the dormant ones to cost nothing, and a worker can only be dormant if it
// never loads CUPTI at all: neither a late wake nor a sleep through
// cuptiFinalize gives the memory back.
//
// # The protocol
//
// PERFAGENT_GPU_ACTIVATION selects the mode:
//
//   always (or unset)  today's init, byte for byte. Nothing here runs.
//   grant              ask first; load CUPTI only on an explicit 'G'.
//   anything else      grant, and the log says the value was unrecognised:
//                      under a requested cap, the safe reading is "ask".
//
// The grant endpoint is an abstract AF_UNIX stream socket named, like the
// enroll rendezvous, from this image's own device and inode:
//
//   \0perfagent-gpu-grant.v1.<dev_major>.<dev_minor>.<inode>
//
// The client speaks first, with exactly kGrantRequest, and waits for one
// byte. Only 'G' continues. Every other outcome - 'D', no listener, a
// timeout, EOF, an unknown byte, an error - leaves the worker dormant for
// life, which is never worse than today for an operator who asked for a cap.
//
// The grant wait and the enroll wait that follows a 'G' share ONE Deadline,
// so the application is held in its own initialisation for at most the one
// configured budget (PERFAGENT_GPU_ENROLL_TIMEOUT_MS, default 2000 ms). A
// budget of 0 therefore makes every grant-mode worker dormant.
#ifndef PERFAGENT_ACTIVATION_H
#define PERFAGENT_ACTIVATION_H

#include <cstddef>

#include "deadline.h"

namespace perfagent {

enum ActivationMode { kActivationAlways, kActivationGrant };

// The mode for an environment value. nullptr, "" and "always" are always;
// "grant" is grant; anything else is grant with *unrecognised set.
ActivationMode activation_mode(const char *value, bool *unrecognised);

enum GrantResult {
    kGrantGranted,     // 'G': load CUPTI and run today's init
    kGrantDenied,      // 'D' or any other byte: dormant for life
    kGrantNoListener,  // nobody bound the address: dormant for life
    kGrantTimeout,     // the budget ran out: dormant for life
    kGrantError,       // EOF, a socket error, or no name: dormant for life
};

// A stable short name for logs. Never null.
const char *grant_result_name(GrantResult r);

// The request: "GRANT1", the protocol version 0x01, then the intent 'A'
// (activate). Eight bytes, sent in one write.
extern const unsigned char kGrantRequest[8];

// Builds the grant endpoint name (without the leading NUL) for the mapping
// that contains `addr`, reading `maps_path` in the /proc/<pid>/maps format.
bool grant_name_from_maps(const char *maps_path, unsigned long addr, char *out,
                          size_t outsz);

// Connects to `name`, sends kGrantRequest and waits for the reply, all within
// `dl`. Signals cannot extend the wait.
GrantResult grant_request(const char *name, const Deadline &dl);

// The whole request for the image this function is linked into: derive the
// name from our own mapping, then grant_request. A name that cannot be
// derived is kGrantError.
GrantResult grant_with_consumer(const Deadline &dl);

}  // namespace perfagent

#endif
