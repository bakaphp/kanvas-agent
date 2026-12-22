package capabilities

import (
	"context"
	"testing"
	"time"
)

func TestCollectAlwaysReportsTheBaseWorkersAndTheMachine(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	out := Collect(ctx)

	workers, ok := out["workers"].([]Worker)
	if !ok {
		t.Fatalf("workers missing or of the wrong type: %#v", out["workers"])
	}
	names := map[string]bool{}
	for _, w := range workers {
		names[w.Name] = w.Available
	}
	for _, want := range []string{"shell", "fs", "events"} {
		if !names[want] {
			t.Errorf("worker %q not reported as available: Kanvas decides what it may send from this list", want)
		}
	}

	if _, ok := out["machine"]; !ok {
		t.Error("the machine probe is missing: Kanvas reads the OS off it")
	}
}

func TestFirstLineTrimsToTheFirstLine(t *testing.T) {
	if got := firstLine("  go version go1.25 darwin/arm64 \nsecond line"); got != "go version go1.25 darwin/arm64" {
		t.Fatalf("firstLine = %q", got)
	}
}

func TestRunSaysFalseForAMissingBinary(t *testing.T) {
	if _, ok := run(context.Background(), "kanvas-agent-no-such-binary"); ok {
		t.Fatal("a missing binary must read as not available")
	}
}
