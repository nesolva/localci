//go:build unix

// Package state is the account of what every localci on a machine has reserved, so that they share one capacity.
//
// It is a directory. Each reservation (`r-<id>`) and each place in line (`t-<seq>`) is a file that its owner keeps
// locked, so the kernel gives it back when the owner dies, however it dies: a file whose lock can be taken belongs to
// nobody and is removed. A guard (`machine.lock`) is locked only while the account is read, checked and written, and
// every change of the directory, save a holder removing its own file, is made under it.
//
// The files are read by other processes and are not trusted: one that cannot be read counts as taking the whole
// machine, and is removed only once its lock is free. So a field added to an entry makes every older localci on the
// machine wait for it: add one only with a way for them to read the entry.
package state

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"
)

// EnvDir names the directory of the account in place of the user's cache directory.
const EnvDir = "LOCALCI_MACHINE_DIR"

const (
	guardName = "machine.lock"

	reservationPrefix = "r-"
	ticketPrefix      = "t-"

	maxEntry = 4 << 10 // bytes; a larger file is not one of ours
	maxLabel = 200     // bytes
	maxMilli = 1 << 30 // thousandths of a CPU: more than any machine, far from overflowing a sum
)

// ErrBusy is returned by Begin while another holds the guard.
var ErrBusy = errors.New("the account is in use")

// NoTicket is View.First when no other process waits.
const NoTicket = math.MaxUint64

// Cost is what a reservation holds.
type Cost struct {
	MilliCPUs int    `json:"milli_cpus"`
	Memory    uint64 `json:"memory"`
	Docker    uint64 `json:"docker"`
}

// Reservation is what running work holds of the machine.
type Reservation struct {
	Label    string `json:"label"`
	Cost     Cost   `json:"cost"`
	Observed uint64 `json:"observed"` // memory the work has been seen to use
	Alone    bool   `json:"alone"`    // nothing else may run beside it
}

// ticket is the content of a place in line; the place is in the name.
type ticket struct {
	Label string `json:"label"`
}

// Entry is something another holds.
type Entry struct {
	ID string // the name of the file
	Reservation
	Problem error // why it cannot be read; it then counts as the whole machine
}

// Place is another's place in the line.
type Place struct {
	Seq   uint64
	Label string
}

// View is what the others hold.
type View struct {
	Others []Entry // reservations, and every entry that cannot be read
	First  uint64  // the lowest place of another that waits, NoTicket when none does
	Line   []Place // the places of the others that wait, the lowest first
}

// Account is one holder's view of the directory. It is not safe for concurrent use, save Wait.
type Account struct {
	dir string
	err error // why there is no directory

	own        map[string]*Held // by file name
	write      func(*os.File, []byte) error
	beforeLock func() // for tests
}

// Dir is the directory of the account: LOCALCI_MACHINE_DIR, else localci/machine under the user's cache directory.
func Dir() (string, error) {
	if d := os.Getenv(EnvDir); d != "" {
		return filepath.Abs(d)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "localci", "machine"), nil
}

// Open is the account in dir. Nothing is read or made until Begin.
func Open(dir string) *Account {
	return &Account{dir: dir, own: map[string]*Held{}, write: writeFile}
}

// Default is the account of this machine, in Dir. When there is no directory to be had, Begin says why.
func Default() *Account {
	dir, err := Dir()
	a := Open(dir)
	a.err = err
	return a
}

// Tx is the account while its guard is held.
type Tx struct {
	a     *Account
	guard *os.File
}

// Begin makes the directory when it is missing and takes the guard without waiting: ErrBusy when another has it.
func (a *Account) Begin() (*Tx, error) {
	// The directory can be replaced between the opening and the lock, and a lock on a file that is no longer there
	// keeps nobody out: what is there now is opened instead.
	for range 3 {
		f, err := a.openGuard()
		if err != nil {
			return nil, err
		}
		if a.beforeLock != nil {
			a.beforeLock()
		}
		switch err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); {
		case errors.Is(err, syscall.EWOULDBLOCK):
			f.Close()
			return nil, ErrBusy
		case err != nil:
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		if sameFile(f, f.Name()) {
			return &Tx{a, f}, nil
		}
		f.Close()
	}
	return nil, ErrBusy
}

// Wait returns once the guard has been free. The kernel wakes it: it does not look again and again.
func (a *Account) Wait() {
	f, err := a.openGuard()
	if err != nil {
		return // Begin says why
	}
	flock(f, syscall.LOCK_EX)
	f.Close()
}

func (a *Account) openGuard() (*os.File, error) {
	if a.err != nil {
		return nil, a.err
	}
	if a.dir == "" {
		return nil, errors.New("no directory")
	}
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return nil, err
	}
	// What is in it is read by the other processes of this user, and only theirs.
	if fi, err := os.Stat(a.dir); err != nil {
		return nil, err
	} else if fi.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(a.dir, 0o700); err != nil {
			return nil, err
		}
	}
	return os.OpenFile(filepath.Join(a.dir, guardName), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
}

// flock is a variable for tests.
var flock = func(f *os.File, how int) error {
	for {
		if err := syscall.Flock(int(f.Fd()), how); err != syscall.EINTR {
			return err
		}
	}
}

// End gives the guard back.
func (t *Tx) End() { t.guard.Close() }

// View reads what others hold, and removes what belongs to nobody.
func (t *Tx) View() (View, error) {
	v := View{First: NoTicket}
	names, err := t.names()
	if err != nil {
		return v, err
	}
	for _, name := range names {
		path := filepath.Join(t.a.dir, name)
		if h := t.a.own[name]; h != nil && sameFile(h.f, path) {
			continue
		}
		data, held, problem := inspect(path)
		if !held {
			continue
		}
		e := Entry{ID: name, Problem: problem}
		if rest, ok := strings.CutPrefix(name, ticketPrefix); ok {
			seq, err := strconv.ParseUint(rest, 10, 64)
			if problem == nil && err != nil {
				e.Problem = errors.New("its name gives no place in line")
			}
			var waits ticket
			if e.Problem == nil {
				waits, e.Problem = parseTicket(data)
			}
			if e.Problem == nil {
				v.First = min(v.First, seq)
				v.Line = append(v.Line, Place{seq, clean(waits.Label)}) // the names, and so the places, are in order
				continue
			}
		} else if problem == nil {
			e.Reservation, e.Problem = parseReservation(data)
		}
		if e.Problem != nil {
			e.Problem = fmt.Errorf("%s: %w", path, e.Problem)
		}
		v.Others = append(v.Others, e)
	}
	return v, nil
}

// names are the entries of the directory.
func (t *Tx) names() ([]string, error) {
	des, err := os.ReadDir(t.a.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, d := range des {
		if n := d.Name(); strings.HasPrefix(n, reservationPrefix) || strings.HasPrefix(n, ticketPrefix) {
			names = append(names, n)
		}
	}
	return names, nil
}

// inspect tells whether the entry at path is held, and reads it. An entry whose lock is free has no owner and is
// removed. One that cannot be told either way is held, with the problem.
func inspect(path string) (data []byte, held bool, problem error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, true, err
	case !fi.Mode().IsRegular():
		return nil, true, errors.New("not a regular file")
	}
	// Open for writing: Linux over NFS refuses an exclusive lock otherwise, and a dead entry would hold for ever.
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, false, nil
	case err != nil:
		return nil, true, err
	}
	defer f.Close()
	switch err := flock(f, syscall.LOCK_EX|syscall.LOCK_NB); {
	case err == nil:
		os.Remove(path) // a directory that cannot be written to keeps it; it counts for nothing all the same
		return nil, false, nil
	case !errors.Is(err, syscall.EWOULDBLOCK):
		return nil, true, err
	}
	data, err = io.ReadAll(io.LimitReader(f, maxEntry+1))
	switch {
	case err != nil:
		return nil, true, err
	case len(data) > maxEntry:
		return nil, true, fmt.Errorf("larger than %d bytes", maxEntry)
	}
	return data, true, nil
}

// strict decodes one JSON document with no field unknown and nothing after it.
func strict(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more than one document")
	}
	return nil
}

func parseTicket(data []byte) (ticket, error) {
	var t struct {
		Label *string `json:"label"`
	}
	if err := strict(data, &t); err != nil {
		return ticket{}, err
	}
	if t.Label == nil {
		return ticket{}, errors.New("a field is missing")
	}
	return ticket{*t.Label}, nil
}

// parseReservation requires every field: a document that lacks one would read as holding nothing.
func parseReservation(data []byte) (Reservation, error) {
	var w struct {
		Label *string `json:"label"`
		Cost  *struct {
			MilliCPUs *int    `json:"milli_cpus"`
			Memory    *uint64 `json:"memory"`
			Docker    *uint64 `json:"docker"`
		} `json:"cost"`
		Observed *uint64 `json:"observed"`
		Alone    *bool   `json:"alone"`
	}
	if err := strict(data, &w); err != nil {
		return Reservation{}, err
	}
	c := w.Cost
	if w.Label == nil || w.Observed == nil || w.Alone == nil || c == nil || c.MilliCPUs == nil || c.Memory == nil || c.Docker == nil {
		return Reservation{}, errors.New("a field is missing")
	}
	if *c.MilliCPUs < 0 || *c.MilliCPUs > maxMilli {
		return Reservation{}, errors.New("its CPUs are out of range")
	}
	return Reservation{Label: clean(*w.Label), Cost: Cost{*c.MilliCPUs, *c.Memory, *c.Docker}, Observed: *w.Observed, Alone: *w.Alone}, nil
}

// clean drops control characters from a label and cuts it short: it is printed.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if len(s) > maxLabel {
		for s = s[:maxLabel]; !utf8.ValidString(s); s = s[:len(s)-1] {
		}
	}
	return s
}

// Held is an entry of this account's: the file stays locked until Release, or until the process ends.
type Held struct {
	Seq uint64 // of a ticket

	a    *Account
	name string
	f    *os.File
	data []byte // what the file says
}

// ID names the entry among those of every account on the machine: it is the Entry.ID that others read.
func (h *Held) ID() string { return h.name }

// Reserve writes a reservation and keeps it.
func (t *Tx) Reserve(r Reservation) (*Held, error) {
	var id [8]byte
	rand.Read(id[:])
	return t.create(fmt.Sprintf("%s%d-%x", reservationPrefix, os.Getpid(), id), marshal(r))
}

// Queue takes the place in line after every one there is.
func (t *Tx) Queue(label string) (*Held, error) {
	names, err := t.names()
	if err != nil {
		return nil, err
	}
	var last uint64
	for _, n := range names {
		if rest, ok := strings.CutPrefix(n, ticketPrefix); ok {
			if seq, err := strconv.ParseUint(rest, 10, 64); err == nil {
				last = max(last, seq)
			}
		}
	}
	h, err := t.create(fmt.Sprintf("%s%020d", ticketPrefix, last+1), marshalTicket(label))
	if h != nil {
		h.Seq = last + 1
	}
	return h, err
}

// Update makes a reservation say r. A file that was removed from under it, the whole directory included, is put back.
func (t *Tx) Update(h *Held, r Reservation) error { return t.keep(h, marshal(r)) }

// Keep puts a ticket back if it was removed from under its holder.
func (t *Tx) Keep(h *Held) error { return t.keep(h, h.data) }

func (t *Tx) keep(h *Held, data []byte) error {
	path := filepath.Join(t.a.dir, h.name)
	if !sameFile(h.f, path) {
		f, err := t.a.lockedFile(path, data)
		if err != nil {
			return err
		}
		h.f.Close()
		h.f, h.data = f, data
		return nil
	}
	if bytes.Equal(h.data, data) {
		return nil
	}
	h.data = nil // unknown until the write is whole
	if err := t.a.write(h.f, data); err != nil {
		return err
	}
	h.data = data
	return nil
}

func (t *Tx) create(name string, data []byte) (*Held, error) {
	f, err := t.a.lockedFile(filepath.Join(t.a.dir, name), data)
	if err != nil {
		return nil, err
	}
	h := &Held{a: t.a, name: name, f: f, data: data}
	t.a.own[name] = h
	return h, nil
}

// lockedFile makes the file at path, which must not be there, locked and holding data.
func (a *Account) lockedFile(path string, data []byte) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err = flock(f, syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		err = a.write(f, data)
	}
	if err != nil {
		os.Remove(path)
		f.Close()
		return nil, err
	}
	return f, nil
}

func writeFile(f *os.File, data []byte) error {
	if _, err := f.WriteAt(data, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(data)))
}

// sameFile reports whether the file at path is still the one that f has open.
func sameFile(f *os.File, path string) bool {
	there, err := os.Lstat(path)
	if err != nil {
		return false
	}
	mine, err := f.Stat()
	return err == nil && os.SameFile(there, mine)
}

// Release removes the entry. It needs no guard: nobody else removes or writes a file that is locked.
func (h *Held) Release() {
	path := filepath.Join(h.a.dir, h.name)
	if sameFile(h.f, path) {
		os.Remove(path)
	}
	h.f.Close()
	delete(h.a.own, h.name)
}

func marshal(r Reservation) []byte {
	r.Label = clean(r.Label)
	b, _ := json.Marshal(r) // strings, numbers and a bool: it cannot fail
	return b
}

func marshalTicket(label string) []byte {
	b, _ := json.Marshal(ticket{clean(label)})
	return b
}
