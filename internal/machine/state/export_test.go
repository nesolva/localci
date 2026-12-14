//go:build unix

package state

import "os"

// FailWrites makes every write of an entry fail with err, as a full disk would.
func (a *Account) FailWrites(err error) {
	a.write = func(*os.File, []byte) error { return err }
}
