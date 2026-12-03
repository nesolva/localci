package suite

import (
	"fmt"
	"math"
	"strconv"

	"gopkg.in/yaml.v3"

	"github.com/nesolva/localci/internal/config"
	"github.com/nesolva/localci/internal/sched"
	"github.com/nesolva/localci/internal/shard"
)

// costKey is a suite's `cost:`: what one shard is assumed to need until the suite has runs of its own to learn it
// from. docker_memory is the exception: it wins over everything learned.
type costKey struct {
	CPUs         float64 // 0 = not set
	Memory       uint64  // 0 = not set
	DockerMemory uint64
	DockerSet    bool // docker_memory was written, even as 0 (no Docker memory)
}

// readCostKey reads `cost:` from the suite's raw node; the zero costKey when the suite has none.
func readCostKey(s *Suite) (costKey, error) {
	var c costKey
	if s.Raw == nil || s.Raw.Kind != yaml.MappingNode {
		return c, nil
	}
	for i := 0; i+1 < len(s.Raw.Content); i += 2 {
		if s.Raw.Content[i].Value != "cost" {
			continue
		}
		n := s.Raw.Content[i+1]
		if n.Kind != yaml.MappingNode {
			return c, fmt.Errorf("cost: must be a mapping with cpus, memory and docker_memory")
		}
		for j := 0; j+1 < len(n.Content); j += 2 {
			key, val := n.Content[j].Value, n.Content[j+1]
			if val.Kind != yaml.ScalarNode {
				return c, fmt.Errorf("cost.%s: must be a single value", key)
			}
			switch key {
			case "cpus":
				v, err := strconv.ParseFloat(val.Value, 64)
				if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
					return c, fmt.Errorf("cost.cpus: %q is not a number of CPUs above 0 (example: 1.5)", val.Value)
				}
				c.CPUs = v
			case "memory":
				v, err := config.ParseSize(val.Value)
				if err != nil || v == 0 {
					return c, fmt.Errorf("cost.memory: %q is not a size above 0 (examples: 512MiB, 2GiB)", val.Value)
				}
				c.Memory = v
			case "docker_memory":
				v, err := config.ParseSize(val.Value)
				if err != nil {
					return c, fmt.Errorf("cost.docker_memory: %q is not a size (examples: 512MiB, 2GiB, 0 for none)", val.Value)
				}
				c.DockerMemory, c.DockerSet = v, true
			default:
				return c, fmt.Errorf("cost: unknown key %q (use cpus, memory or docker_memory)", key)
			}
		}
	}
	return c, nil
}

// dockerCost sets what one shard asks of the Docker VM. A declared docker_memory wins (0: none). Otherwise a suite
// with a stack asks what one shard's memory is, and a suite without one asks for none: its database is a shared,
// already running container that costs nothing, and it must not wait for the VM.
func dockerCost(per shard.Cost, declared costKey, hasStack bool) shard.Cost {
	switch {
	case declared.DockerSet:
		per.Docker, per.NoDocker = declared.DockerMemory, declared.DockerMemory == 0
	case hasStack:
		per.Docker, per.NoDocker = 0, false
	default:
		per.Docker, per.NoDocker = 0, true
	}
	return per
}

// admission is the scheduler's cost for count shards of per. dockerShards is how many of them pay for the Docker
// VM: all, or one when they share a stack.
func admission(per shard.Cost, count, dockerShards int) sched.Cost {
	c := sched.Cost{MilliCPUs: count * per.Milli(), Memory: uint64(count) * memoryOf(per)}
	c.CPUs = (c.MilliCPUs + 999) / 1000
	if d := per.DockerMemory(); d > 0 {
		c.Docker = uint64(dockerShards) * d
	}
	return c
}

func memoryOf(c shard.Cost) uint64 {
	if c.Memory == 0 {
		return shard.DefaultCost.Memory
	}
	return c.Memory
}
