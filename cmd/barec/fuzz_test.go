// The fuzz targets: barec's parsers of bytes it does not control. The SSE stream and error bodies come from a server,
// transcripts from files anyone can edit, Markdown from the model. `go test -fuzz '^FuzzSse$'` runs one under Go's
// fuzzer; a plain `go test` replays fuzz/corpus/ (and testdata/fuzz/, where a crash the fuzzer found is saved)
// through the same functions, so a crash that was found and fixed stays fixed.
package main

import (
	"os"
	"path/filepath"
	"testing"
)

// fuzzSeeds adds every input in fuzz/corpus/<name>. An emptied or misnamed corpus folder fails instead of passing
// on nothing.
func fuzzSeeds(f *testing.F, name string) {
	f.Helper()
	dir := filepath.Join("..", "..", "fuzz", "corpus", name)
	files, err := listDir(dir)
	if err != nil || len(files) == 0 {
		f.Fatalf("no inputs in %s", dir)
	}
	for _, file := range files {
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
	}
}

// fuzzCut is where an input is split: the first byte picks the place in the rest, so an event or a line arriving in
// two reads is covered.
func fuzzCut(data []byte) (first, second []byte) {
	rest := data[1:]
	cut := 0
	if len(rest) > 0 {
		cut = int(data[0]) % (len(rest) + 1)
	}
	return rest[:cut], rest[cut:]
}

func FuzzSse(f *testing.F) {
	fuzzSeeds(f, "sse")
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		first, second := fuzzCut(data)
		seen := 0
		p := sseParser{cb: func(event, data string) { seen += len(event) + len(data) }}
		p.feed(first)
		p.feed(second)
		p.finish()
	})
}

// The same split, through the chat chunks inside the events to the message they add up to.
func FuzzChatStream(f *testing.F) {
	fuzzSeeds(f, "chat_stream")
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		first, second := fuzzCut(data)
		st := newChatStream(&Agent{}) // no observer: nothing is shown
		st.feed(first)
		st.feed(second)
		st.end()
		st.reply()
	})
}

// The looks: with color the styles are tracked, without them the structure alone is drawn, and a reply's own color
// and mark are drawn over the plain styles.
func FuzzMarkdown(f *testing.F) {
	fuzzSeeds(f, "markdown")
	looks := []MdLook{{color: true, accent: "36", rail: "2", width: 80},
		{color: false, accent: "", rail: "", width: 0},
		{color: true, accent: "36", rail: "2", base: "34", mark: "\xe2\x9d\xaf ", width: 80}}
	f.Fuzz(func(t *testing.T, data []byte) {
		for i := range looks {
			markdownRender(string(data), &looks[i])
		}
	})
}

// A transcript as a resumed session reads it, then the repairs run on what it held; an error body as a failed
// request reports it.
func FuzzJson(f *testing.F) {
	fuzzSeeds(f, "json")
	f.Fuzz(func(t *testing.T, data []byte) {
		if items, why := transcriptParse(data); why == "" {
			chatOpenCalls(items)
			items, _ = chatPairCalls(items, "interrupted")
			chatStripImages(items)
			chatStripReasoning(items)
		}
		raw := string(data)
		jsonError(raw)
		errorDetail(raw)
		errorCode(raw)
	})
}

// A terminal reply is length-delimited, so NUL and fragmented prefixes are ordinary fuzz input.
func FuzzOsc11(f *testing.F) {
	fuzzSeeds(f, "osc11")
	f.Fuzz(func(t *testing.T, data []byte) {
		cut := 0
		if len(data) > 0 {
			cut = int(data[0]) % len(data)
		}
		for _, part := range [][]byte{data[:cut], data} {
			theme, used := osc11Theme(part)
			// the caller drops what a reply used: more than there is would be a slice past the end
			if used < 0 || used > len(part) || (used > 0 && theme != osc11Dark && theme != osc11Light) {
				t.Fatalf("osc11Theme(%q) = %d, used %d of %d", part, theme, used, len(part))
			}
		}
	})
}

// The display schema is another parser of a file outside the program's control.
func FuzzDisplayConfig(f *testing.F) {
	fuzzSeeds(f, "display_config")
	f.Fuzz(func(t *testing.T, data []byte) {
		if object, err := jsonStrict(string(data)); err == nil {
			var config DisplayConfig
			displayConfigApply(&config, object)
		}
	})
}

// A command's output on its way to the terminal: no control byte but the newline may be left.
func FuzzStripControls(f *testing.F) {
	fuzzSeeds(f, "strip_controls")
	f.Fuzz(func(t *testing.T, data []byte) {
		clean := stripControls(string(data))
		for i := 0; i < len(clean); i++ {
			if (clean[i] < 0x20 && clean[i] != '\n') || clean[i] == 0x7f {
				t.Fatalf("stripControls(%q) left byte %#x in %q", data, clean[i], clean)
			}
		}
	})
}

// The arguments of a bash call, which the model writes: a timeout that is let through is one that can be waited for.
func FuzzBashTimeout(f *testing.F) {
	fuzzSeeds(f, "bash_timeout")
	f.Fuzz(func(t *testing.T, data []byte) {
		args, _ := jsonStrict(string(data))
		seconds, refused := bashTimeout(nil, args)
		if refused == "" && (seconds < 1 || seconds > 86400) {
			t.Fatalf("bashTimeout(%q) let %d seconds through", data, seconds)
		}
	})
}

// A timeout the model wrote as text is read as C's strtod read it: the same commands run, and the same are refused
// in the same words.
func TestFuzzBashTimeoutReadsTextAsStrtod(t *testing.T) {
	const notNumber = "bash: timeout_s must be a number of seconds; nothing was run"
	cases := []struct {
		text    string
		seconds int64
		why     string
	}{
		{" 1.5e1 ", 15, ""},
		{"0x1p3", 8, ""},
		{"0x10", 16, ""}, // a hexadecimal number needs no exponent
		{"-0X1E", 0, "bash: timeout_s must be between 1 and 86400 seconds, got -30; the command was not run"},
		{"-0.5", 0, "bash: timeout_s must be between 1 and 86400 seconds, got 0; the command was not run"},
		{"1e-999", 0, "bash: timeout_s must be between 1 and 86400 seconds, got 0; the command was not run"},
		{"0x1_0p0", 0, notNumber},
		{"0x", 0, notNumber},
		{"1e999", 0, notNumber},
		{"inf", 0, notNumber},
		{"nan", 0, notNumber},
		{"30s", 0, notNumber},
		{"", 0, notNumber},
	}
	for _, c := range cases {
		seconds, why := bashTimeout(nil, newObj().set("timeout_s", c.text))
		if seconds != c.seconds || why != c.why {
			t.Errorf("timeout_s %q: got %d, %q; want %d, %q", c.text, seconds, why, c.seconds, c.why)
		}
	}
}
