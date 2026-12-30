# barec. `make` builds build/barec, `make install` copies it to $(DESTDIR)$(PREFIX)/bin. `make test` runs the tests in
# cmd/barec, which build the binary themselves and run it against a fake model server; `make test T=Name` runs those
# whose name matches Name. `make race` does the same with the race detector in both the tests and the binary they run.
GO ?= go
PREFIX ?= /usr/local
BUILD ?= build
PKG = ./cmd/barec

all: $(BUILD)/barec

# Without cgo the binary is static: it runs on any Linux of its architecture, whatever its C library. go build decides
# itself what is out of date, so this always runs.
$(BUILD)/barec: FORCE
	CGO_ENABLED=0 $(GO) build -trimpath -o $@ $(PKG)

# -count=1: a test's result depends on the binary and the programs it runs, which the test cache does not see.
test:
	$(GO) test -count=1 $(if $(T),-run '$(T)') $(PKG)

# The race detector needs cgo. It watches the tests' own process (the tests that call barec's functions) and the
# binary they run, which is built with it too: a report on its stderr fails the test that ran it.
race:
	CGO_ENABLED=1 $(GO) test -race -count=1 $(if $(T),-run '$(T)') $(PKG)

# What the compiler does not check (AGENTS.md): gofmt's formatting, go vet's findings, no function over FUNC_LINES
# lines, no line over 120 characters.
CHECKED = $(wildcard *.go cmd/barec/*.go)
# A function's body, from the line starting with "func" and ending in "{" to the "}" in column 0. AGENTS.md asks for
# much less in new code; this stops growth past the longest there is.
FUNC_LINES = 110
check:
	@bad=$$(gofmt -l $(CHECKED)); \
	if [ -n "$$bad" ]; then echo "$$bad"; echo "make check: not formatted by gofmt"; exit 1; fi
	$(GO) vet ./...
	@big=$$(awk -v max=$(FUNC_LINES) 'FNR == 1 {f = 0} !f && /^func .*\{$$/ {f = FNR; next} \
	    f && /^\}/ {if (FNR - f - 1 > max) print FILENAME ":" f ": " FNR - f - 1 " lines"; f = 0}' $(CHECKED)); \
	if [ -n "$$big" ]; then echo "$$big"; echo "make check: functions over $(FUNC_LINES) lines (AGENTS.md)"; exit 1; fi
	@long=$$(awk 'length > 120 {print FILENAME ":" FNR}' $(CHECKED) Makefile install.sh); \
	if [ -n "$$long" ]; then echo "$$long"; echo "make check: lines over 120 characters"; exit 1; fi

# Go's own fuzzing: each Fuzz function in cmd/barec for FUZZ_SECONDS, starting from fuzz/corpus/<target>. An input
# that crashes is written to cmd/barec/testdata/fuzz/<Function>/: fix the bug and commit the input with the fix, and
# every `make test` replays it.
FUZZ_SECONDS ?= 60
fuzz:
	@for t in $$($(GO) test -list '^Fuzz' $(PKG) | grep '^Fuzz'); do \
	    echo "$$t"; \
	    $(GO) test -run '^$$' -fuzz "^$$t\$$" -fuzztime $(FUZZ_SECONDS)s $(PKG) || exit 1; \
	done

# Copied beside the old binary, then renamed over it: cp onto a barec that is running fails (ETXTBSY), and a rename
# is atomic, so a barec started meanwhile gets the old binary or the new one, never half of one.
install: $(BUILD)/barec
	mkdir -p $(DESTDIR)$(PREFIX)/bin
	cp $(BUILD)/barec $(DESTDIR)$(PREFIX)/bin/.barec.new
	chmod 755 $(DESTDIR)$(PREFIX)/bin/.barec.new
	mv -f $(DESTDIR)$(PREFIX)/bin/.barec.new $(DESTDIR)$(PREFIX)/bin/barec

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/barec

clean:
	rm -rf $(BUILD)

FORCE:

.PHONY: all test race check fuzz install uninstall clean FORCE
