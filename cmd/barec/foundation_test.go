// The build, JSON layout, hashes, server-sent events, HTTP and the settings file.
package main

import (
	"os"
	"strconv"
	"strings"
	"testing"

	barec "github.com/alexradunet/barec-ai-harness"
)

// Python's json.dumps of foundationSample with each layout: what other programs reading barec's files expect.
const foundationSample = `{"a": [1, 2.5, -3, true, null, {}], "text": "h\u00e9llo \"q\" \\ \n\t \u8bf4\u660e ` +
	`\ud83d\ude42 \u0001", "nested": {"k": [], "z": {"y": 1e-07}}, "big": 12345678901234, "empty": ""}`

const foundationSampleText = "\"h\xc3\xa9llo \\\"q\\\" \\\\ \\n\\t \xe8\xaf\xb4\xe6\x98\x8e \xf0\x9f\x99\x82 \\u0001\""

const foundationFFFD = "\xef\xbf\xbd"

func TestFoundationVersionAndUsage(t *testing.T) {
	run(t, func(t *T) {
		r := t.barec("--version")
		t.exitIs(r, 0)
		t.eq(r.out, "barec "+barecVersion+"\n")
	})
}

func TestFoundationHelpAndBadArgumentsListTheSubcommandsFromOneTable(t *testing.T) {
	run(t, func(t *T) {
		help := t.barec("--help")
		t.exitIs(help, 0)
		t.contains(help.out, "  barec models")
		t.contains(help.out, "  barec sessions")
		t.contains(help.out, "  barec skills")
		t.contains(help.out, "  barec fold")
		bad := t.barec("sessions", "--bogus")
		t.exitIs(bad, 64)
		t.contains(bad.err, "usage: barec sessions [list|rm] [ID] [--all] [--limit N] [-y]")
		models := t.barec("models", "x")
		t.exitIs(models, 64)
		t.contains(models.err, "usage: barec models\n")
	})
}

func TestFoundationPromptIsEmbeddedByteForByte(t *testing.T) {
	run(t, func(t *T) {
		text, ok := t.readOk(t.rootPath("prompt.md"))
		t.require(ok, "prompt.md is read")
		t.expect(text == barec.PromptMD, "the embedded prompt is prompt.md")
	})
}

func TestFoundationJsonIsLaidOutLikeJsonDumps(t *testing.T) {
	run(t, func(t *T) {
		layouts := []struct {
			flags int
			want  string
		}{
			{0, `{"a": [1, 2.5, -3, true, null, {}], "text": ` + foundationSampleText + `, "nested": {"k": [], "z": ` +
				`{"y": 1e-07}}, "big": 12345678901234, "empty": ""}`},
			{jfIndent, "{\n \"a\": [\n  1,\n  2.5,\n  -3,\n  true,\n  null,\n  {}\n ],\n \"text\": " +
				foundationSampleText + ",\n \"nested\": {\n  \"k\": [],\n  \"z\": {\n   \"y\": 1e-07\n  }\n },\n " +
				"\"big\": 12345678901234,\n \"empty\": \"\"\n}"},
			{jfTight, `{"a":[1,2.5,-3,true,null,{}],"text":` + foundationSampleText +
				`,"nested":{"k":[],"z":{"y":1e-07}},"big":12345678901234,"empty":""}`},
			{jfASCII, foundationSample},
		}
		sample := jsonLoose(foundationSample)
		t.require(sample != nil, "the sample is JSON")
		for _, layout := range layouts {
			out := jsonDump(sample, layout.flags)
			t.eq(out, layout.want)
			back := jsonLoose(out)
			t.expect(back != nil && jsonSame(back, sample), "what was written reads back the same")
		}
	})
}

func TestFoundationSha256(t *testing.T) {
	run(t, func(t *T) {
		cases := []struct {
			fill string
			n    int
			hex  string
		}{
			{"", 0, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
			// one block, padding fits
			{"x", 55, "d5e285683cd4efc02d021a5c62014694958901005d6f71e89e0989fac77e4072"},
			// padding spills over
			{"y", 56, "4877e564e5e36e367c7c8d59670774becd3350610b6df4c399c9fa9b66da5813"},
			{"z", 64, "72996563049cc84daa2c3f31fd5c3d10770e69d6ebbb8da5b6d76db303dbae43"},
		}
		for _, c := range cases {
			t.eq(sha256Hex([]byte(strings.Repeat(c.fill, c.n))), c.hex)
		}
		t.eq(sha256Hex([]byte("abc")), "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad")
		many := strings.Repeat("说明", 1000)
		t.eq(sha256Hex([]byte(many)), "81e6e782913f25dbe8c10bc37a9439b517f30e4a312963e2712de719d61a1a34")
	})
}

func TestFoundationSsePairsWhateverTheChunking(t *testing.T) {
	run(t, func(t *T) {
		const stream = "event: a\ndata: one\n\n: comment\ndata: two\ndata: lines\r\n\r\ndata:nospace\n\n" +
			"event: last\ndata: {\"x\": 1}"
		for _, step := range []int{len(stream), 1, 3, 7} {
			events := []any{}
			p := sseParser{cb: func(event, data string) {
				row := []any{Null, data}
				if event != "" {
					row[0] = event
				}
				events = append(events, row)
			}}
			for at := 0; at < len(stream); at += step {
				p.feed([]byte(stream[at:min(at+step, len(stream))]))
			}
			p.finish()
			t.jsonEq(events, `[['a', 'one'], [null, 'two\nlines'], [null, 'nospace'], ['last', '{\"x\": 1}']]`)
		}
	})
}

func TestFoundationTruncateMiddleCountsCharacters(t *testing.T) {
	run(t, func(t *T) {
		golden := jsonLoadFile(t.rootPath("tests/golden/text.json"))
		t.require(golden != nil, "the recording is read")
		want := jobj(golden, "truncate_middle")
		text := strings.Repeat("说明 abc 🙂 ", 5)
		for _, limit := range []string{"0", "10", "11", "40"} {
			n, _ := strconv.Atoi(limit)
			t.eq(truncateMiddle(text, n, ""), jstr(want, limit))
		}
	})
}

func TestFoundationInvalidUtf8BecomesReplacementCharacters(t *testing.T) {
	run(t, func(t *T) {
		clean := utf8Clean([]byte("ok \xff\xfe \xe8\xaf\xb4 \xc3"))
		t.eq(clean, "ok \xef\xbf\xbd\xef\xbf\xbd \xe8\xaf\xb4 \xef\xbf\xbd")
	})
}

func TestFoundationHttpGetJsonAndBearer(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake()
		data, _ := httpGetJSON(srv.base+"/models", "", 5)
		t.jsonEq(data, "{'object': 'list', 'data': [{'id': 'test-model'}]}")
		none, err := httpGetJSON(srv.url+"/nope", "", 5)
		t.expect(none == nil, "a 404 has no JSON")
		t.require(err != nil, "a 404 is an error")
		t.contains(err.Error(), "HTTP 404: not found")
	})
}

func TestFoundationHttpRefusedIsAnErrorNotACrash(t *testing.T) {
	run(t, func(t *T) {
		none, err := httpGetJSON(t.closedBase()+"/models", "", 5)
		t.expect(none == nil, "a refused connection has no JSON")
		t.require(err != nil, "a refused connection is an error")
		t.contains(err.Error(), "could not reach")
	})
}

func TestFoundationSettingsFile(t *testing.T) {
	run(t, func(t *T) {
		path := pathJoin(t.home, "config.json")
		settings, _ := readSettings()
		t.jsonEq(settings, "{}")
		t.require(saveSetting("model", "qwen3") == nil, "the setting is saved")
		settings, _ = readSettings()
		t.jsonEq(settings, "{'model': 'qwen3'}")
		t.eq(t.read(path), "{\n \"model\": \"qwen3\"\n}\n")
		st, err := os.Stat(t.home)
		t.require(err == nil, "the home folder is there")
		t.intEq(int(st.Mode().Perm()), 0o700)
		t.write(path, "{broken")
		settings, err = readSettings()
		t.expect(settings == nil, "broken settings are not read")
		t.require(err != nil, "broken settings are an error")
		t.contains(err.Error(), "is not valid JSON")
		t.expect(saveSetting("model", "x") != nil, "nothing is saved over broken settings")
		t.eq(t.read(path), "{broken") // never written over
		t.write(path, "[1]")
		settings, err = readSettings()
		t.expect(settings == nil, "a list is not settings")
		t.require(err != nil, "a list is an error")
		t.contains(err.Error(), "must hold a JSON object")
	})
}

func TestFoundationDisplayConfigValidationAndLayering(t *testing.T) {
	run(t, func(t *T) {
		var config DisplayConfig
		reply, user, tool := roleIndex("reply"), roleIndex("user"), roleIndex("tool")
		object := J("{'theme': 'dark', 'colors': {'reply': '35', 'user': '1;95', " +
			"'add': '38;2;1;2;3', 'del': '38;5;200'}}")
		t.require(displayConfigApply(&config, object) == nil, "a valid object is applied")
		t.intEq(config.theme, displayThemeDark)
		t.eq(config.colors[reply], "35")
		t.eq(config.colors[user], "1;95")
		t.eq(config.colors[roleIndex("add")], "38;2;1;2;3")
		t.eq(config.colors[roleIndex("del")], "38;5;200")
		bad := []string{
			"{'theme': 'blue'}", "{'colors': []}", "{'colors': {'reply': 34}}",
			"{'colors': {'reply': ''}}", "{'colors': {'reply': '34;'}}",
			"{'colors': {'reply': '34;;31'}}", "{'colors': {'reply': '256'}}",
			"{'colors': {'reply': '1;2;3;4;5;6;7;8;9'}}",
			`{'colors': {'reply': '34\u001b[31m'}}`, "{'colors': {'unknown': '34'}}",
			"{'unknown': true}",
		}
		for _, text := range bad {
			err := displayConfigApply(&config, J(text))
			t.expect(err != nil && err.Error() != "", "rejected with a reason: "+text)
			t.eq(config.colors[reply], "35") // a rejected object changes nothing
		}
		object = J("{'theme': 'light', 'colors': {'reply': null, 'tool': '38;5;201'}}")
		t.require(displayConfigApply(&config, object) == nil, "a second layer is applied")
		t.intEq(config.theme, displayThemeLight)
		t.expect(config.colors[reply] == "", "null clears the color")
		t.eq(config.colors[user], "1;95") // omitted roles retain the earlier layer
		t.eq(config.colors[tool], "38;5;201")
	})
}

func TestFoundationDisplayDefaultsAreLayeredBelowUserJson(t *testing.T) {
	run(t, func(t *T) {
		reply, tool := roleIndex("reply"), roleIndex("tool")
		path := t.path("display-defaults.json")
		t.write(path, `{"theme":"dark","colors":{"reply":"31","tool":"32"}}`)
		t.require(os.Setenv("BAREC_DISPLAY_DEFAULTS", path) == nil, "the environment is set")
		user := asObj(J("{'display': {'theme': 'light', 'colors': {'reply': '35'}}}"))
		config, err := displayConfigLoad(user)
		t.require(err == nil, "the layers load")
		t.intEq(config.theme, displayThemeLight)
		t.eq(config.colors[reply], "35")
		t.eq(config.colors[tool], "32")
		user = asObj(J("{'display': {'colors': {'tool': null}}}"))
		config, err = displayConfigLoad(user)
		t.require(err == nil, "the layers load")
		t.intEq(config.theme, displayThemeDark)
		t.eq(config.colors[reply], "31")
		t.expect(config.colors[tool] == "", "the tool color is cleared") // null clears the inherited override
		t.require(os.Setenv("BAREC_DISPLAY_DEFAULTS", "relative") == nil, "the environment is set")
		_, err = displayConfigLoad(nil)
		t.require(err != nil, "a relative path is refused")
		t.contains(err.Error(), "absolute path")
		os.Unsetenv("BAREC_DISPLAY_DEFAULTS")
	})
}

// An empty path is not a folder to create, and the walk over its slashes must not start past its end.
func TestFoundationMkdirPOnAnEmptyPathReadsNothingPastIt(t *testing.T) {
	run(t, func(t *T) {
		t.expect(mkdirP("", 0o700) != nil, "an empty path is refused")
		t.expect(mkdirP("a/b", 0o700) == nil, "a/b is made")
		t.expect(isDir("a/b"), "a/b is a folder")
	})
}

// More hex than its random bytes can fill is cut to what they fill, never read from past them.
func TestFoundationRandomHexStopsAtWhatItsBytesFill(t *testing.T) {
	run(t, func(t *T) {
		t.intEq(len(randomHex(300)), 128)
		short := randomHex(6)
		t.intEq(len(short), 6)
		t.expect(strings.Trim(short, "0123456789abcdef") == "", "only hex digits: "+short)
		t.expect(randomHex(32) != randomHex(32), "two calls differ")
	})
}

// ---- ported from hax: bytes that are not UTF-8, folders, and what servers answer errors with ----

func TestFoundationOnlyWellFormedUtf8IsKept(t *testing.T) {
	run(t, func(t *T) {
		fffd := foundationFFFD
		cases := []struct{ in, want string }{
			{"\x80", fffd},                                  // a continuation with nothing before it
			{"\xc0\xaf", fffd + fffd},                       // overlong: '/' in two bytes
			{"\xe0\x80\xaf", fffd + fffd + fffd},            // and in three
			{"\xed\xa0\x80", fffd + fffd + fffd},            // a surrogate
			{"\xf4\x90\x80\x80", fffd + fffd + fffd + fffd}, // past U+10FFFF
			{"\xf0\x9f\x99", fffd + fffd + fffd},            // cut off at the end
			{"\xe2\x82" + "A", fffd + fffd + "A"},           // cut off by another character
			{"a\x00b", "a" + fffd + "b"},
			{"\xc3\xa9\xe2\x82\xac\xf0\x9f\x99\x82", "\xc3\xa9\xe2\x82\xac\xf0\x9f\x99\x82"},
		}
		for _, c := range cases {
			t.eq(utf8Clean([]byte(c.in)), c.want)
		}
	})
}

func TestFoundationMkdirPMakesWhatIsMissingAndReportsAFileInTheWay(t *testing.T) {
	run(t, func(t *T) {
		deep, file, under, link := t.path("a/b/c/"), t.path("file"), t.path("file/x/y"), t.path("link")
		through, made := t.path("link/new"), t.path("a/new")
		t.expect(mkdirP(deep, 0o755) == nil && isDir(deep), "the deep folder is made")
		t.expect(mkdirP(deep, 0o755) == nil, "and making it again is fine")
		t.write(file, "x")
		t.expect(mkdirP(under, 0o755) != nil, "a file in the way is reported")
		t.require(os.Symlink(t.path("a"), link) == nil, "the link is made")
		t.expect(mkdirP(through, 0o755) == nil && isDir(made), "a folder is made through a link")
	})
}

func TestFoundationAnErrorBodyIsReadWhateverItsShape(t *testing.T) {
	run(t, func(t *T) {
		cases := [][2]string{
			{`{"error": {"message": "m", "code": 5}}`, "m"},
			{`{"error": "plain"}`, "plain"},
			{`{"message": "top"}`, "top"},
			{`{"detail": "fastapi"}`, "fastapi"},
			{`[{"error": {"message": "listed"}}]`, "listed"},
			{"<html><head><title>502 Bad Gateway</title></head><body><h1>x</h1></body></html>", "502 Bad Gateway"},
			{"<html><body><h1>Oops</h1></body></html>", "Oops"},
			{"", "no details"},
			{"<br>", "no details"},
		}
		for _, c := range cases {
			t.eq(errorDetail(c[0]), c[1])
		}
	})
}
