# 0004. The dashboard can install the next release, and that is the only thing its port can do

- Date: 2026-12-23
- Status: accepted; [0005](0005-stop-and-repeat-from-the-dashboard.md) adds two more buttons and what happens to the queue
- Applies to: localci (`serve`, the dashboard, `localci update`)

## Context
Nobody hears about a new release, and updating means remembering how localci was installed and restarting a background
service. The dashboard is where people look, but its TCP port is read-only on purpose: a page of any site can send
requests to 127.0.0.1.

## Decision
`serve` asks GitHub for the latest release every six hours and the dashboard shows a banner with one button. The port
takes one write, `POST /update`, without parameters. It must come from the dashboard's own origin and carry a key that is
only on its pages. What it installs is fixed in the binary: the latest release, newer than what runs, whose checksums
the maintainer signed (the cosign key is compiled in; the check is ECDSA over the file, with the standard library). It
is looked up again when the button is pressed.

The binary is replaced by a rename once the new one has started and named its version. The server restarts when no run is
active, by replacing its own process (`exec`), so launchd, systemd and a terminal see the same process and
need no cooperation. Homebrew's files are Homebrew's: there the update is `brew upgrade`.

## Options considered
- Only show the command to type: safe, and what people already do not do. It stays as the fallback where the binary
  belongs to another user.
- Send the button through the socket's token: the token would have to reach the browser, which is what the socket
  exists to avoid.
- Restart at once and requeue the runs that are going: loses the work of whoever is waiting.
- Update without asking: a tool that runs your code should not change by itself.

## Consequences
Pull request checks are not held back, so a machine that always has one going keeps running the old release until it does
not; the banner says so. Suites are held only so long for that: see [0005](0005-stop-and-repeat-from-the-dashboard.md).
Changing the signing key needs a release signed with the old one.

## Enforcement
- `internal/server/update_test.go` (who may press the button), `internal/update/update_test.go` (what may be installed;
  the compiled key is `cosign.pub`).
