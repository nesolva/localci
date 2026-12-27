package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// PutRequest keeps what a suite run was asked for, as the runner wrote it.
func (s *Store) PutRequest(ctx context.Context, run string, request json.RawMessage) error {
	return putRequest(ctx, s.w, run, request)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func putRequest(ctx context.Context, w execer, run string, request json.RawMessage) error {
	_, err := w.ExecContext(ctx, `INSERT INTO requests(run,request) VALUES(?,?)
		ON CONFLICT(run) DO UPDATE SET request=excluded.request`, run, string(request))
	return err
}

// Request is what PutRequest kept of a run, nil when it kept nothing (a run from before it did, or a check).
func (s *Store) Request(ctx context.Context, run string) (json.RawMessage, error) {
	var b string
	err := s.r.QueryRowContext(ctx, `SELECT request FROM requests WHERE run=?`, run).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return json.RawMessage(b), err
}

// SetRank gives a queued run another place in the line.
func (s *Store) SetRank(ctx context.Context, run string, rank float64) error {
	_, err := s.w.ExecContext(ctx, `UPDATE runs SET rank=? WHERE id=?`, rank, run)
	return err
}

// Park says that a queued run waits for the server to come back: the next one takes it up instead of cancelling it.
func (s *Store) Park(ctx context.Context, run string) error {
	_, err := s.w.ExecContext(ctx, `UPDATE requests SET parked=1 WHERE run=?`, run)
	return err
}

// Parked returns the queued runs a server left parked, first in line first.
func (s *Store) Parked(ctx context.Context) ([]Run, error) {
	return queryAll(ctx, s.r, `SELECT `+runSelect+` FROM runs WHERE state=? AND id IN (SELECT run FROM requests WHERE parked=1)
		ORDER BY rank, created, rowid`, []any{StateQueued}, scanRun)
}

// Unpark forgets that runs were parked, once they are in line again.
func (s *Store) Unpark(ctx context.Context) error {
	_, err := s.w.ExecContext(ctx, `UPDATE requests SET parked=0 WHERE parked=1`)
	return err
}
