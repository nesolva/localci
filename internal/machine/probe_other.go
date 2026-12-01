//go:build !darwin && !linux

package machine

// readHost has no sources on this platform: every host figure stays missing, which is not a failure.
func readHost() (Sample, error) { return Sample{}, nil }
