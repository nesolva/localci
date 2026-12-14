package machine

import "os"

func readHost() (Sample, error) { return parseProc(os.ReadFile) }
