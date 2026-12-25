package power

import (
	"log/slog"
	"testing"
)

// The registration alone: every symbol exists and macOS accepts it. A real
// sleep is tried by hand.
func TestWatchRegisters(t *testing.T) {
	if c, err := Watch(func(bool) {}, slog.New(slog.DiscardHandler)); err != nil || c == nil {
		t.Fatalf("Watch = %v, %v", c, err)
	}
}

// 15 is this property in a full wake, 9 (CPU and network) in a maintenance
// wake. Mutation: the CPU's bit.
func TestGraphicsBit(t *testing.T) {
	for out, want := range map[string][2]bool{
		`"System Capabilities" = 15`: {true, true}, `"System Capabilities" = 9`: {false, true}, `"Other" = 15`: {false, false},
	} {
		if full, known := graphics([]byte(out)); full != want[0] || known != want[1] {
			t.Errorf("%s: %v, %v", out, full, known)
		}
	}
}
