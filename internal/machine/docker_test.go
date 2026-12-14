package machine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// socketPath returns a place for a unix socket. t.TempDir is too long for one: macOS allows about 104 bytes.
func socketPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "m")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

type reply struct {
	status int
	body   string
}

// fakeDaemon serves the Docker API on a unix socket. A path it has no reply for answers 404.
type fakeDaemon struct {
	socket    string
	onRequest func() // set before the first read

	mu       sync.Mutex
	replies  map[string]reply
	requests []string
}

func startDaemon(t *testing.T, replies map[string]reply) *fakeDaemon {
	t.Helper()
	d := &fakeDaemon{socket: socketPath(t), replies: replies}
	listener, err := net.Listen("unix", d.socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.onRequest != nil {
			d.onRequest()
		}
		d.mu.Lock()
		d.requests = append(d.requests, r.URL.RequestURI())
		answer, ok := d.replies[r.URL.Path]
		d.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if answer.status != 0 {
			w.WriteHeader(answer.status)
		}
		fmt.Fprint(w, answer.body)
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return d
}

func (d *fakeDaemon) set(path string, r reply) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.replies[path] = r
}

func (d *fakeDaemon) asked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.requests)
}

// hostWith is the real probe pointed at the given sockets.
func hostWith(clock Clock, sockets ...string) *Host {
	h := New(clock)
	h.docker.sockets = sockets
	return h
}

// readDocker returns only the Docker part of a read; the host figures come from the machine running the test.
func readDocker(ctx context.Context, h *Host) (Sample, error) {
	s, err := h.Read(WithDocker(ctx))
	return Sample{Docker: s.Docker, DockerTotal: s.DockerTotal, DockerUsed: s.DockerUsed, DockerLocalci: s.DockerLocalci}, err
}

func dockerOK(total, used uint64) Sample {
	return Sample{Docker: DockerOK, DockerTotal: Known(total), DockerUsed: Known(used), DockerLocalci: Known(uint64(0))}
}

const readAt = `"read":"2026-01-02T03:04:05Z",`

// twoContainers is a daemon with 8000 bytes whose containers use 700 and 50.
func twoContainers() map[string]reply {
	return map[string]reply{
		"/info":                {body: `{"MemTotal":8000}`},
		"/containers/json":     {body: `[{"Id":"v2"},{"Id":"v1"}]`},
		"/containers/v2/stats": {body: `{` + readAt + `"memory_stats":{"usage":1000,"stats":{"inactive_file":300}}}`},
		"/containers/v1/stats": {body: `{` + readAt + `"memory_stats":{"usage":90,"stats":{"total_inactive_file":40,"inactive_file":5}}}`},
	}
}

func TestDockerSumsWhatContainersUseWithoutFileCache(t *testing.T) {
	replies := twoContainers()
	// More containers than are asked at once, one restarting (statistics never read) and one gone since the list.
	var list []string
	for i := range 20 {
		id := fmt.Sprintf("c%d", i)
		list = append(list, `{"Id":"`+id+`"}`)
		replies["/containers/"+id+"/stats"] = reply{body: `{` + readAt + `"memory_stats":{"usage":10}}`}
	}
	replies["/containers/restarting/stats"] = reply{body: `{"read":"0001-01-01T00:00:00Z","memory_stats":{}}`}
	list = append(list, `{"Id":"v2"}`, `{"Id":"v1"}`, `{"Id":"restarting"}`, `{"Id":"gone"}`)
	replies["/containers/json"] = reply{body: "[" + strings.Join(list, ",") + "]"}
	daemon := startDaemon(t, replies)

	got, err := readDocker(context.Background(), hostWith(SystemClock, daemon.socket))
	if err != nil || got != dockerOK(8000, 700+50+20*10) {
		t.Fatalf("got %+v, %v", got, err)
	}
	if want := "/containers/v2/stats?stream=false&one-shot=true"; !slices.Contains(daemon.asked(), want) {
		t.Errorf("without one-shot the daemon takes a second per container; asked %v", daemon.asked())
	}
}

// What localci's own containers use is told apart from the rest, so that the scheduler does not count a running stack
// twice: once as used and once as reserved.
func TestDockerCountsLabelledContainersApart(t *testing.T) {
	replies := twoContainers()
	replies["/containers/json"] = reply{body: `[{"Id":"v2","Labels":{"localci":"1"}},{"Id":"v1","Labels":{"localci":"0","other":"1"}}]`}
	daemon := startDaemon(t, replies)

	got, err := readDocker(context.Background(), hostWith(SystemClock, daemon.socket))
	if want := (Sample{Docker: DockerOK, DockerTotal: Known(uint64(8000)), DockerUsed: Known(uint64(750)), DockerLocalci: Known(uint64(700))}); err != nil || got != want {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// A Docker failure is told from a host failure, for a broken socket must not make work that needs no Docker wait.
func TestDockerOnlyTellsDockerFailuresFromHostOnes(t *testing.T) {
	d, host := &DockerError{errors.New("socket")}, errors.New("sysctl")
	for _, c := range []struct {
		err  error
		want bool
	}{{d, true}, {errors.Join(nil, d), true}, {errors.Join(host, d), false}, {host, false}, {nil, false}} {
		if got := DockerOnly(c.err); got != c.want {
			t.Errorf("DockerOnly(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

func TestDockerUnknownWhenAnyAnswerIsBad(t *testing.T) {
	for name, bad := range map[string]struct {
		path string
		reply
	}{
		"info fails":              {"/info", reply{status: 500}},
		"info has no memory":      {"/info", reply{body: `{}`}},
		"list fails":              {"/containers/json", reply{status: 404}},
		"list is not JSON":        {"/containers/json", reply{body: `<html>`}},
		"one container fails":     {"/containers/v1/stats", reply{status: 500}},
		"one has no memory usage": {"/containers/v1/stats", reply{body: `{` + readAt + `"memory_stats":{}}`}},
		"one answers nothing":     {"/containers/v1/stats", reply{body: `{}`}},
	} {
		replies := twoContainers()
		replies[bad.path] = bad.reply
		got, err := readDocker(context.Background(), hostWith(SystemClock, startDaemon(t, replies).socket))
		// A partial sum would show memory as free that is not.
		if err == nil || got != (Sample{Docker: DockerUnknown}) {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
}

func TestDockerAbsentIsNotUnknown(t *testing.T) {
	nothing := socketPath(t)
	plainFile := nothing + "-file"
	if err := os.WriteFile(plainFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readDocker(context.Background(), hostWith(SystemClock, nothing, plainFile, filepath.Join(plainFile, "s")))
	if err != nil || got != (Sample{Docker: DockerAbsent}) {
		t.Errorf("no socket: got %+v, %v", got, err)
	}

	// A socket that nobody listens on is a daemon in trouble, not a machine without Docker.
	dead := socketPath(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: dead, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	listener.Close()
	got, err = readDocker(context.Background(), hostWith(SystemClock, dead))
	if err == nil || got != (Sample{Docker: DockerUnknown}) {
		t.Errorf("dead socket: got %+v, %v", got, err)
	}
}

func TestDockerHungSocketGivesUpAfterHalfASecond(t *testing.T) {
	path := socketPath(t)
	listener, err := net.Listen("unix", path) // connections are queued and never answered
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	start := time.Now()
	got, err := readDocker(context.Background(), hostWith(SystemClock, path))
	took := time.Since(start)
	if err == nil || got != (Sample{Docker: DockerUnknown}) {
		t.Errorf("got %+v, %v", got, err)
	}
	if took < 400*time.Millisecond || took > 2*time.Second {
		t.Errorf("took %v, want about 500 ms", took)
	}
}

func TestDockerIsNotContactedUnlessAskedFor(t *testing.T) {
	daemon := startDaemon(t, twoContainers())
	got, err := hostWith(SystemClock, daemon.socket).Read(context.Background())
	if err != nil || got.Docker != DockerUnknown || len(daemon.asked()) != 0 {
		t.Errorf("Docker %v, %v, asked %v", got.Docker, err, daemon.asked())
	}
}

func TestDockerAnswerIsReusedForTwoSeconds(t *testing.T) {
	for name, first := range map[string]reply{"good": {body: `{"MemTotal":8000}`}, "bad": {status: 500}} {
		replies := twoContainers()
		replies["/info"] = first
		daemon := startDaemon(t, replies)
		clock := NewFakeClock(time.Unix(1000, 0))
		host := hostWith(clock, daemon.socket)

		before, beforeErr := readDocker(context.Background(), host)
		asked := len(daemon.asked())
		daemon.set("/info", reply{body: `{"MemTotal":9000}`})
		clock.Advance(2*time.Second - time.Millisecond)
		got, err := readDocker(context.Background(), host)
		if got != before || (err == nil) != (beforeErr == nil) || len(daemon.asked()) != asked {
			t.Errorf("%s, still fresh: %+v, %v after %+v; asked %v", name, got, err, before, daemon.asked())
		}
		clock.Advance(time.Millisecond)
		if got, err = readDocker(context.Background(), host); err != nil || got != dockerOK(9000, 750) {
			t.Errorf("%s, two seconds on: %+v, %v", name, got, err)
		}
	}
}

func TestDockerReadTheCallerGaveUpOnIsNotCached(t *testing.T) {
	daemon := startDaemon(t, twoContainers())
	host := hostWith(NewFakeClock(time.Unix(1000, 0)), daemon.socket)
	ctx, cancel := context.WithCancel(context.Background())
	daemon.onRequest = cancel // the caller gives up while the daemon is being asked

	if got, err := readDocker(ctx, host); !errors.Is(err, context.Canceled) || got != (Sample{}) {
		t.Fatalf("given up: %+v, %v", got, err)
	}
	if got, err := readDocker(context.Background(), host); err != nil || got != dockerOK(8000, 750) {
		t.Errorf("the next caller got the abandoned reading: %+v, %v", got, err)
	}
}

func TestDockerSocketsInOrder(t *testing.T) {
	for host, want := range map[string]string{
		"unix:///run/user/1000/docker.sock": "/run/user/1000/docker.sock /home/ci/.docker/run/docker.sock /var/run/docker.sock",
		"tcp://127.0.0.1:2375":              "/home/ci/.docker/run/docker.sock /var/run/docker.sock",
		"":                                  "/home/ci/.docker/run/docker.sock /var/run/docker.sock",
	} {
		if got := strings.Join(dockerSockets(host, "/home/ci"), " "); got != want {
			t.Errorf("DOCKER_HOST=%q: %s", host, got)
		}
	}
	first, second := startDaemon(t, twoContainers()), startDaemon(t, twoContainers())
	if got, err := findSocket([]string{socketPath(t), first.socket, second.socket}); err != nil || got != first.socket {
		t.Errorf("found %q, %v", got, err)
	}
}
