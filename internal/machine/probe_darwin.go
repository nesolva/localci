package machine

import "golang.org/x/sys/unix"

func readHost() (Sample, error) {
	return parseSysctl(func(name string) ([]byte, error) { return unix.SysctlRaw(name) })
}
