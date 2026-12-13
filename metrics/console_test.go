package metrics

import (
	"context"
	"regexp"
	"strings"
	"testing"
)

// A targeted snapshot with a root (follow mode) prints the root's block
// first and the other processes after it in PID order.
func TestConsoleTargetedPrintsRootFirstThenPIDOrder(t *testing.T) {
	snap := NewMetricsSnapshot(false)
	snap.Root = 30
	for _, pid := range []uint32{40, 30, 20, 50} {
		snap.Processes[pid] = &ProcessMetrics{PID: pid}
	}
	var out strings.Builder
	e := NewConsoleExporter(false)
	e.Writer = &out
	if err := e.Export(context.Background(), snap); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, m := range regexp.MustCompile(`PID: (\d+)\)`).FindAllStringSubmatch(out.String(), -1) {
		order = append(order, m[1])
	}
	if got := strings.Join(order, ","); got != "30,20,40,50" {
		t.Fatalf("PID order %s, want 30,20,40,50", got)
	}
}
