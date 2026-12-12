# Client architecture

`rag` operates on one private repository per workspace. The last successfully applied commit is its base. A later HEAD observed on the server never silently replaces that base.

| Boundary | Start here | Responsibility |
| --- | --- | --- |
| CLI | [cli](internal/cli/root.go), [config](internal/config), [i18n](internal/i18n) | Validate input, select a server and render safe text or JSON. |
| Protocol | [protocol](internal/protocol), [remote](internal/remote/client.go) | Represent the v1 wire format and perform one bounded HTTPS exchange per method. |
| Transfer | [transfer](internal/transfer/coordinator.go) | Orchestrate sessions, safe retries, renewal and recovery. |
| Snapshots | [snapshot](internal/snapshot) | Build and verify the object graph with [chunking](../nas_server/pkg/chunking) and [objectfmt](../nas_server/pkg/objectfmt). |
| Filesystem | [worktree](internal/worktree) | Walk pinned directories, verify bytes and switch a completed tree into place. |
| Local state | [state](internal/state), [migrations](migrations) | Lock workspaces and keep the recovery journal and indexes outside the data directory. |

[Push](internal/transfer/push.go) saves the request key and exact manifest bytes before sending them. If the final reply is lost, the client checks the original session. [Pull](internal/transfer/pull.go) pins a commit, verifies downloaded blocks and checks again for local edits before [publishing the new tree](internal/transfer/checkout.go).

See [the CLI guide](README.md), [the original design in Traditional Chinese](docs/CLIENT_ARCHITECTURE.md) and the [local integration tests](tests).
