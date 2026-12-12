# Server architecture

The server is the authority for access, quota and the latest committed snapshot. A single `ragd` process owns writes. `ragctl` has no database access.

```mermaid
flowchart LR
    C[rag] -->|HTTPS + token| H[httpapi]
    A[ragctl] -->|Unix socket| S[adminsocket]
    S --> M[admin]
    H --> T[transfer]
    M --> T
    T --> D[storage]
    D --> Q[(SQLite)]
    D --> B[(Block volume)]
```

| Boundary | Start here | Invariant |
| --- | --- | --- |
| Startup | [cmd/ragd](cmd/ragd/main.go) | Recover interrupted operations before admitting traffic. |
| Public API | [httpapi](internal/httpapi/metadata.go), [auth](internal/auth/tokens.go) | Resolve the owner from the grant for every request. Keep error codes stable across languages. |
| Administration | [adminsocket](internal/adminsocket), [admin](internal/admin) | Verify local peer identity and coordinate maintenance with active requests. |
| Transfers | [Coordinator](internal/transfer/coordinator_linux.go), [session types](internal/transaction/types.go) | Stop new I/O and drain existing work before releasing a lease. |
| Persistence | [storage](internal/storage), [migrations](migrations) | Publish verified bytes before SQLite references. Keep migrations forward-only. |

A [reservation](internal/storage/push_reserve.go) accounts for capacity and pins existing blocks. [Finalize](internal/storage/push_finalize.go) checks the grant, lease and expected parent again, then updates HEAD, references, quota and the replayable result in one transaction. A stale writer cannot overwrite a newer version.

[Pull](internal/storage/pull_linux.go) pins one retained snapshot. [Pruning](internal/storage/history.go) drops the snapshot references but leaves its commit record. [Collection](internal/storage/gc_linux.go) separately checks live references, leases, pending writes and backup pins before removing bytes.
