# CI

[CI](../.github/workflows/ci.yml) runs for every pull request and every push to `main`. It has three jobs.

| Job | What it checks |
| --- | --- |
| Build and test (Linux, macOS on Apple silicon and on Intel) | `make` builds, `--version` runs, `make test` passes |
| Lint and the race detector (Linux) | `make check` finds nothing (gofmt, go vet, functions over 110 lines, lines over 120 characters), `make race` passes |
| Fuzz the parsers (Linux) | `make fuzz` runs each Fuzz function in `cmd/barec` for two minutes; inputs that crashed are kept as an artifact |

The tests are Go (`cmd/barec/*_test.go`, their API in `cmd/barec/t_test.go`). They run the built binary against a fake
Chat Completions server (`cmd/barec/fake_chat_test.go`), or call barec's own functions; none needs a model or network
access beyond localhost. What the model is sent is compared byte for byte with recordings in `tests/golden/`.

[Release](../.github/workflows/release.yml) builds the static binaries ([releasing.md](releasing.md)). It runs the whole
suite against each, then tries it on Debian, Fedora, openSUSE and Alpine.

## Running the same checks locally

```bash
make && make test
make race
make check
make fuzz                 # FUZZ_SECONDS=120 as in CI, 60 when not set
```

`make test` runs `go test` on `cmd/barec`. The tests build the binary themselves, and each test runs in a process of
its own with its own folder, several at a time (`go test -parallel N` to choose how many). `make test T=Name` runs the
tests whose name matches Name. `make race` builds the tests and the binary they run with Go's race detector; a report
from either fails the test that triggered it, whatever the exit status.
`BAREC_TEST_KEEP=1` keeps the tests' folders for a look afterwards.

To test a binary built elsewhere, point the tests at it:

```bash
BAREC_BIN=/path/to/barec go test ./cmd/barec
```

## When a test fails

- A failure that names a file under `tests/golden/` means what the model is sent, or what is written to disk, no
  longer matches what barec recorded. That is a change to what the model sees: see the rules in
  [AGENTS.md](../AGENTS.md).
- Interactive-session tests drive the binary in a pseudo-terminal; their failure message shows the screen text the test
  was waiting on.
- `go test -v -run Name ./cmd/barec` shows what a test itself printed.
