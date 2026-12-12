package gpuprobe

import (
	"testing"

	"github.com/cilium/ebpf/rlimit"
	"kernel.org/pub/linux/libs/security/libcap/cap"

	"github.com/dpsoft/perf-agent/internal/kernelver"
)

// TestGPUUSDTLoadsInFollowMode loads gpu_usdt with follow_mode set: the
// admission check at the top of gpu_usdt_batch must verify, and the refusal
// counter must exist.
func TestGPUUSDTLoadsInFollowMode(t *testing.T) {
	if !hasBPFCaps() {
		t.Skip("needs CAP_BPF and CAP_PERFMON (setcap the test binary)")
	}
	if err := cap.GetProc().SetFlag(cap.Effective, true, cap.SYS_ADMIN, cap.BPF, cap.PERFMON); err != nil {
		t.Fatalf("set capabilities: %v", err)
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		t.Fatalf("remove memlock: %v", err)
	}
	spec, err := loadGpuusdt()
	if err != nil {
		t.Fatal(err)
	}
	kernelver.Apply(spec)
	if err := spec.Variables["follow_mode"].Set(true); err != nil {
		t.Fatalf("set follow_mode: %v", err)
	}
	var objs gpuusdtObjects
	if err := spec.LoadAndAssign(&objs, nil); err != nil {
		t.Fatalf("load gpu_usdt in follow mode: %v", err)
	}
	t.Cleanup(func() { _ = objs.Close() })
	if objs.GpuNotFollowed == nil || objs.Followed == nil {
		t.Fatal("gpu_usdt is missing gpu_not_followed or followed")
	}
}
