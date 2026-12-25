//go:build !darwin

package power

import "log/slog"

// Watch has nothing to report: no event ever comes.
func Watch(func(bool), *slog.Logger) (<-chan Event, error) { return nil, nil }
