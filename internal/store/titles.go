package store

import "context"

// TestTitle is where a test lives and what it is called, as one run reported it.
type TestTitle struct {
	File, Title string
}

// SuiteTests returns every test the stored runs of the suite have seen, test id → file and title from the latest run
// that had it. Runs of pull requests from forks are left out: their report is not trusted to teach anything.
func (s *Store) SuiteTests(ctx context.Context, suite string) (map[string]TestTitle, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT test, file, title FROM (
			SELECT t.test, t.file, t.title,
				ROW_NUMBER() OVER (PARTITION BY t.test ORDER BY r.created DESC, r.rowid DESC, t.retry DESC) AS rn
			FROM tests t JOIN runs r ON r.id = t.run
			WHERE r.suite=? AND r.kind=? AND r.fork=0)
		WHERE rn=1`, suite, KindSuite)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]TestTitle{}
	for rows.Next() {
		var id string
		var t TestTitle
		if err := rows.Scan(&id, &t.File, &t.Title); err != nil {
			return nil, err
		}
		out[id] = t
	}
	return out, rows.Err()
}
