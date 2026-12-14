package gpuprobe

import (
	"os"
	"sync"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dpsoft/perf-agent/internal/proctree"
)

// fakeFollow is a FollowSource whose followed set the test controls.
type fakeFollow struct {
	mu       sync.Mutex
	followed map[uint32]bool
	failures map[proctree.Signal]int
}

func newFakeFollow(pids ...uint32) *fakeFollow {
	f := &fakeFollow{followed: map[uint32]bool{}, failures: map[proctree.Signal]int{}}
	for _, p := range pids {
		f.followed[p] = true
	}
	return f
}

func (f *fakeFollow) Map() *ebpf.Map { return nil }
func (f *fakeFollow) Current(pid uint32) (proctree.Gen, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return proctree.Gen{TGID: pid, StartNS: 1}, f.followed[pid], nil
}
func (f *fakeFollow) Subscribe(proctree.Subscriber) {}
func (f *fakeFollow) Followed() ([]proctree.Gen, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]proctree.Gen, 0, len(f.followed))
	for p, ok := range f.followed {
		if ok {
			out = append(out, proctree.Gen{TGID: p, StartNS: 1})
		}
	}
	return out, nil
}
func (f *fakeFollow) CountFailure(s proctree.Signal) {
	f.mu.Lock()
	f.failures[s]++
	f.mu.Unlock()
}

func TestAFollowingConsumerAcceptsAFollowedPIDAndRefusesOthers(t *testing.T) {
	shim := selfExe(t)
	root := os.Getpid() + 1 // the root is someone else; this process is a followed descendant
	fake := newFakeRegistrar()
	r := newPIDRegistry(fake, 0)
	t.Cleanup(r.close)
	l, err := newEnrollListener(Config{ShimPath: shim, PID: root, Follow: newFakeFollow(uint32(os.Getpid()))}, r)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.close() })
	assert.NotEqual(t, byte(enrollReplyRefused), dialEnroll(t, shim), "a followed PID is accepted")
	_ = l.close()

	r2 := newPIDRegistry(fake, 0)
	t.Cleanup(r2.close)
	l2, err := newEnrollListener(Config{ShimPath: shim, PID: root, Follow: newFakeFollow()}, r2)
	require.NoError(t, err)
	t.Cleanup(func() { _ = l2.close() })
	assert.Equal(t, byte(enrollReplyRefused), dialEnroll(t, shim))
	assert.Contains(t, l2.snapshot().lastErr, "is not followed from the attached pid")
}

func TestAFollowingConsumerTakesCubinsFromAFollowedPID(t *testing.T) {
	shim := selfExe(t)
	root := os.Getpid() + 1
	sink := newRecordingCubinSink()
	l := testCubinListener(t, Config{ShimPath: shim, PID: root, Follow: newFakeFollow(uint32(os.Getpid()))}, sink)
	body := cubinFixture(512)
	fd := sealedCubinFD(t, body, cubinRequiredSeals)
	assert.NotEqual(t, byte(cubinReplyRefused), offerCubin(t, l.address(), offerHeader(uint64(len(body)), 4), fd))
	assert.Zero(t, l.snapshot().unauthorized)
}
