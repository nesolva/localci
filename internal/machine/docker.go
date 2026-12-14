package machine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	dockerTTL     = 2 * time.Second        // how long one answer is reused
	dockerTimeout = 500 * time.Millisecond // for all the requests of one reading together
	// dockerParallel bounds the stats requests in flight.
	dockerParallel = 8
)

// LocalciLabel is the label, and LocalciLabelValue its value, that localci puts on the containers it starts. The
// probe counts what the labelled containers use apart from the rest.
const (
	LocalciLabel      = "localci"
	LocalciLabelValue = "1"
)

type dockerReading struct {
	state             DockerState
	total, used, ours Value[uint64]
	err               error
}

// DockerError is a failure to read Docker, as opposed to the host.
type DockerError struct{ Err error }

func (e *DockerError) Error() string { return "docker: " + e.Err.Error() }
func (e *DockerError) Unwrap() error { return e.Err }

// DockerOnly reports whether err, and every error joined in it, is a failure to read Docker: the host itself was read.
func DockerOnly(err error) bool {
	switch e := err.(type) {
	case nil:
		return false
	case *DockerError:
		return true
	case interface{ Unwrap() []error }:
		parts := e.Unwrap()
		for _, p := range parts {
			if !DockerOnly(p) {
				return false
			}
		}
		return len(parts) > 0
	}
	return false
}

// dockerProbe asks the daemon over its unix socket what it has and what its containers use.
type dockerProbe struct {
	clock   Clock
	sockets []string // where the socket may be; the first that is there is used

	mu     sync.Mutex
	last   dockerReading
	lastAt time.Time // zero while nothing is cached
}

func newDockerProbe(clock Clock) *dockerProbe {
	home, _ := os.UserHomeDir()
	return &dockerProbe{clock: clock, sockets: dockerSockets(os.Getenv("DOCKER_HOST"), home)}
}

// dockerSockets lists where the daemon's socket may be, in order. A DOCKER_HOST that is not a unix socket is skipped.
func dockerSockets(dockerHost, home string) []string {
	var paths []string
	if path, ok := strings.CutPrefix(dockerHost, "unix://"); ok && path != "" {
		paths = append(paths, path)
	}
	if home != "" {
		paths = append(paths, filepath.Join(home, ".docker", "run", "docker.sock"))
	}
	return append(paths, "/var/run/docker.sock")
}

// read returns the cached reading while it is fresh. Failures are cached too, so that a hung daemon does not cost the
// timeout on every call; a reading cut short because the caller gave up is not.
func (d *dockerProbe) read(ctx context.Context) dockerReading {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.clock.Now()
	if age := now.Sub(d.lastAt); !d.lastAt.IsZero() && age >= 0 && age < dockerTTL {
		return d.last
	}
	r := d.query(ctx)
	if err := ctx.Err(); err != nil {
		return dockerReading{err: &DockerError{err}}
	}
	d.last, d.lastAt = r, now
	return r
}

func (d *dockerProbe) query(ctx context.Context) dockerReading {
	socket, err := findSocket(d.sockets)
	if err != nil {
		return dockerReading{err: &DockerError{err}}
	}
	if socket == "" {
		return dockerReading{state: DockerAbsent}
	}
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	total, used, ours, err := askDocker(ctx, socket)
	if err != nil {
		return dockerReading{err: &DockerError{err}}
	}
	return dockerReading{state: DockerOK, total: Known(total), used: Known(used), ours: Known(ours)}
}

// findSocket returns the first path that is a socket, or "" when none is. A path that cannot be examined is an error:
// there may be a daemon behind it.
func findSocket(paths []string) (string, error) {
	for _, path := range paths {
		info, err := os.Stat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		case err != nil:
			return "", err
		case info.Mode().Type() == fs.ModeSocket:
			return path, nil
		}
	}
	return "", nil
}

var errNotFound = errors.New("status 404")

// askDocker returns the memory the daemon has, the memory its running containers use and, of that, what the containers
// that localci labelled use. A container that cannot be
// measured fails the whole reading, because a sum without it would show memory as free that is not.
func askDocker(ctx context.Context, socket string) (total, used, ours uint64, err error) {
	// Without keep-alives no connection, and none of the goroutines serving it, outlives the reading.
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", socket)
		},
	}}

	var info struct{ MemTotal uint64 }
	if err := getJSON(ctx, client, "/info", &info); err != nil {
		return 0, 0, 0, err
	}
	if info.MemTotal == 0 {
		return 0, 0, 0, errors.New("/info: no MemTotal")
	}
	var containers []struct {
		ID     string `json:"Id"`
		Labels map[string]string
	}
	if err := getJSON(ctx, client, "/containers/json", &containers); err != nil {
		return 0, 0, 0, err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		slots = make(chan struct{}, dockerParallel)
	)
	for _, c := range containers {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			n, containerErr := containerMemory(ctx, client, c.ID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case errors.Is(containerErr, errNotFound): // gone since it was listed
			case containerErr != nil:
				if err == nil {
					err = containerErr
					cancel() // the reading has failed: stop the other requests
				}
			default:
				used += n
				if c.Labels[LocalciLabel] == LocalciLabelValue {
					ours += n
				}
			}
		})
	}
	wg.Wait()
	if err != nil {
		return 0, 0, 0, err
	}
	return info.MemTotal, used, ours, nil
}

// containerMemory is the memory one container uses, counted as `docker stats` does: without the inactive file cache.
func containerMemory(ctx context.Context, client *http.Client, id string) (uint64, error) {
	var stats struct {
		Read   *time.Time `json:"read"`
		Memory struct {
			Usage *uint64 `json:"usage"`
			Stats struct {
				InactiveFile      uint64 `json:"inactive_file"`       // cgroup v2
				TotalInactiveFile uint64 `json:"total_inactive_file"` // cgroup v1
			} `json:"stats"`
		} `json:"memory_stats"`
	}
	path := "/containers/" + url.PathEscape(id) + "/stats?stream=false&one-shot=true"
	if err := getJSON(ctx, client, path, &stats); err != nil {
		return 0, err
	}
	usage := stats.Memory.Usage
	if usage == nil {
		// A listed container that is restarting or has just stopped answers with empty statistics that were never
		// read, and says so with a zero time: it uses nothing. Any other answer without a memory figure says nothing
		// about it.
		if stats.Read != nil && stats.Read.IsZero() {
			return 0, nil
		}
		return 0, fmt.Errorf("%s: no memory usage", path)
	}
	// v1 also has inactive_file, for the container's own cgroup only, so its total comes first.
	cache := stats.Memory.Stats.TotalInactiveFile
	if cache == 0 {
		cache = stats.Memory.Stats.InactiveFile
	}
	if cache >= *usage {
		return *usage, nil
	}
	return *usage - cache, nil
}

func getJSON(ctx context.Context, client *http.Client, path string, into any) error {
	// The host name is ignored: the client always dials the socket.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s: %w", path, errNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
