package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nesolva/localci/internal/affected"
	"github.com/nesolva/localci/internal/server"
	"github.com/nesolva/localci/internal/store"
)

func init() {
	register("watch", "run the affected tests every time you save, until Ctrl-C", true,
		agent("watch", "[--suite s] [--mode fast|slow] [--max-shards n] [--grep re] [--all] [files…]\n\nIt follows this checkout's tracked files. A save while a run is going replaces that run. The tests are the ones everything\nthe branch and the working tree changed can affect, the same as `localci run --affected`.", func(fs *flag.FlagSet) {
			fs.String("suite", "", "suite to run (default: the only one configured)")
			fs.String("grep", "", "only tests whose file and title match this regular expression")
			fs.Bool("all", false, "every test (of the filter), not only the affected ones")
			limitFlags(fs)
			fs.String("base", "", "the branch the diff starts from (default: the default branch)")
			fs.String("by", "", "who the runs are for (default: $LOCALCI_BY, else this user and agent)")
		}, func(e *env, files []string) int {
			ctx, stop := watchUntil()
			defer stop()
			return cmdWatch(ctx, e, files)
		}))
}

// watchUntil ends with Ctrl-C.
var watchUntil = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// watchEvery is how often the files are looked at; a change counts once they hold still for one more look.
var watchEvery = 400 * time.Millisecond

// watchFailures is how many failed tests are named under a red run.
const watchFailures = 3

func cmdWatch(ctx context.Context, e *env, files []string) int {
	cwd, err := os.Getwd()
	if err != nil {
		return e.fail(err)
	}
	tree, err := openTree(cwd)
	if err != nil {
		fmt.Fprintln(e.err, "localci:", err)
		return exitUsage
	}
	get := func(n string) string { return e.fs.Lookup(n).Value.String() }
	w := &watcher{e: e, tree: tree, req: server.SubmitRequest{Watch: true, Suite: get("suite"), Grep: get("grep"), Dir: cwd,
		Files: repoRelative(cwd, files), By: cmp.Or(get("by"), requester(os.Getenv, username())), Affected: get("all") != "true", Base: get("base")}}
	var ok bool
	if w.req.Mode, w.req.MaxShards, ok = limits(e); !ok {
		return exitUsage
	}
	if w.req.Base != "" && !w.req.Affected {
		fmt.Fprintln(e.err, "localci: --base does not go with --all")
		return exitUsage
	}
	if !e.json {
		fmt.Fprintf(e.out, "watching %s · Ctrl-C stops\n", tree.top)
	}
	return w.loop(ctx)
}

type watcher struct {
	e    *env
	tree *tree
	req  server.SubmitRequest

	run    string // the run of the newest state, "" when it has been told how it ended
	tested string // the content the newest run is of
	why    string // the last reason given for running every test
	hinted map[string]bool
	down   bool
}

func (w *watcher) loop(ctx context.Context) int {
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	last, moving := w.tree.stat(), false
	due := true // the state it starts with is run too
	for n := 0; ; n++ {
		if due && !moving {
			code, ok := w.start()
			if code != exitOK {
				return code
			}
			due = !ok
		}
		select {
		case <-ctx.Done():
			w.stop()
			return exitOK
		case <-t.C:
		}
		now := w.tree.stat()
		if moving = now != last; moving {
			last, due = now, true
		}
		if w.run != "" && n%2 == 0 {
			if code := w.follow(); code != exitOK {
				return code
			}
		}
	}
}

// start asks for a run of the files as they are, unless the newest run is of the same content (a file saved unchanged, a
// commit). It reports false when the server is away, to be asked again.
func (w *watcher) start() (int, bool) {
	content, err := w.tree.content()
	if err != nil { // in the middle of a rebase, say: the next look tries again
		return exitOK, false
	}
	if content == w.tested {
		return exitOK, true
	}
	var res server.SubmitResult
	if err := w.e.c.post("/api/runs", w.req, &res); err != nil {
		return w.trouble(err)
	}
	w.back()
	if len(res.Runs) == 0 {
		return exitOK, true
	}
	w.tested, w.run = content, res.Runs[0].ID
	w.hint()
	if w.e.json {
		w.e.emit("run", res.Runs[0])
	} else {
		fmt.Fprintf(w.e.out, "%s #%s started\n", time.Now().Format("15:04:05"), w.run)
	}
	return exitOK, true
}

// trouble waits out a server that is away (it restarts for an update, say) and gives up on anything else.
func (w *watcher) trouble(err error) (int, bool) {
	var ae *apiError
	if !errors.As(err, &ae) || !ae.away {
		return w.e.fail(err), false
	}
	if !w.down {
		w.down = true
		fmt.Fprintln(w.e.err, "localci does not answer: waiting for it")
	}
	return exitOK, false
}

func (w *watcher) back() {
	if w.down {
		w.down = false
		fmt.Fprintln(w.e.err, "localci is back")
	}
}

// follow tells how the newest run ended, once it has.
func (w *watcher) follow() int {
	var fl server.FailureList
	if err := w.e.c.get("/api/runs/"+w.run+"/failures", &fl); err != nil {
		code, _ := w.trouble(err)
		return code
	}
	w.back()
	r := fl.Run
	if !store.Terminal(r.State) {
		return exitOK
	}
	id := w.run
	w.run = ""
	if r.State == store.StateCancelled {
		w.tested = "" // whoever stopped it, the content was not tested: the next save runs it
	}
	if w.e.json {
		w.e.emit("run", r)
		for _, f := range fl.Failures {
			w.e.emit("failure", f)
		}
		return exitOK
	}
	if r.Affected {
		var sel affected.Selection
		if w.e.c.get("/api/runs/"+id+"/affected", &sel) == nil && sel.All && sel.Reason != w.why {
			w.why = sel.Reason
			fmt.Fprintf(w.e.out, "  every test, not only the affected ones: %s\n", trim(sel.Reason, 200))
		}
	}
	fmt.Fprintf(w.e.out, "%s %s\n", time.Now().Format("15:04:05"), finishedLine(r, false))
	for i, f := range fl.Failures {
		if i == watchFailures {
			fmt.Fprintf(w.e.out, "  %d more\n", len(fl.Failures)-i)
			break
		}
		at := printable(f.File)
		if f.Line > 0 {
			at += fmt.Sprintf(":%d", f.Line)
		}
		line := "  " + at + " " + trim(f.Title, 100)
		if first, _, _ := strings.Cut(strings.TrimSpace(f.Message), "\n"); first != "" {
			line += ": " + trim(first, 160)
		}
		fmt.Fprintln(w.e.out, line)
	}
	return exitOK
}

// hint names the new files git does not know: they are not part of a run, which is a puzzle to whoever just wrote one.
func (w *watcher) hint() {
	n := 0
	for _, f := range w.tree.untracked() {
		if w.hinted[f] {
			continue
		}
		if w.hinted == nil {
			w.hinted = map[string]bool{}
		}
		w.hinted[f] = true
		if n++; n <= 3 {
			fmt.Fprintf(w.e.err, "%s is new to git, so runs leave it out: git add it\n", printable(f))
		}
	}
	if n > 3 {
		fmt.Fprintf(w.e.err, "%d more files are new to git\n", n-3)
	}
}

// stop ends the run that is going: nobody waits for it any more.
func (w *watcher) stop() {
	if w.run == "" {
		return
	}
	if w.e.c.post("/api/runs/"+w.run+"/cancel", struct{}{}, nil) == nil && !w.e.json {
		fmt.Fprintf(w.e.out, "stopped #%s\n", w.run)
	}
}

// tree is the tracked files of a checkout, as a run takes them: the working tree, uncommitted changes included.
type tree struct {
	top, index, objects string
}

func openTree(dir string) (*tree, error) {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-path", "index", "--git-path", "objects").Output()
	l := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err != nil || len(l) != 3 {
		return nil, fmt.Errorf("%s is not inside a git checkout", dir)
	}
	return &tree{top: l[0], index: l[1], objects: l[2]}, nil
}

// git runs a command that only reads: it takes no lock another git of the person could trip over.
func (t *tree) git(env []string, args ...string) (string, error) {
	c := exec.Command("git", append([]string{"-C", t.top}, args...)...)
	c.Env = append(append(os.Environ(), "GIT_OPTIONAL_LOCKS=0"), env...)
	out, err := c.Output()
	return string(out), err
}

// stat is cheap and changes whenever a tracked file might have: the commit, which files differ from it, and when each
// was written.
func (t *tree) stat() string {
	head, _ := t.git(nil, "rev-parse", "HEAD")
	files, _ := t.git(nil, "diff", "HEAD", "--name-only", "--no-ext-diff", "-z")
	var b strings.Builder
	b.WriteString(head)
	for _, f := range strings.Split(files, "\x00") {
		if f == "" {
			continue
		}
		b.WriteString(f)
		if st, err := os.Lstat(filepath.Join(t.top, f)); err == nil {
			fmt.Fprintf(&b, " %d %d", st.Size(), st.ModTime().UnixNano())
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// content names what the tracked files hold, by git's own tree id. It is worked out on a copy of the index and with a
// store of its own for what it hashes, so the repository is not written to.
func (t *tree) content() (string, error) {
	tmp, err := os.MkdirTemp("", "localci-watch-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	index := filepath.Join(tmp, "index")
	if err := copyFile(t.index, index); err != nil {
		return "", err
	}
	env := []string{"GIT_INDEX_FILE=" + index, "GIT_OBJECT_DIRECTORY=" + tmp, "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + t.objects}
	if _, err := t.git(env, "add", "-u"); err != nil {
		return "", err
	}
	id, err := t.git(env, "write-tree")
	return strings.TrimSpace(id), err
}

func (t *tree) untracked() []string {
	out, _ := t.git(nil, "ls-files", "--others", "--exclude-standard", "-z")
	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 })
}

// copyFile keeps the time of the file: git tells from the index's whether a file may have changed right after it was
// recorded.
func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	st, err := in.Stat()
	if err != nil {
		return err
	}
	return os.Chtimes(to, st.ModTime(), st.ModTime())
}
