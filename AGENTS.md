# Rules for coding agents in this repository

barec itself loads this file into the first message of a session started here. Other agents that read `AGENTS.md`
do the same.

## Commands

```bash
make                                         # build/barec, a static binary (no cgo)
make test T=<Name>                           # the tests whose name matches <Name> (run this while iterating)
make test                                    # every test
make race                                    # every test with the race detector, in the tests and the binary they run
make check                                   # gofmt, go vet, and what neither checks: function and line length
make fuzz                                    # each Fuzz function in cmd/barec for FUZZ_SECONDS
```

The tests are Go, like the program: `cmd/barec/*_test.go`, in the program's own package. `t_test.go` is their API:
`run` gives each test a process of its own with its own folder and `$BAREC_HOME`, in parallel, and
`fake_chat_test.go` is the fake model server. A test calls barec's functions directly, runs the binary with
`t.barec(...)`, or drives it on a pseudo-terminal with `t.term(...)`. The binary has no test hooks: `t.agentRun` runs
a turn in-process where a test needs it.

## Layout

- `prompt.md`: the system prompt, compiled into the binary byte for byte (`embed.go`).
- `cmd/barec/agent.go`: the agent loop; `bash.go`: the one tool and its description (`toolSpecs`); `chat.go`: the
  OpenAI-compatible Chat Completions requests, the only model service; `http.go`, `sse.go`: transport.
- `cmd/barec/session.go`: sessions on disk (the lock, `state.json`, create and fork), trust, skills and the first
  message's context (`contextBlock`); `config.go`: settings (the `settings` table: a new setting is one row),
  defaults and the config and state folders.
- `cmd/barec/repl.go`, `render.go`: the interactive session, a line-editing prompt that scrolls; `cli.go`: the
  commands; `main.go`: the command line.
- `cmd/barec/json.go`: JSON values that keep the order of their keys, and the one way they are written; `util.go`,
  `text.go`: files, processes and wording shared by several parts.
- `skills/`: the built-in skills, compiled into the binary byte for byte like `prompt.md` (`builtinSkills` in
  `session.go`).
- `cmd/barec/markdown.go` draws goldmark's parse of a reply for the terminal. `tests/golden/` holds what the model
  must keep seeing, recorded from barec itself. `fuzz/corpus/` holds the seeds of the fuzz targets in
  `cmd/barec/fuzz_test.go`, one per parser of outside input, which `make test` replays.
- `docs/philosophy.md` says what barec is and what it leaves out; `docs/barec-plan.md` is the plan being carried out.

## Safe Go

The compiler, `go vet` and the race detector check much; `make check` adds what a tool can, and the rest is checked
in review.

- Check every error. One that cannot be acted on is handled by saying so to the person, never dropped: `_ =` on an
  error needs a comment that says why nothing can go wrong or nothing can be done.
- Outside input (the network, files, the model, the terminal) never panics the program: index, slice and convert
  only what was checked, and bound what is read (`maxAnswerBytes`). A new parser of outside input gets a Fuzz
  function in `cmd/barec/fuzz_test.go` and a seed in `fuzz/corpus/`; an input the fuzzer crashed on is committed
  with its fix.
- A goroutine has one owner that starts it and one way it ends, named in a comment where it is not obvious. What two
  goroutines both touch is behind a mutex, an atomic or a channel: `make race` must stay clean.
- What is opened is closed on every path (`defer` right after the open); a child process is always waited for, and
  its whole group is killed when its time is up.
- Fix what `go vet` reports by fixing the code; never silence it.
- A bug fix comes with a test that fails without the fix. Before committing run `make`, `make test` and `make check`,
  and `make race` for any change to goroutines, signals, processes or shared state.
- A function does one thing a reader can name, in under 50 lines where it can. `make check` fails a function over
  110: split where the meaning splits, never just to get under it. Call or extend code that already does a job; do
  not copy it.
- Keep a change to one purpose: no helper, setting, flag or abstraction the change itself does not use, and no
  reformatting of code it does not touch.

## Rules

- What the model sees (`prompt.md`, the tool description in `toolSpecs`, the status line in `statusLine`,
  harness notes, the first message's context block in `contextBlock`) is not changed as part of another task. Ask
  first. The tests in `tests/golden/` guard it.
- A new feature has to pass "The bar for a new feature" in `docs/philosophy.md` before it is written.
- Both front ends run a message the same way: an `Agent`'s `open`, `submit` (one `Outcome`: what the terminal shows,
  the JSON `result`, the saved status and the exit status) and `close`. Output goes through its `observe` only;
  nothing writes a history to disk. A save that fails stops the turn: never send, run or retry anything on top of
  state that was not kept ([docs/sessions.md](docs/sessions.md)).
- barec stays as minimal as possible, at its core: at every new generation of models, what the model sees and what the
  harness does is tried without each part, and what is no longer needed goes, measured before and after
  ([docs/philosophy.md](docs/philosophy.md#strip-the-harness-at-every-model-leap)). Such a removal is its own change.
- Do not add a feature that decides something for the model: no plan mode, todo tool, sub-agent tool, automatic
  compaction or approval prompt.
- A change in behaviour comes with a test. Never call a real model API from a test.
- Dependencies are Go's standard library and four modules: goldmark (Markdown in the interactive session),
  ergochat/readline (the prompt's line editor), golang.org/x/sys (the terminal and file locks) and, for the tests
  only, creack/pty. Do not add another. Code must build without cgo on Linux, macOS and the BSDs: what is not
  POSIX goes in a file with a build constraint.
- The version lives in one place: `barecVersion` in `cmd/barec/version.go`.
- Do not edit `CHANGELOG.md` in ordinary pull requests; maintainers update it at release time to avoid merge conflicts.
- Lines are at most 120 characters. Comments say why, not what.
- Never write credentials or tokens to a log, transcript or test fixture.
- Do not commit temporary debugging or reproduction artifacts (such as local `reproductions/` scripts or screenshots).
- After implementing a feature and verifying that its tests pass, commit your changes for that feature.
- Commit only your own changes; leave unrelated or pre-existing changes untouched unless explicitly asked to
  include them.
- Do not push or tag unless asked.
