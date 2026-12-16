# Verify recipe

## Model checks (only when `specs/` changes)

Needs Java and `tla2tools.jar` (release 1.7.4, TLC 2.19), kept outside the repository. Nothing runs them in `make ci`.

The design, one config (`MachineState.cfg` must end with "No error has been found"):

```bash
cd specs && java -Xmx2g -cp "$TLA_JAR" tlc2.TLC -workers 2 -metadir "$(mktemp -d)" -config MachineState.cfg MachineState.tla
```

All 20 configs, the design and every way to break it, each against the verdict in `specs/expected-machine-state.txt`
(about half a minute; exit 0 when all ended as expected):

```bash
TLA_JAR=/path/to/tla2tools.jar scripts/model-machine-state.sh
```

Last checked: 2026-12-15 (TLC 2.19, Java 21, macOS arm64).
