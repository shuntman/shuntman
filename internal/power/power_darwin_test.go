package power

import "testing"

// The registration alone: every symbol exists and macOS accepts it. A real
// sleep is tried by hand.
func TestWatchRegisters(t *testing.T) {
	if c, err := Watch(); err != nil || c == nil {
		t.Fatalf("Watch = %v, %v", c, err)
	}
	t.Log("fully awake:", fullyAwake())
}
