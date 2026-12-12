# TLA+ models

Models of the concurrent protocols in perf-agent, checked exhaustively with
TLC over small configurations. `make tla` downloads the pinned `tla2tools.jar`
(sha256-verified, into `.build/tla/`) and checks every `*.cfg` in this
directory against its `.tla` spec; CI runs the same target. Java 11 or newer
is required.

| Model | What it checks |
|-------|----------------|
| `GrantQuota` | The `--gpu-max-workers` grant protocol: workers ask the agent before loading CUPTI, replies can be lost, workers die, and the agent can restart and lose its ledger. Invariants: no more than `N` workers ever hold or can act on a grant (`Cap`), every such worker is charged (`Covered`), and a delivered grant is never revoked (`NoRevoke`). |

## Checking that a model can fail

A model that passes only proves something if breaking the protocol makes it
fail. When changing a model, weaken the property it guards and confirm TLC
reports the violation. For `GrantQuota`, changing either `< N` in `CanGrant`
to `<= N` must make TLC report `Invariant Cap is violated`.
