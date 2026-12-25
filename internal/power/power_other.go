//go:build !darwin

package power

// Watch has nothing to report: no event ever comes.
func Watch() (<-chan Event, error) { return nil, nil }
