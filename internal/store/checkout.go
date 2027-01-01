package store

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
)

// OfPullRequest reports whether the run tests the head of a pull request.
func (r Run) OfPullRequest() bool {
	var heads []struct{ PR int }
	_ = json.Unmarshal(r.Heads, &heads)
	return slices.ContainsFunc(heads, func(h struct{ PR int }) bool { return h.PR > 0 })
}

// InCheckout is where a reader of the run finds loc, a file (with or without `:line`) as the tests named it. Tests run
// in a copy localci keeps under `workspaces/<suite>/<owner>__<name>/` and empties before the next run, so an edit there
// is lost: the answer is the same file in the checkout the run was asked for, or, when it had none (a pull request),
// the path inside the repository. Anything else stays as it is.
func (r Run) InCheckout(loc string) string {
	_, rest, ok := strings.Cut(filepath.ToSlash(loc), "/workspaces/")
	parts := strings.SplitN(rest, "/", 3)
	if !ok || len(parts) < 3 || parts[0] != r.Suite || !filepath.IsLocal(parts[2]) {
		return loc
	}
	var heads []struct{ Repo, Dir string }
	_ = json.Unmarshal(r.Heads, &heads)
	for _, h := range heads {
		if h.Dir != "" && strings.ReplaceAll(h.Repo, "/", "__") == parts[1] {
			return filepath.Join(h.Dir, parts[2])
		}
	}
	return parts[2]
}
