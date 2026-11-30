package workflow

import (
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// defaultTimeout is GitHub's job timeout when timeout-minutes is not set.
const defaultTimeout = 360 * time.Minute

// toolchains maps the setup-* actions localci replaces to the tool name and
// the `with` keys that carry the version.
var toolchains = map[string]struct{ tool, key, file string }{
	"actions/setup-node":   {"node", "node-version", "node-version-file"},
	"actions/setup-java":   {"java", "java-version", "java-version-file"},
	"actions/setup-python": {"python", "python-version", "python-version-file"},
	"actions/setup-go":     {"go", "go-version", "go-version-file"},
}

// planWorkflow plans one workflow file for ev.
func planWorkflow(repo, file string, data []byte, ev Event, sha string) ([]Check, []Skip) {
	wfName := file
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil || root.Kind != yaml.DocumentNode || len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		reason := "the file is not a workflow mapping"
		if err != nil {
			reason = err.Error()
		}
		return []Check{finish(Check{Repo: repo, Workflow: wfName, Job: "-", Name: wfName,
			Unsupported: "invalid workflow file: " + reason})}, nil
	}
	keys, top := mapPairs(root.Content[0])
	var onNode *yaml.Node
	for _, k := range keys {
		// YAML 1.1 readers turn an unquoted `on` into the boolean true.
		if k == "on" || k == "true" || k == "True" {
			onNode = top[k]
		}
	}
	if n := top["name"]; n != nil && scalar(n) != "" {
		wfName = scalar(n)
	}

	trig, ok := readTriggers(onNode)[ev.Name]
	if !ok {
		return nil, []Skip{{Workflow: wfName, Reason: "does not trigger on " + ev.Name}}
	}
	if r := trig.skipReason(ev); r != "" {
		return nil, []Skip{{Workflow: wfName, Reason: r}}
	}

	base := &scope{event: ev, sha: sha, env: map[string]string{}, rawEnv: map[string]bool{}}
	wfBad := trig.invalidPatterns()
	wfEnv := resolveEnv(top["env"], base, &wfBad, base.rawEnv)
	wfShell, wfDir := runDefaults(top["defaults"])

	// A job is planned after the jobs it needs, so it knows which of them
	// are skipped; the plan keeps the file's order.
	jobKeys, jobs := mapPairs(top["jobs"])
	type planned struct {
		checks []Check
		skips  []Skip
	}
	out := map[string]*planned{}
	undecided := map[string]bool{} // jobs skipped without anyone deciding it
	results := map[string]string{} // needs.<id>.result of every planned job
	visiting := map[string]bool{}
	var plan func(id string)
	plan = func(id string) {
		if out[id] != nil || visiting[id] {
			return // planned, or a cycle GitHub rejects anyway
		}
		visiting[id] = true
		_, j := mapPairs(jobs[id])
		d := deps{results: map[string]string{}}
		for _, n := range strList(j["needs"]) {
			if jobs[n] == nil {
				continue
			}
			plan(n)
			d.results[n] = results[n]
			if results[n] == "skipped" {
				d.skipped = append(d.skipped, n)
				d.undecided = d.undecided || undecided[n]
			}
		}
		c, s := planJob(repo, wfName, id, jobs[id], base, wfEnv, wfShell, wfDir, wfBad, d)
		out[id] = &planned{c, s}
		// A planned job is taken to pass, the way success() is.
		results[id] = "success"
		if len(c) == 0 {
			results[id] = "skipped"
			undecided[id] = slices.ContainsFunc(s, func(k Skip) bool { return k.Undecided })
		}
	}
	var checks []Check
	var skips []Skip
	for _, id := range jobKeys {
		plan(id)
	}
	for _, id := range jobKeys {
		if p := out[id]; p != nil {
			checks = append(checks, p.checks...)
			skips = append(skips, p.skips...)
		}
	}
	return checks, skips
}

// deps is what a job knows of the jobs it needs: their needs.<id>.result, and
// those that are skipped.
type deps struct {
	results map[string]string
	skipped []string
	// undecided is set when one of the skipped jobs was skipped undecided.
	undecided bool
}

// resolveEnv resolves the values of an env: block. A value written from a
// branch or ref name that is not safe in a command is kept (the job gets it as
// an environment variable) and recorded in raw, so that text which reads it
// through env.<name> does not get it either. raw is nil for a step's own env:,
// which no expression reads.
func resolveEnv(n *yaml.Node, sc *scope, bad *[]string, raw map[string]bool) map[string]string {
	keys, vals := mapPairs(n)
	out := map[string]string{}
	for _, k := range keys {
		v, b, r := sc.substEnv(scalar(vals[k]))
		*bad = append(*bad, b...)
		out[k] = v
		if raw != nil {
			raw[k] = r
		}
	}
	return out
}

func runDefaults(n *yaml.Node) (shell, dir string) {
	_, d := mapPairs(n)
	_, run := mapPairs(d["run"])
	return scalar(run["shell"]), scalar(run["working-directory"])
}

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

func planJob(repo, wf, id string, n *yaml.Node, base *scope, wfEnv map[string]string, wfShell, wfDir string, wfBad []string, d deps) ([]Check, []Skip) {
	_, j := mapPairs(n)

	if u := scalar(j["uses"]); u != "" {
		sc := &scope{event: base.event, sha: base.sha, env: wfEnv, needs: d.results}
		if r, und := skipReason(scalar(j["if"]), sc, d); r != "" {
			return nil, []Skip{{Workflow: wf, Job: id, Reason: r, Undecided: und}}
		}
		return []Check{finish(Check{Repo: repo, Workflow: wf, Job: id, Name: id, NeedsActions: true, Timeout: defaultTimeout,
			Unsupported: "reusable workflow " + u + " is not supported"})}, nil
	}

	_, strat := mapPairs(j["strategy"])
	combos, mxBad := expandMatrix(strat["matrix"])
	if j["strategy"] != nil && j["strategy"].Kind == yaml.ScalarNode {
		mxBad = "strategy is computed at run time"
	}

	var checks []Check
	var skips []Skip
	if len(combos) == 0 {
		return nil, []Skip{{Workflow: wf, Job: id, Reason: "strategy.matrix expands to no jobs"}}
	}
	for _, cb := range combos {
		sc := &scope{event: base.event, sha: base.sha, matrix: cb.vals, typed: cb.typed, env: wfEnv, needs: d.results,
			rawEnv: maps.Clone(base.rawEnv)}
		bad := append([]string{}, wfBad...)
		if mxBad != "" {
			bad = append(bad, mxBad)
		}
		sub := func(s string) string {
			out, b := sc.subst(s)
			bad = append(bad, b...)
			return out
		}

		rawName := scalar(j["name"])
		name := id
		if rawName != "" {
			name = sub(rawName)
		}
		// A name that reads the matrix is the author's to make unique; any other
		// gets GitHub's default suffix. The suffix a name lacks is kept in Cell.
		cell := ""
		if !strings.Contains(rawName, "matrix.") {
			name += cb.suffix()
		} else {
			cell = cb.suffix()
		}

		if r, und := skipReason(scalar(j["if"]), sc, d); r != "" {
			skips = append(skips, Skip{Workflow: wf, Job: name, Reason: r, Undecided: und})
			continue
		}

		jobEnv := resolveEnv(j["env"], sc, &bad, sc.rawEnv)
		env := merge(wfEnv, jobEnv)
		sc.env = env
		shell, dir := wfShell, wfDir
		if s, d := runDefaults(j["defaults"]); s != "" || d != "" {
			if s != "" {
				shell = s
			}
			if d != "" {
				dir = d
			}
		}

		c := Check{Repo: repo, Workflow: wf, Job: id, Name: name, Cell: cell, Env: nonEmpty(env), Matrix: nonEmpty(cb.vals), Timeout: defaultTimeout}
		if t := scalar(j["timeout-minutes"]); t != "" {
			var m float64
			if _, err := fmt.Sscanf(sub(t), "%g", &m); err == nil && m > 0 {
				c.Timeout = time.Duration(m * float64(time.Minute))
			} else {
				bad = append(bad, "timeout-minutes: "+t)
			}
		}
		c.Container = readContainer(j["container"], sub)
		c.Services = readServices(j["services"], sub)

		if stepNodes := j["steps"]; stepNodes != nil {
			for _, sn := range stepNodes.Content {
				planStep(&c, sn, sc, shell, dir, &bad)
			}
		}
		for _, s := range c.Steps {
			if s.Run != "" {
				for _, t := range dockerTags(s.Run) {
					if !contains(c.DockerTags, t) {
						c.DockerTags = append(c.DockerTags, t)
					}
				}
			}
		}
		c.Unsupported = strings.Join(dedupe(bad), "; ")
		checks = append(checks, finish(c))
	}
	return checks, skips
}

// skipReason says why GitHub would not run a job with this if: and these
// needs, or "" when it would. undecided is set when nobody decided: the if:
// cannot be evaluated here, or the job needs one skipped for that.
func skipReason(cond string, sc *scope, d deps) (reason string, undecided bool) {
	// Without a status function GitHub adds success() to a job's if:, which
	// is false once a job it needs is skipped.
	if len(d.skipped) > 0 && !usesStatus(cond) {
		return "needs " + d.skipped[0] + ", which is skipped", d.undecided
	}
	if cond == "" {
		return "", false
	}
	jsc := *sc
	jsc.needSkipped = len(d.skipped) > 0
	jsc.jobIf = true
	run, _, err := jsc.condition(cond)
	switch {
	case err != nil:
		// A job GitHub may not run (a deploy behind a secret or a variable)
		// is not run here either.
		return "if: " + cond + " cannot be decided before the job runs (" + err.Error() + ")", true
	case !run:
		return "if: " + cond + " is false", false
	}
	return "", false
}

func planStep(c *Check, n *yaml.Node, sc *scope, shell, dir string, bad *[]string) {
	_, s := mapPairs(n)
	sub := func(v string) string {
		out, b := sc.subst(v)
		*bad = append(*bad, b...)
		return out
	}
	st := Step{ID: scalar(s["id"]), Name: sub(scalar(s["name"]))}
	if cond := scalar(s["if"]); cond != "" {
		run, always, err := sc.condition(cond)
		if err != nil {
			*bad = append(*bad, "if: "+err.Error())
		} else if !run {
			return
		} else {
			st.Always = always
		}
	}
	st.ContinueOnError = scalar(s["continue-on-error"]) == "true"
	// Expressions in `with` only matter when the step is kept: a dropped
	// checkout or cache step never reports them.
	withKeys, withNodes := mapPairs(s["with"])
	with := map[string]string{}
	var withBad []string
	for _, k := range withKeys {
		v, b := sc.subst(scalar(withNodes[k]))
		with[k] = v
		withBad = append(withBad, b...)
	}

	if uses := scalar(s["uses"]); uses != "" {
		action, _, _ := strings.Cut(uses, "@")
		if tc, ok := toolchains[action]; ok {
			*bad = append(*bad, withBad...)
			switch {
			case with[tc.key] != "":
				if c.Toolchain == nil {
					c.Toolchain = map[string]string{}
				}
				c.Toolchain[tc.tool] = with[tc.key]
			case with[tc.file] != "":
				if c.Toolchain == nil {
					c.Toolchain = map[string]string{}
				}
				c.Toolchain[tc.tool] = "file:" + with[tc.file]
			}
			return
		}
		// The checkout is done by localci; caches are warm on this machine.
		if action == "actions/checkout" && with["repository"] == "" && with["path"] == "" && with["ref"] == "" {
			return
		}
		if action == "actions/cache" || strings.HasPrefix(action, "actions/cache/") {
			return
		}
		*bad = append(*bad, withBad...)
		st.Uses, st.With = uses, nonEmpty(with)
		if st.Name == "" {
			st.Name = "Run " + uses
		}
		c.NeedsActions = true
	} else {
		st.Run = sub(scalar(s["run"]))
		if st.Run == "" {
			*bad = append(*bad, "step without run or uses")
		}
		if st.Name == "" {
			first, _, _ := strings.Cut(strings.TrimSpace(st.Run), "\n")
			st.Name = "Run " + first
		}
		st.Shell, st.WorkingDirectory = shell, dir
		if v := scalar(s["shell"]); v != "" {
			st.Shell = v
		}
		if v := scalar(s["working-directory"]); v != "" {
			st.WorkingDirectory = sub(v)
		}
	}
	st.Env = nonEmpty(resolveEnv(s["env"], sc, bad, nil))
	c.Steps = append(c.Steps, st)
}

func readContainer(n *yaml.Node, sub func(string) string) *Container {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		return &Container{Image: sub(n.Value)}
	}
	_, m := mapPairs(n)
	return &Container{Image: sub(scalar(m["image"])), Env: subMap(m["env"], sub), Ports: subList(m["ports"], sub),
		Volumes: subList(m["volumes"], sub), Options: sub(scalar(m["options"]))}
}

func readServices(n *yaml.Node, sub func(string) string) []Service {
	keys, vals := mapPairs(n)
	var out []Service
	for _, k := range keys {
		_, m := mapPairs(vals[k])
		image := scalar(vals[k])
		if vals[k].Kind == yaml.MappingNode {
			image = scalar(m["image"])
		}
		out = append(out, Service{Name: k, Image: sub(image), Env: subMap(m["env"], sub), Ports: subList(m["ports"], sub),
			Volumes: subList(m["volumes"], sub), Options: sub(scalar(m["options"]))})
	}
	return out
}

func subMap(n *yaml.Node, sub func(string) string) map[string]string {
	keys, vals := mapPairs(n)
	out := map[string]string{}
	for _, k := range keys {
		out[k] = sub(scalar(vals[k]))
	}
	return nonEmpty(out)
}

func subList(n *yaml.Node, sub func(string) string) []string {
	var out []string
	for _, v := range strList(n) {
		out = append(out, sub(v))
	}
	return out
}

func nonEmpty(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}

func contains(l []string, s string) bool {
	for _, v := range l {
		if v == s {
			return true
		}
	}
	return false
}

func dedupe(l []string) []string {
	var out []string
	for _, s := range l {
		if !contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func finish(c Check) Check {
	c.Key = computeKey(c)
	return c
}

// workflowFile reports whether p is a workflow definition path.
func workflowFile(p string) bool {
	if path.Dir(p) != ".github/workflows" {
		return false
	}
	e := path.Ext(p)
	return e == ".yml" || e == ".yaml"
}
