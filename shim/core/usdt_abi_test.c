// usdt_abi.h is the ABI both the C++ shim and any C vendor adapter include.
// Compiling it as C11 keeps that spelling guarded; the _Static_asserts in the
// header are the bulk of the test.
//
// The runtime checks below cover the one thing a static assert cannot: that a
// record written through the struct lands, byte for byte, where the Go
// decoders in internal/gpuabi read it by hard-coded offset. offsetof proves
// the compiler's layout; this proves the *bytes*, including endianness and
// the padding the decoders skip over.
#include "usdt_abi.h"

#include <stdio.h>
#include <string.h>

static int failures;

#define CHECK(cond)                                                        \
    do {                                                                   \
        if (!(cond)) {                                                     \
            fprintf(stderr, "%s:%d: FAILED: %s\n", __FILE__, __LINE__, #cond); \
            failures++;                                                    \
        }                                                                  \
    } while (0)

// Little-endian readers, matching what internal/gpuabi does to the wire.
static uint32_t rd32(const unsigned char *b)
{
    return (uint32_t)b[0] | ((uint32_t)b[1] << 8) | ((uint32_t)b[2] << 16) | ((uint32_t)b[3] << 24);
}

static uint64_t rd64(const unsigned char *b)
{
    return (uint64_t)rd32(b) | ((uint64_t)rd32(b + 4) << 32);
}

static uint16_t rd16(const unsigned char *b)
{
    return (uint16_t)((uint32_t)b[0] | ((uint32_t)b[1] << 8));
}

static void stall_reason_map(void)
{
    struct gpu_stall_reason_map_v1 r;
    memset(&r, 0, sizeof(r));
    r.index = 0x11223344;
    r.name_len = 17;
    r.truncated = 1;
    memcpy(r.name, "long_scoreboard__", 17);

    const unsigned char *b = (const unsigned char *)&r;
    CHECK(sizeof(r) == 136);
    CHECK(rd32(b + 0) == 0x11223344u);
    CHECK(rd16(b + 4) == 17);
    CHECK(b[6] == 1);
    CHECK(memcmp(b + 8, "long_scoreboard__", 17) == 0);
    // name_len is authoritative and the buffer is fixed-size: the bytes past
    // it are not part of the name and the record does not shrink.
    CHECK(b[8 + 17] == 0);
}

static void sampling_window(void)
{
    struct gpu_sampling_window_v1 w;
    memset(&w, 0, sizeof(w));
    w.start_ns = 0x0102030405060708ull;
    w.end_ns = 0x1112131415161718ull;
    w.mode = GPU_SAMPLING_MODE_KERNEL_SERIALIZED;

    const unsigned char *b = (const unsigned char *)&w;
    CHECK(sizeof(w) == 24);
    CHECK(rd64(b + 0) == 0x0102030405060708ull);
    CHECK(rd64(b + 8) == 0x1112131415161718ull);
    CHECK(b[16] == 2);

    // end_ns == 0 is "still open when the producer stopped reporting", a
    // value the consumer must be able to tell apart from a closed window.
    // Nothing in the encoding reserves it, so it has to stay representable.
    w.end_ns = 0;
    CHECK(rd64(b + 8) == 0ull);
    CHECK(rd64(b + 0) == 0x0102030405060708ull);

    CHECK(GPU_SAMPLING_MODE_CONTINUOUS == 1);
    CHECK(GPU_SAMPLING_MODE_KERNEL_SERIALIZED == 2);
}

static void config(void)
{
    struct gpu_config_v1 c;
    memset(&c, 0, sizeof(c));
    c.clock_hz = 1000000000ull;
    c.sampling_factor = 5;
    c.sm_count = 82;   // GA102, the RTX 3090 this is proven on
    c.vendor = 1;

    const unsigned char *b = (const unsigned char *)&c;
    CHECK(sizeof(c) == 24);
    CHECK(rd64(b + 0) == 1000000000ull);
    CHECK(rd32(b + 8) == 5u);
    CHECK(rd32(b + 12) == 82u);
    CHECK(b[16] == 1);
}

// gpu_dropped_v1 is the record every producer-side loss rides on, and Task 6
// gave it its first classes. The byte positions matter as much as the values:
// internal/gpuabi.DecodeDropped reads count at 0 and klass at 8 by hard-coded
// offset, so a klass that moved would decode as part of the count and a drop
// storm would read as a plausible-looking number under class 0.
static void dropped(void)
{
    struct gpu_dropped_v1 d;
    memset(&d, 0, sizeof(d));
    d.count = 0x1122334455667788ull;
    d.klass = GPU_DROP_CLASS_PC_NON_USER_KERNEL;

    const unsigned char *b = (const unsigned char *)&d;
    CHECK(sizeof(d) == 16);
    CHECK(rd64(b + 0) == 0x1122334455667788ull);
    CHECK(b[8] == 3);

    // Wire constants: append only. A renumber silently refiles every past
    // profile's losses under the wrong heading.
    CHECK(GPU_DROP_CLASS_INVALID == 0);
    CHECK(GPU_DROP_CLASS_PC_DROPPED_HW == 1);
    CHECK(GPU_DROP_CLASS_PC_BUFFER_FULL == 2);
    CHECK(GPU_DROP_CLASS_PC_NON_USER_KERNEL == 3);
    CHECK(GPU_DROP_CLASS_GRAPH_EXEC == 4);
    CHECK(GPU_DROP_CLASS_MAX == 4);
}

// gpu_health_v1 carries one granted worker's cumulative CUPTI health to the
// worker-quota report. internal/gpuabi.DecodeHealth reads its four counters
// at 0, 8, 16 and 24 by hard-coded offset.
static void health(void)
{
    struct gpu_health_v1 h;
    memset(&h, 0, sizeof(h));
    h.ctx_enable_failed = 0x0101010101010101ull;
    h.ctx_enabled = 0x0202020202020202ull;
    h.execs = 0x0303030303030303ull;
    h.zero_time_execs = 0x0404040404040404ull;

    const unsigned char *b = (const unsigned char *)&h;
    CHECK(sizeof(h) == 32);
    CHECK(rd64(b + 0) == 0x0101010101010101ull);
    CHECK(rd64(b + 8) == 0x0202020202020202ull);
    CHECK(rd64(b + 16) == 0x0303030303030303ull);
    CHECK(rd64(b + 24) == 0x0404040404040404ull);
}

int main(void)
{
    stall_reason_map();
    sampling_window();
    config();
    dropped();
    health();
    if (failures) {
        fprintf(stderr, "usdt_abi_test: %d failure(s)\n", failures);
        return 1;
    }
    printf("usdt_abi_test: OK\n");
    return 0;
}
