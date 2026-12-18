package suite

import (
	"maps"
	"slices"
)

// Names lists the configured suites, sorted.
func (r *Runner) Names() []string {
	return slices.Sorted(maps.Keys(r.suites))
}
