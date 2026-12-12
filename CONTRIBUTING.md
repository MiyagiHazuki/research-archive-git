# Contributing to Research Archive Git

Start with `make demo` to see a complete local transfer. A good change describes a user-visible problem, the invariant it protects and how to reproduce the result.

## Set up

Use Linux or WSL2 with Go 1.23+, GCC, CGO and GNU Make. The demo also needs Python 3 and OpenSSL. Run commands at the repository root. Keep test data on a Linux filesystem such as ext4. Both modules must be present: [nas_client/go.mod](nas_client/go.mod) resolves the shared packages from `../nas_server`.

```sh
make deps    # fetch the dependencies once
make check   # gofmt, go vet and local tests for both modules
make race    # run tests with Go's race detector
make security # verify modules and check the Go vulnerability database
```

The `go` directive remains 1.23.0. Keep toolchain selection on `auto` to download the suggested patched compiler when needed. `make security` runs a pinned `govulncheck` against the Go advisory database. To use an installed scanner, run `make security GOVULNCHECK=govulncheck`.

After dependencies and the compiler are cached, the check and test targets disable module downloads. The integration tests build their own binaries, use a temporary database, data volume, credentials and loopback listener, and remove them on exit. Never point a test at a live NAS or use real research data.

## Choose the right boundary

- [Client packages](nas_client/INTENT.md): keep command rendering separate from transport and transfer recovery.
- [Server packages](nas_server/INTENT.md): authorization, reservations and commits belong to the daemon. Preserve the transaction boundary and existing recovery rules.
- [Remote](nas_server/api/remote.yaml) and [admin](nas_server/api/admin.yaml) contracts are distinct. For protocol changes update the schema, both sides of the exchange and a local compatibility test. Check the [object format](nas_server/api/object-format-v1.md) before changing a hash or byte layout.

For a small change, run the affected package first:

```sh
go -C nas_client test -mod=readonly ./internal/transfer
go -C nas_server test -mod=readonly ./internal/httpapi
```

For changes to buffering, admission or SQLite, also run `make memory`. It sends 16 large manifests to a disposable local daemon, reads its peak RSS from `/proc`, and checks that one snapshot can be committed. It uses several hundred MiB of temporary disk space. Report the workload, platform and measured peak together.

For push or query changes, `make upload-bench` measures a synthetic 3,770-file upload (1,245,841,740 bytes) including local scanning and finalization. It uses a temporary loopback server, checks the resulting HEAD and quota, and reports phase timings and daemon peak RSS. Allow 4 GiB free under `/tmp`. Compare builds on the same filesystem; disk sync latency and network throughput vary by host.

## Before opening a pull request

1. Add a regression case for changed behavior, format Go code with `gofmt`, and run `make check`.
2. Review `git status --short` and `git diff --cached --check`. The [ignore policy](.gitignore) allows selected paths only; use `git check-ignore -v path` to diagnose missing files. Add narrow exceptions for new source directories.
3. Describe how to reproduce the change, list the local checks run, and flag changes to stored data or compatibility. Use synthetic examples and remove credentials from output.

Report sensitive findings through the [private reporting process](SECURITY.md).
