package proctree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// fakePass is one scripted pass: how many leaders it inserts, or an error.
type fakePass struct {
	inserts uint64
	err     error
	seeds   bool // the pass seeds the root even though it fails
}

type fakeRunner struct {
	script   []fakePass
	ran      int
	inserted uint64
	root     *Gen // seeded by the first successful pass when non-nil
	seeded   bool
	final    *proctreeFollowedVal // what lookup(root) returns at the end
}

func (f *fakeRunner) runPass() error {
	p := fakePass{}
	if f.ran < len(f.script) {
		p = f.script[f.ran]
	} else if len(f.script) > 0 {
		p = f.script[len(f.script)-1]
	}
	f.ran++
	if p.err != nil {
		if p.seeds && f.root != nil {
			f.seeded = true
		}
		return p.err
	}
	f.inserted += p.inserts
	if f.root != nil {
		f.seeded = true
	}
	return nil
}

func (f *fakeRunner) stats() (kernelStats, error) {
	return kernelStats{BootInserted: f.inserted}, nil
}

func (f *fakeRunner) rootGen() (Gen, bool, error) {
	if !f.seeded {
		return Gen{}, false, nil
	}
	return *f.root, true, nil
}

func (f *fakeRunner) lookup(uint32) (proctreeFollowedVal, bool, error) {
	if f.final == nil {
		return proctreeFollowedVal{}, false, nil
	}
	return *f.final, true, nil
}

func seededRunner(script ...fakePass) *fakeRunner {
	return &fakeRunner{
		script: script,
		root:   &Gen{TGID: 42, StartNS: 100},
		final:  &proctreeFollowedVal{StartNs: 100},
	}
}

func TestBootstrapConvergesWhenAPassInsertsNothing(t *testing.T) {
	f := seededRunner(fakePass{inserts: 3}, fakePass{inserts: 1}, fakePass{inserts: 0})
	res, err := bootstrap(f, 42)
	require.NoError(t, err)
	require.Equal(t, 3, res.Passes)
	require.True(t, res.Converged)
	require.Equal(t, Gen{TGID: 42, StartNS: 100}, res.Root)
}

func TestBootstrapStopsAfterEightPasses(t *testing.T) {
	f := seededRunner(fakePass{inserts: 1})
	res, err := bootstrap(f, 42)
	require.NoError(t, err)
	require.Equal(t, maxBootstrapPasses, res.Passes)
	require.Equal(t, 8, res.Passes)
	require.False(t, res.Converged)
}

func TestAFailedPassIsNotAFixedPoint(t *testing.T) {
	boom := errors.New("read task iterator: boom")
	f := seededRunner(fakePass{inserts: 2}, fakePass{err: boom}, fakePass{inserts: 0})
	res, err := bootstrap(f, 42)
	require.NoError(t, err)
	require.Equal(t, 3, res.Passes)
	require.EqualValues(t, 1, res.ScanErrors)
	require.True(t, res.Converged, "the successful zero-insert pass 3 is the fixed point")

	f = seededRunner(fakePass{inserts: 2}, fakePass{err: boom})
	res, err = bootstrap(f, 42)
	require.NoError(t, err)
	require.Equal(t, maxBootstrapPasses, res.Passes)
	require.False(t, res.Converged, "a failed pass inserts nothing yet proves nothing")
	require.EqualValues(t, maxBootstrapPasses-1, res.ScanErrors)
}

func TestBootstrapRetriesAFailedFirstPassBeforeTheRootCheck(t *testing.T) {
	f := seededRunner(fakePass{err: errors.New("boom")}, fakePass{inserts: 1}, fakePass{inserts: 0})
	res, err := bootstrap(f, 42)
	require.NoError(t, err)
	require.True(t, res.Converged)
	require.EqualValues(t, 1, res.ScanErrors)
}

func TestBootstrapFailsWhenPassOneFindsNoRoot(t *testing.T) {
	f := &fakeRunner{script: []fakePass{{inserts: 0}}}
	_, err := bootstrap(f, 42)
	require.ErrorIs(t, err, ErrRootNotFound)
	require.Equal(t, 1, f.ran, "no pass 2 runs")
}

func TestBootstrapFailsWhenTheRootIsGoneAtTheEnd(t *testing.T) {
	f := seededRunner(fakePass{inserts: 1}, fakePass{inserts: 0})
	f.final = nil
	_, err := bootstrap(f, 42)
	require.ErrorIs(t, err, ErrRootNotFound)
}

func TestBootstrapNeverAdoptsANewOccupantOfTheRootPID(t *testing.T) {
	f := seededRunner(fakePass{inserts: 0})
	f.final = &proctreeFollowedVal{StartNs: 200}
	_, err := bootstrap(f, 42)
	require.ErrorIs(t, err, ErrRootNotFound)
}

// TestBootstrapFindsExistingDescendants builds root -> A -> B before the
// tracker loads, and requires bootstrap to find all three.
func TestBootstrapFindsExistingDescendants(t *testing.T) {
	requireTrackerCaps(t)
	// The test process is the root; A is a shell that starts B and waits.
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "b.pid")
	a := exec.Command("/bin/sh", "-c", `sleep 30 & echo $! > "$0"; wait`, pidFile)
	require.NoError(t, a.Start())
	t.Cleanup(func() { _ = a.Process.Kill(); _ = a.Wait() })
	var bPID int
	require.Eventually(t, func() bool {
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		bPID, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	t.Cleanup(func() {
		if p, err := os.FindProcess(bPID); err == nil {
			_ = p.Kill()
		}
	})

	self := uint32(os.Getpid())
	kt, err := loadKernelTree(self)
	require.NoError(t, err)
	t.Cleanup(func() { _ = kt.close() })
	require.NoError(t, kt.attachLifecycle())
	res, err := bootstrap(kt, self)
	require.NoError(t, err)
	require.True(t, res.Converged)
	require.Equal(t, self, res.Root.TGID)

	for _, pid := range []uint32{self, uint32(a.Process.Pid), uint32(bPID)} {
		_, found, err := kt.lookup(pid)
		require.NoError(t, err)
		require.True(t, found, "pid %d is followed", pid)
	}
	v, _, err := kt.lookup(uint32(bPID))
	require.NoError(t, err)
	require.Equal(t, uint32(a.Process.Pid), v.CreatorTgid)
}

// Every pass failing is an operational failure, not an absent process: the
// iterator error is what the caller sees.
func TestBootstrapReportsTheIteratorErrorWhenEveryPassFails(t *testing.T) {
	boom := errors.New("read task iterator: boom")
	f := seededRunner(fakePass{err: boom})
	res, err := bootstrap(f, 42)
	require.ErrorIs(t, err, boom)
	require.NotErrorIs(t, err, ErrRootNotFound)
	require.Equal(t, maxBootstrapPasses, res.Passes)
}

// A pass that fails after seeding the root anchors that generation. If the
// original root then exits before the retry, the bootstrap fails rather than
// adopting whatever holds the number later.
func TestBootstrapFailsWhenARootSeededByAFailedPassExits(t *testing.T) {
	f := seededRunner(fakePass{err: errors.New("boom"), seeds: true}, fakePass{inserts: 0})
	f.final = nil
	_, err := bootstrap(f, 42)
	require.ErrorIs(t, err, ErrRootNotFound)

	f = seededRunner(fakePass{err: errors.New("boom"), seeds: true}, fakePass{inserts: 0})
	f.final = &proctreeFollowedVal{StartNs: 200}
	_, err = bootstrap(f, 42)
	require.ErrorIs(t, err, ErrRootNotFound, "a later occupant of the root's number is not adopted")
}
