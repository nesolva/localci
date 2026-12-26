package server

import (
	"github.com/nesolva/localci/internal/compare"
	"github.com/nesolva/localci/internal/report"
	"github.com/nesolva/localci/internal/trends"
)

// The JSON the local API speaks. The agent CLI decodes the same types, so a field added here reaches both.

// Head is one repository a run tests.
type Head struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch,omitempty"`
	SHA    string `json:"sha,omitempty"`
	PR     int    `json:"pr,omitempty"`
	// Dir is the checkout whose working tree the run tests; Dirty says it held uncommitted tracked changes.
	Dir   string `json:"dir,omitempty"`
	Dirty bool   `json:"dirty,omitempty"`
}

// Run is a suite run or a check, as the lists and the run page show it.
type Run struct {
	ID     string `json:"id"`
	Suite  string `json:"suite"`
	Kind   string `json:"kind"` // suite | check
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Infra is why the stack or the tenant flow broke (one printable line); set, the run is an infrastructure
	// failure: its status is error, `wait` exits 3 and its interrupted tests are not counted as failed.
	Infra string `json:"infra,omitempty"`
	// Outcome says why a failed run failed when the exit code depends on it: `timeout` (the suite's timeout stopped
	// it, `wait` exits 4) or `no_tests_matched` (an explicit filter selected no test, exit 2).
	Outcome string `json:"outcome,omitempty"`
	Trigger string `json:"trigger,omitempty"`
	// RequestedBy is who asked for the run: the author of a push or pull request, or for `localci run` the user and the
	// agent it was typed by, such as `ana (claude-code)`.
	RequestedBy string `json:"requested_by,omitempty"`
	// Filter is what narrowed the run to some tests, as typed (`--grep "pays"`); absent when it asked for all.
	Filter   string `json:"filter,omitempty"`
	Heads    []Head `json:"heads,omitempty"`
	Created  int64  `json:"created"`
	Started  int64  `json:"started,omitempty"`
	Finished int64  `json:"finished,omitempty"`
	// Tests is how many tests the run plans (or has recorded, when more); 0 for a check.
	Tests  int `json:"tests"`
	Passed int `json:"passed"`
	Failed int `json:"failed"`
	Shards int `json:"shards,omitempty"`
	// Lanes is set while a run whose number of test processes moves has not ended; it says more than Shards, which
	// stays what was planned.
	Lanes *Lanes `json:"lanes,omitempty"`
	// Affected: the run chose only the tests its diff can affect; it posts localci/<suite> (affected).
	Affected bool `json:"affected,omitempty"`
	// ETAMS is the time until the run ends, from earlier runs' medians; 0 when unknown. For a queued run it includes
	// StartsInMS, the wait for the runs of its suite ahead of it, which can be known when the rest is not.
	ETAMS      int64 `json:"eta_ms,omitempty"`
	StartsInMS int64 `json:"starts_in_ms,omitempty"`
	// UsualMS is how long runs like this one take (the median of the last ones that passed); only on an active run.
	UsualMS int64 `json:"usual_ms,omitempty"`
	// Waiting is what a queued run waits for; absent once it runs.
	Waiting *Waiting `json:"waiting,omitempty"`
}

// Lanes is how many test processes a run has open or opening, the most it may have, and what made it lower them
// (empty when nothing did).
type Lanes struct {
	Lanes int    `json:"lanes"`
	Max   int    `json:"max"`
	Why   string `json:"why,omitempty"`
}

// Waiting says what keeps a queued run from starting. Why is one of suite (another run
// of its suite), update (the server is about to restart), queued, load, memory, swap, pressure, probe or alone; Detail is a line a person can read, with the figures.
type Waiting struct {
	Why    string `json:"why"`
	Detail string `json:"detail,omitempty"`
}

// Gate is whether the machine lets new work start. State is open or closed; Reason names the signal that holds it
// closed. Since is when it got into that state (unix ms).
type Gate struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	Since  int64  `json:"since,omitempty"`
}

// ShardLabel is the label of shard n: "serial" for 0, the lane of the serial group and the reruns.
func ShardLabel(n int) string {
	if n == 0 {
		return "serial"
	}
	return ""
}

// ShardInfo is one shard of a run with where its log lives.
type ShardInfo struct {
	N     int    `json:"n"`
	State string `json:"state"`
	// Label names the shard when its number does not: "serial" for shard 0 (the serial group and the reruns),
	// empty for the others.
	Label   string `json:"label"`
	LogPath string `json:"log_path,omitempty"`
}

// PrepareInfo is what one prepare step of a run did. Reason says why a step that ran could not be skipped; it is
// empty for a skipped step and for a run from before the reason was recorded.
type PrepareInfo struct {
	Repo    string `json:"repo"`
	Run     string `json:"run"`
	Skipped bool   `json:"skipped,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// StackInfo is what the run's shared stack was seen to use: CPUs in cores, memory in bytes.
type StackInfo struct {
	CPUs   float64 `json:"cpus"`
	Memory int64   `json:"memory"`
}

// PlanInfo is what a run's plan said about its mode and limits: the mode (fast or slow), the most lanes it may have
// where they move (0 where they do not) and what held its shard count down, if anything.
type PlanInfo struct {
	Mode      string `json:"mode,omitempty"`
	Max       int    `json:"max,omitempty"`
	LimitedBy string `json:"limited_by,omitempty"`
}

// said is whether the plan has anything to tell about the mode or a limit: a run planned with no mode and held down
// by the machine alone has not.
func (p PlanInfo) said() bool {
	return p.Mode != "" || p.LimitedBy == "max_shards" || p.LimitedBy == "slow"
}

// RunDetail is a run with its shards, its prepare steps and, when its shards shared one, the stack's cost.
type RunDetail struct {
	Run
	ShardList []ShardInfo   `json:"shard_list,omitempty"`
	Prepare   []PrepareInfo `json:"prepare,omitempty"`
	Stack     *StackInfo    `json:"stack,omitempty"`
	Plan      *PlanInfo     `json:"plan,omitempty"`
	// Now is the tests running at this moment, by shard.
	Now []RunningTest `json:"now,omitempty"`
}

// RunningTest is a test that has begun and not ended. UsualMS is its median time, 0 when it was never measured.
type RunningTest struct {
	Shard   int    `json:"shard"`
	Label   string `json:"label"` // the shard's ShardInfo.Label
	Test    string `json:"test"`
	Title   string `json:"title"`
	File    string `json:"file"`
	Line    int    `json:"line,omitempty"`
	Started int64  `json:"started,omitempty"`
	UsualMS int64  `json:"usual_ms,omitempty"`
}

// RunList answers GET /api/runs. Cursor is the newest event number at the time of the call: pass it back as
// ?since= to get only the runs touched since.
type RunList struct {
	Runs   []Run `json:"runs"`
	Total  int   `json:"total"`
	Cursor int64 `json:"cursor"`
}

// NetworkError is a failed request seen by the page.
type NetworkError = report.NetworkError

// Failure is the agent-ready report of one failed test.
type Failure struct {
	Test       string         `json:"test"`
	Title      string         `json:"title"`
	File       string         `json:"file"`
	Line       int            `json:"line,omitempty"`
	Shard      int            `json:"shard"`
	Label      string         `json:"label"` // the shard's ShardInfo.Label
	MS         int64          `json:"ms"`
	Status     string         `json:"status"`
	Class      string         `json:"class,omitempty"`
	Step       string         `json:"step,omitempty"`
	Message    string         `json:"message,omitempty"`
	Expected   string         `json:"expected,omitempty"`
	Actual     string         `json:"actual,omitempty"`
	Location   string         `json:"location,omitempty"`
	Aria       string         `json:"aria,omitempty"`
	Console    []string       `json:"console,omitempty"`
	Network    []NetworkError `json:"network,omitempty"`
	Screenshot string         `json:"screenshot,omitempty"`
	Trace      string         `json:"trace,omitempty"`
}

// FailureList answers GET /api/runs/{id}/failures. Total counts every failure of the run, Failures only the ones
// newer than ?since=.
type FailureList struct {
	Run      Run       `json:"run"`
	Total    int       `json:"total"`
	Failures []Failure `json:"failures"`
	Cursor   int64     `json:"cursor"`
}

// SubmitRequest is the body of POST /api/runs.
type SubmitRequest struct {
	Suite  string   `json:"suite,omitempty"`
	Checks bool     `json:"checks,omitempty"` // run the pull request checks of the checkout in Dir
	Grep   string   `json:"grep,omitempty"`
	Failed string   `json:"failed,omitempty"` // a run id: only the tests that failed in it
	Files  []string `json:"files,omitempty"`
	// Dir is the checkout the command ran in; its working tree is what gets tested.
	Dir string `json:"dir,omitempty"`
	// By says who asks, for the dashboard and the lists; "cli" when empty. It is a label and grants nothing.
	By    string `json:"by,omitempty"`
	Force bool   `json:"force,omitempty"` // checks: run even when the same tree already passed
	// Affected runs only the tests the diff can affect; Base is the branch it starts from (default branch when
	// empty) and Explain stops after the choice, running no test.
	Affected bool   `json:"affected,omitempty"`
	Base     string `json:"base,omitempty"`
	Explain  bool   `json:"explain,omitempty"`
	// Mode is `fast` or `slow` (empty: the suite's, else fast) and MaxShards a limit on the run's shards (0: none).
	Mode      string `json:"mode,omitempty"`
	MaxShards int    `json:"max_shards,omitempty"`
	// First puts the run ahead of the ones of its suite that wait. A run of only what failed always goes ahead.
	First bool `json:"first,omitempty"`
	// Watch is a run of `localci watch`: it replaces the last one of the same checkout and filter, and notifies nobody.
	Watch bool `json:"watch,omitempty"`
}

// Comparison answers GET /api/compare: what changed from one run to a later one.
type Comparison struct {
	From    Run            `json:"from"`
	To      Run            `json:"to"`
	Broke   []compare.Test `json:"broke,omitempty"`
	Fixed   []compare.Test `json:"fixed,omitempty"`
	Failing []compare.Test `json:"failing,omitempty"`
	Slower  []compare.Test `json:"slower,omitempty"`
	Faster  []compare.Test `json:"faster,omitempty"`
	Added   []compare.Test `json:"added,omitempty"` // only in To
	Gone    []compare.Test `json:"gone,omitempty"`  // only in From
	Same    int            `json:"same"`
}

// Trends answers GET /api/trends.
type Trends struct {
	Weeks  int            `json:"weeks"`
	Suites []trends.Suite `json:"suites"`
}

// Skipped is a check that was left out, and why.
type Skipped struct {
	Workflow string `json:"workflow"`
	Job      string `json:"job"`
	Reason   string `json:"reason"`
}

// SubmitResult answers POST /api/runs.
type SubmitResult struct {
	Runs    []Run     `json:"runs"`
	Skipped []Skipped `json:"skipped,omitempty"`
	Cursor  int64     `json:"cursor"`
}

// Queue answers GET /api/queue: what is running or waiting, oldest first.
type Queue struct {
	Runs    []Run `json:"runs"`
	Waiting int   `json:"waiting"` // admissions waiting for machine capacity
	// Gate is the machine's say on new work; absent when localci does not read the machine (`capacity.gate: off`).
	Gate *Gate `json:"gate,omitempty"`
	// Others is what the other localci on this machine hold or wait for: those that run first, then the line in
	// order. What this server's own work holds is not in it (see Runs). Absent when there is nothing, and with
	// `capacity.gate: off`.
	Others []Holder `json:"others,omitempty"`
}

// Holder is a reservation of another localci on this machine, or its place in line for one. State is running,
// waiting, unreadable (an entry of the shared account that cannot be read, so it counts as the whole machine) or
// unknown (the account itself could not be read: it is then the only row, and says nothing of who is there).
type Holder struct {
	// Label is what the holder calls its work, such as a run id of its own. It is another process's text.
	Label     string `json:"label"`
	State     string `json:"state"`
	MilliCPUs int    `json:"milli_cpus,omitempty"` // thousandths of a CPU
	Memory    uint64 `json:"memory,omitempty"`
	Docker    uint64 `json:"docker,omitempty"`
	Alone     bool   `json:"alone,omitempty"` // nothing else may run beside it
	// Waiting is how far back in the line a waiting one is.
	Waiting *Waiting `json:"waiting,omitempty"`
	// Problem is why an unreadable entry, or for unknown the account, cannot be read.
	Problem string `json:"problem,omitempty"`
}

// Worker is a machine that runs shards: this one first, then every worker that joined.
type Worker struct {
	Name       string `json:"name"`
	CPUs       int    `json:"cpus"`
	UsedCPUs   int    `json:"used_cpus"`
	Memory     uint64 `json:"memory"`
	UsedMemory uint64 `json:"used_memory"`
	Running    int    `json:"running"`
	// Remote workers (joined with a token): how many shards they take at once, whether they are connected, which
	// shards they run, and when they were last heard from (unix ms).
	Remote   bool     `json:"remote,omitempty"`
	Capacity int      `json:"capacity,omitempty"`
	Status   string   `json:"status,omitempty"` // online | offline | revoked
	Shards   []string `json:"shards,omitempty"`
	LastSeen int64    `json:"last_seen,omitempty"`
}

// Workers answers GET /api/workers.
type Workers struct {
	Workers []Worker `json:"workers"`
}

// Error is the body of every failed call.
type Error struct {
	Error string `json:"error"`
}
