# navi-standard

The **reference navi example** — the former `cmd/navi` reference navi, now the
`navi-standard` template (ADR 0058 decision 1). It is a complete, runnable navi
you host with `navi-standard run`, and the source a new navi repo is shaped
from.

Unlike `navi-full` (the nested-module kitchen sink that declares *everything*),
`navi-standard` is the in-tree example: it lives in the root module, so it can
use the runtime-config and logging seams the repo's own tools use. A real
out-of-repo navi imports only the public `github.com/flintwillow-software/opennavi`
module and composes itself through `navi.New` — see
[`templates/navi-full`](../navi-full/README.md) for that shape.

## Layout

```
navi-standard/
└── cmd/navi-standard/   # the navi definition and entry point (package main)
    ├── main.go     # the `navi-standard` CLI: run, portal, thought, health
    ├── host.go     # the `run` role: flags, log routing, and serving
    ├── reference.go# the navi's composition: options, connectors, portals
    └── *_test.go   # dispatch, health snapshot, queue-config, and guard tests
```

## Running

```bash
just build            # builds var/bin/opennavi and var/bin/navi-standard
./var/bin/navi-standard run --portal-addr 127.0.0.1:8090
opennavi portal tui --url http://127.0.0.1:8090
```

The operator's portal client is `opennavi` (ADR 0058 decision 1); a navi serves
its portal through `navi.WithPortal` and does not embed a terminal UI.
