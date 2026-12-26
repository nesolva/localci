package main

import (
	"os/user"
)

// agentEnv is how the coding agents mark the commands they run, most specific first.
var agentEnv = []struct{ key, name string }{
	{"CLAUDECODE", "claude-code"},
	{"CURSOR_AGENT", "cursor"},
	{"GEMINI_CLI", "gemini-cli"},
	{"CODEX_SANDBOX", "codex"},
	{"CODEX_THREAD_ID", "codex"},
}

// requester is who a run is for, as the lists and the dashboard name it: $LOCALCI_BY, else the user and the agent that
// typed the command, `ana (claude-code)`. It stays on this machine.
func requester(getenv func(string) string, username string) string {
	if by := getenv("LOCALCI_BY"); by != "" {
		return by
	}
	agent := getenv("AI_AGENT") // what an agent without a mark of its own may set to its name
	for _, a := range agentEnv {
		if getenv(a.key) != "" {
			agent = a.name
			break
		}
	}
	switch {
	case username == "":
		return agent
	case agent == "":
		return username
	}
	return username + " (" + agent + ")"
}

func username() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}
