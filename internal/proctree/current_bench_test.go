package proctree

import (
	"os"
	"os/exec"
	"testing"
)

// BenchmarkCurrent measures the authoritative membership query that GPU
// follow mode runs once per batch, with the followed set holding the test
// process and `children` sleeping descendants.
func BenchmarkCurrent(b *testing.B) {
	for _, children := range []int{0, 64} {
		b.Run(map[int]string{0: "root-only", 64: "64-children"}[children], func(b *testing.B) {
			requireTrackerCaps(b)
			for range children {
				c := exec.Command("/bin/sleep", "60")
				if err := c.Start(); err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
			}
			tr, err := Start(Config{RootTGID: uint32(os.Getpid())}) //nolint:gosec // a pid
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = tr.Close() })
			tr.Run()
			pid := uint32(os.Getpid()) //nolint:gosec // a pid
			b.ReportAllocs()
			for b.Loop() {
				if _, ok, err := tr.Current(pid); err != nil || !ok {
					b.Fatalf("Current = %v, %v", ok, err)
				}
			}
		})
	}
}
