// The model service and the bash tool at their edges: ids, retries, limits, and what a broken server sends.
package main

import (
	"fmt"
	"io"
	"net"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func transportOne(t *T, srv *fakeChat, args ...string) result {
	t.Helper()
	return t.barec(append([]string{"--api-base", srv.base, "-p"}, args...)...)
}

func transportToolResult(t *T, body any, i int) string {
	t.Helper()
	results := toolResults(body)
	if i >= len(results) {
		t.Fatalf("no tool result %d in:\n%s", i, dump(body))
	}
	return results[i].(string)
}

func transportLast(list []any) any {
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

// transportListen is a listener on a free port of 127.0.0.1 and the api_base that reaches it.
func transportListen(t *T) (net.Listener, string) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	return listener, fmt.Sprintf("http://127.0.0.1:%d/v1", listener.Addr().(*net.TCPAddr).Port)
}

func TestTransportToolCallsWithoutAnIdGetIdsUniqueAcrossTheTranscript(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'tool_calls': [['bash', {'command': 'echo a'}, {'id': null}], ['bash', {'command': "+
			"'echo b'}, {'id': null}]]}",
			"{'tool_calls': [['bash', {'command': 'echo c'}, {'id': null}]]}", "{'content': 'ok'}")
		t.exitIs(transportOne(t, srv, "do it"), 0)
		ids, answered := []any{}, []any{}
		for _, m := range t.transcript(t.lastSession()) {
			if jstr(m, "role") == "assistant" {
				for _, c := range jeach(jobj(m, "tool_calls")) {
					ids = append(ids, jstr(c, "id"))
				}
			}
			if jstr(m, "role") == "tool" {
				answered = append(answered, jstr(m, "tool_call_id"))
			}
		}
		t.require(len(ids) == 3, "three calls")
		for i := range ids {
			t.expect(strings.HasPrefix(ids[i].(string), "call_"), "the id starts with call_")
			for j := 0; j < i; j++ {
				t.expect(ids[i] != ids[j], "the ids differ")
			}
		}
		t.expect(jsonSame(ids, answered), "every call is answered by its id")
		t.expect(strings.HasPrefix(transportToolResult(t, srv.request(2), 2), "c\n"), "the third result is c")
	})
}

// ---- retries --------------------------------------------------------------------------------------------------------

func TestTransportAStreamThatBreaksOffAfterItStartedIsRetried(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'cut': [{'choices': [{'index': 0, 'delta': {'content': 'Half'}}]}]}", "{'content': 'whole'}")
		r := transportOne(t, srv, "do it", "--json")
		t.exitIs(r, 0)
		all, retries := t.events(r.out, ""), t.events(r.out, "retry")
		t.eq(jstr(transportLast(all), "summary"), "whole")
		t.intEq(srv.count(), 2)
		t.require(len(retries) > 0, "a retry event")
		t.eq(jstr(retries[0], "reason"), "the connection was cut before the reply was finished")
	})
}

func TestTransportMaxRetriesBoundsTheAttempts(t *testing.T) {
	run(t, func(t *T) {
		t.settings("{'max_retries': 1}")
		boom := "{'error': 500, 'payload': {'error': {'message': 'boom'}}}"
		srv := t.fake(boom, boom, boom, boom)
		r := transportOne(t, srv, "do it")
		t.exitIs(r, 1)
		t.intEq(srv.count(), 2)
		t.contains(r.err, "is failing (HTTP 500)")
	})
}

func TestTransportAClientErrorIsNotRetried(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'error': 418, 'payload': {'error': {'message': 'teapot'}}}", "{'content': 'never'}")
		r := transportOne(t, srv, "do it", "--json")
		t.exitIs(r, 1)
		t.intEq(srv.count(), 1)
		t.intEq(len(t.events(r.out, "retry")), 0)
	})
}

func TestTransportARateLimitWaitsAsLongAsTheServerSays(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'error': 429, 'payload': {'error': {'message': 'slow down'}}, 'headers': {'Retry-After': "+
			"'1'}}", "{'content': 'ok'}")
		r := transportOne(t, srv, "do it", "--json")
		t.exitIs(r, 0)
		retries := t.events(r.out, "retry")
		t.require(len(retries) == 1, "one retry")
		t.expect(jnum(retries[0], "wait_s", -1) == 1, "it waits the second the server named")
		t.intEq(srv.count(), 2)
	})
}

func TestTransportALongRetryAfterIsCappedAtAMinute(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'error': 503, 'payload': {'error': {'message': 'later'}}, 'headers': {'Retry-After': " +
			"'86400'}}")
		p := t.barecStart(opts{}, "-p", "x", "--json", "--api-base", srv.base)
		line := p.readLineWith(`"retry"`, 30) // the events arrive as they happen
		retry := jsonLoose(line)
		t.eq(jstr(retry, "kind"), "retry")
		t.expect(jnum(retry, "wait_s", -1) == 60, "the wait is a minute")
		p.cmd.Process.Signal(syscall.SIGINT)
		t.exitIs(p.wait(), 130)
	})
}

func TestTransportCredentialsInTheAddressAreNotShown(t *testing.T) {
	run(t, func(t *T) {
		base := fmt.Sprintf("http://someone:hunter2@127.0.0.1:%d/v1", t.closedPort())
		why := fmt.Sprintf("nothing is listening at 127.0.0.1:%d (", t.closedPort())
		r := t.barecIn(opts{timeoutS: 30}, "-p", "x", "--api-base", base, "--model", "m")
		t.exitIs(r, 1)
		t.contains(r.err, why)
		t.lacks(r.err, "hunter2")
	})
}

// ---- the bash tool --------------------------------------------------------------------------------------------------

func TestTransportACommandThatFloodsItsOutputIsKilled(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'tool_calls': [['bash', {'command': 'yes', 'timeout_s': 120}]]}", "{'content': 'ok'}")
		t.exitIs(transportOne(t, srv, "do it"), 0)
		result := transportToolResult(t, srv.request(1), 0)
		last := result[strings.LastIndexByte(result, '\n')+1:]
		t.contains(last, "[killed after writing more than 64 MiB of output, ")
		out := pathJoin(t.lastSession(), "log/outputs/t001_c1.txt")
		t.expect(fileSize(out) < 1<<30, "the output file stays under 1 GiB")
	})
}

func TestTransportTheExitStatusIsReadEvenWhenTheParentIgnoredSigchld(t *testing.T) {
	run(t, func(t *T) {
		// an inherited SIG_IGN would make Linux reap the command itself (ECHILD); barec resets it, so every platform
		// agrees
		srv := t.fake("{'tool_calls': [['bash', {'command': 'exit 3'}]]}", "{'content': 'ok'}")
		// Not through the harness: with SIGCHLD ignored here, barec's own status is lost, as it should be, and
		// os/exec has no ProcessState to show for it.
		cmd := exec.Command(barecBin(), "-p", "x", "--api-base", srv.base)
		cmd.Dir = t.tmp
		signal.Ignore(syscall.SIGCHLD)
		err := cmd.Start()
		if err == nil {
			cmd.Wait()
		}
		signal.Reset(syscall.SIGCHLD)
		t.require(err == nil, "barec starts")
		srv.wait(2, 30)
		t.expect(strings.HasPrefix(transportToolResult(t, srv.request(1), 0), "[exit 3, "), "the status is 3")
	})
}

func TestTransportAnUnusableOutputLimitFallsBackToTheDefault(t *testing.T) {
	run(t, func(t *T) {
		for _, limit := range []string{"-5", "0", "1e300"} {
			t.settings(fmt.Sprintf("{'tool_output_max_chars': %s}", limit))
			srv := t.fake("{'tool_calls': [['bash', {'command': 'seq 1 30000'}]]}", "{'content': 'ok'}")
			t.exitIs(transportOne(t, srv, "do it"), 0)
			n := utf8Len(transportToolResult(t, srv.request(1), 0))
			t.expect(n > 40000 && n < 40500, fmt.Sprintf("limit %s: %d characters shown", limit, n))
		}
	})
}

func TestTransportATimeoutThatIsNotANumberIsRefusedAndReported(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'tool_calls': [['bash', {'command': 'true', 'timeout_s': true}], ['bash', {'command': "+
			"'true', 'timeout_s': ' 7 '}]]}", "{'content': 'ok'}")
		r := transportOne(t, srv, "do it", "--json")
		t.exitIs(r, 0)
		t.jsonEq(toolResults(srv.request(1)), "['bash: timeout_s must be a number of seconds; nothing was "+
			"run', '[exit 0, 0.0s]']")
		results := t.events(r.out, "tool_result")
		t.require(len(results) > 0, "a tool_result event")
		t.eq(jstr(results[0], "result"), "bash: timeout_s must be a number of seconds; nothing was run")
	})
}

func TestTransportArgumentsWithTextAfterTheObjectAreRefused(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'tool_calls': [['bash', '{\"command\": \"echo hi\"} trailing']]}`, "{'content': 'ok'}")
		t.exitIs(transportOne(t, srv, "do it"), 0)
		t.jsonEq(toolResults(srv.request(1)), "['bash: arguments are not valid JSON (invalid JSON at line "+
			"1 column 24 (char 23))']")
	})
}

// ---- numbers from the server ----------------------------------------------------------------------------------------

func TestTransportOutOfRangeNumbersFromTheServerAreKeptInRange(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake(`{'cut': [{'choices': [{'index': 0, 'delta': {'tool_calls': [{'index': -1, 'id': 'a', `+
			`'type': 'function', 'function': {'name': 'bash', 'arguments': '{\"command\": \"echo `+
			`first\"}'}}]}}]}, {'choices': [{'index': 0, 'delta': {'tool_calls': [{'index': 1e300, `+
			`'id': 'b', 'type': 'function', 'function': {'name': 'bash', 'arguments': '{\"command\": `+
			`\"echo second\"}'}}]}}]}, {'choices': [{'index': 0, 'delta': {}, 'finish_reason': `+
			`'tool_calls'}]}, {'choices': [], 'usage': {'prompt_tokens': 1e300, 'completion_tokens': `+
			`-4}}, '[DONE]']}`, "{'content': 'ok'}")
		t.settings("{'context_window': 8192}")
		t.exitIs(transportOne(t, srv, "do it"), 0)
		t.eq(toolFirsts(srv.request(1)), "first\n---\nsecond")
		last := ""
		for _, m := range messages(srv.request(1)) {
			if jstr(m, "role") == "user" {
				last = jstr(m, "content")
			}
		}
		want := "[harness] turn 1 | context 0 / 8,192 tokens | total in 0 (cached 0) out 0 |"
		t.expect(strings.HasPrefix(last, want), "the status line counts nothing: "+last)
	})
}

// ---- HTTP -----------------------------------------------------------------------------------------------------------

func TestTransportNoExpectHeaderIsSent(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'content': 'ok'}")
		t.exitIs(transportOne(t, srv, "do it"), 0)
		t.require(srv.headers(0) != nil, "the request's headers")
		t.expect(jobj(srv.headers(0), "expect") == nil, "no Expect header")
	})
}

// transportContinueOnly reads one request and answers it with a 100 Continue alone.
func transportContinueOnly(listener net.Listener, done chan<- struct{}) {
	defer close(done)
	conn, err := listener.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	var in []byte
	buf := make([]byte, 65536)
	for !strings.Contains(string(in), "\r\n\r\n") {
		n, err := conn.Read(buf)
		if n <= 0 || err != nil {
			break
		}
		in = append(in, buf[:n]...)
	}
	io.WriteString(conn, "HTTP/1.1 100 Continue\r\n\r\n")
}

func TestTransportA100ContinueAloneIsNotAnAnswer(t *testing.T) {
	run(t, func(t *T) {
		listener, base := transportListen(t)
		done := make(chan struct{})
		go transportContinueOnly(listener, done)
		t.settings("{'max_retries': 0, 'context_window': 8192}")
		r := t.barec("-p", "x", "--api-base", base, "--model", "m")
		t.exitIs(r, 1)
		t.contains(r.err, "could not reach the service")
		<-done
	})
}

// An answer without end in each place one is held whole: an error body, one JSON document, one event of a stream.
func TestTransportAnAnswerWithoutEndStopsTheTurn(t *testing.T) {
	run(t, func(t *T) {
		entries := []func(text string) any{
			func(text string) any { return newObj().set("payload", newObj().set("error", text)).set("error", 500.0) },
			func(text string) any { return newObj().set("json", newObj().set("content", text)) },
			func(text string) any { return newObj().set("cut", []any{text}) },
		}
		for i, entry := range entries {
			srv := t.fake("{}", "{'content': 'asked again'}")
			srv.on(0, func(int, any) any { return entry(strings.Repeat("x", maxAnswerBytes+1)) })
			r := transportOne(t, srv, "do it")
			t.Logf("entry %d", i)
			t.exitIs(r, 1)
			t.contains(r.err, "the answer is larger than 32 MiB")
			t.intEq(srv.count(), 1) // not retried
		}
	})
}

// Many data lines are one event too, and a long stream of small events is not.
func TestTransportTheLimitIsOnOneEventNotOnTheStream(t *testing.T) {
	const lineBytes = 1 << 20
	line := []byte("data:" + strings.Repeat("x", lineBytes-6) + "\n")
	events := 0
	p := sseParser{cb: func(string, string) { events++ }}
	for i := 0; i < 40; i++ {
		if !p.feed(line) || !p.feed([]byte("\n")) {
			t.Fatalf("event %d was refused", i)
		}
	}
	if events != 40 {
		t.Errorf("got %d events, want 40", events)
	}
	fed := 0
	for fed < 40 && p.feed(line) {
		fed++
	}
	if fed <= 30 || fed >= 34 {
		t.Errorf("%d lines went into one event, want 31 to 33", fed)
	}
}

// ---- what the model is told -----------------------------------------------------------------------------------------

// The model appends an image to its transcript, as it would in the shell when the command runs: the file ends with
// " ]" and "}", so those go and the new item takes their place.
func transportAttach(t *T) fakeFn {
	return func(int, any) any {
		return bashCall(fmt.Sprintf("f=%s/transcript.json\nsed '$d' \"$f\" | sed '$d' > \"$f.new\"\nprintf "+
			"',\\n%%s\\n]}\\n' '{\"role\": \"user\", \"content\": [{\"type\": \"image_url\", \"image_url\": {\"url\": "+
			"\"data:image/png;base64,AAAA\"}}]}' >> \"$f.new\"\nmv \"$f.new\" \"$f\"", t.lastSession()))
	}
}

func TestTransportARejectedImageIsReplacedByANote(t *testing.T) {
	run(t, func(t *T) {
		// the second call accepts the edit; the third is refused because of the image
		srv := t.fake("{}", "{'tool_calls': [['bash', {'command': 'true'}]]}",
			"{'error': 400, 'payload': {'error': {'message': 'invalid image data'}}}", "{'content': 'ok'}")
		srv.on(0, transportAttach(t))
		t.exitIs(transportOne(t, srv, "do it"), 0)
		parts := []any{}
		for _, m := range messages(srv.request(3)) {
			if list, ok := jobj(m, "content").([]any); ok {
				parts = append(parts, list...)
			}
		}
		t.jsonEq(parts, "[{'type': 'text', 'text': '[harness] an attached image was removed because the API "+
			"rejected it as invalid image data'}]")
	})
}

// ---- reasoning ------------------------------------------------------------------------------------------------------

func transportFirstAssistant(items []any) any {
	for _, m := range items {
		if jstr(m, "role") == "assistant" {
			return m
		}
	}
	return nil
}

func TestTransportALocalReasoningModelGetsItsReasoningBackWithItsToolCalls(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'reasoning': 'think', 'reasoning_details': [{'type': 'reasoning.text', 'text': 'x', "+
			"'index': 0}], 'tool_calls': [['bash', {'command': 'true'}]]}", "{'content': 'ok'}")
		t.exitIs(transportOne(t, srv, "do it", "--model", "qwen3-32b"), 0)
		sent := transportFirstAssistant(messages(srv.request(1)))
		t.eq(jstr(sent, "reasoning_content"), "think")
		t.expect(jobj(sent, "reasoning_details") == nil, "no reasoning_details are sent")
		saved := transportFirstAssistant(t.transcript(t.lastSession()))
		t.expect(jobj(saved, "reasoning_details") == nil, "no reasoning_details are saved")
	})
}

func TestTransportAnotherModelIsNotSentItsReasoning(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'reasoning': 'think', 'tool_calls': [['bash', {'command': 'true'}]]}", "{'content': 'ok'}")
		t.exitIs(transportOne(t, srv, "do it"), 0)
		sent := transportFirstAssistant(messages(srv.request(1)))
		t.require(sent != nil, "an assistant message was sent")
		t.expect(jobj(sent, "reasoning_content") == nil, "no reasoning_content is sent")
		t.eq(jstr(transportFirstAssistant(t.transcript(t.lastSession())), "reasoning_content"), "think")
	})
}

func TestTransportAWrongValueInConfigJsonIsNotCalledInvalidJson(t *testing.T) {
	run(t, func(t *T) {
		// A rejected config.json leaves the defaults, which name no server: nothing is sent, and the note is in the
		// saved transcript all the same.
		srv := t.fake("{'content': 'ok'}")
		h := t.makeSession(srv.base, "")
		t.write(pathJoin(h, "config.json"), "[1]")
		t.intEq(t.agentRun(h, task), 1)
		t.intEq(srv.count(), 0)
		t.contains(dump(t.transcript(h)), "[harness] config.json could not be used (config.json must be a JSON "+
			"object); the previous settings stay in effect.")
	})
}

// Text after the object means the file is not what its writer thinks it is: said, not dropped.
func TestTransportTextAfterTheObjectInConfigJsonIsRefused(t *testing.T) {
	run(t, func(t *T) {
		h := t.makeSession("http://127.0.0.1:9/v1", "")
		path := pathJoin(h, "config.json")
		t.write(path, `{"model": "other"} trailing`)
		a := newAgent(h)
		a.loadConfig()
		t.expect(jstr(a.cfg, "model") != "other", "the model in the refused file is not taken")
		t.require(len(a.notes) == 1, "one note")
		t.expect(strings.HasPrefix(a.notes[0], "[harness] config.json is not valid JSON (invalid JSON at line 1 column "),
			"the note says where: "+a.notes[0])
		t.expect(jsonLoadFile(path) == nil, "the file does not load")
	})
}

func TestTransportAReplyThatIsNotStreamedGetsIdsForItsCalls(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'json': {'tool_calls': [['bash', {'command': 'echo a'}, {'id': null}], ['bash', "+
			"{'command': 'echo b'}, {'id': null}]]}}", "{'content': 'ok'}")
		t.exitIs(transportOne(t, srv, "do it"), 0)
		calls := jeach(jobj(transportFirstAssistant(t.transcript(t.lastSession())), "tool_calls"))
		t.require(len(calls) == 2, "two calls")
		a, b := jstr(calls[0], "id"), jstr(calls[1], "id")
		t.expect(strings.HasPrefix(a, "call_") && strings.HasPrefix(b, "call_") && a != b, "two ids: "+a+" "+b)
	})
}

// transportAssembled is the whole stream in pieces of step bytes; the message it adds up to.
func transportAssembled(t *T, body string, step int) any {
	t.Helper()
	a := newAgent(t.tmp)
	st := newChatStream(a)
	for at := 0; at < len(body); at += step {
		t.expect(st.feed([]byte(body[at:min(at+step, len(body))])), "the piece is taken")
	}
	st.end()
	return st.reply().message
}

// Two calls whose pieces alternate, the second announced first, with a vendor field on one of them.
func TestTransportInterleavedToolCallDeltasAreJoinedByIndex(t *testing.T) {
	run(t, func(t *T) {
		body := `data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"b","function":{"name":"ba",` +
			`"arguments":"{"}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","x":{"k":1},"function":{` +
			`"name":"bash"}},{"index":1,"function":{"name":"sh","arguments":"}"}}]}}]}` + "\n\n" +
			`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"x":{"j":2}}]},` +
			`"finish_reason":"tool_calls"}]}` + "\n\n"
		for step := 1; step < len(body)+1; step += 50 {
			t.jsonEq(transportAssembled(t, body, step), "{'role': 'assistant', 'content': '', 'tool_calls': ["+
				"{'id': 'a', 'type': 'function', 'function': {'name': 'bash', 'arguments': ''}, "+
				"'x': {'k': 1, 'j': 2}}, "+
				"{'id': 'b', 'type': 'function', 'function': {'name': 'bash', 'arguments': '{}'}}]}")
		}
	})
}

// A call that is a list has values without keys, which the vendor fields are copied by.
func TestTransportAStreamedToolCallThatIsAListIsSurvived(t *testing.T) {
	run(t, func(t *T) {
		message := transportAssembled(t, `data: {"choices":[{"delta":{"tool_calls":[["bash"]]}}]}`+"\n\n", 7)
		t.intEq(len(jeach(jobj(message, "tool_calls"))), 1)
	})
}

// ---- ported from other harnesses: Freehand (keys, stalls, redirects, detached jobs) and hax (bash, streams) ---------

func TestTransportWhitespaceAroundTheKeyIsNotSent(t *testing.T) {
	run(t, func(t *T) {
		// a key read from a file ends in a newline, which would end the request's headers in the middle
		srv := t.fake("{'content': 'ok'}")
		o := opts{env: []string{"MY_KEY=  sk-test-1\r\n"}}
		t.exitIs(t.barecIn(o, "-p", "x", "--api-base", srv.base, "--api-key-env", "MY_KEY"), 0)
		t.eq(jstr(srv.headers(0), "authorization"), "Bearer sk-test-1")
	})
}

func TestTransportAKeyWithALineBreakIsRefusedAndNotShown(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'content': 'never'}")
		o := opts{env: []string{"MY_KEY=sk-test-1\nX-Injected: yes"}}
		why := "the API key in $MY_KEY has a line break or another control character in it"
		r := t.barecIn(o, "-p", "x", "--api-base", srv.base, "--api-key-env", "MY_KEY")
		t.exitIs(r, 1)
		t.contains(r.err, why)
		t.lacks(r.err, "sk-test-1")
		t.intEq(srv.count(), 0)
		r = t.barecIn(o, "--api-base", srv.base, "--api-key-env", "MY_KEY", "models")
		t.exitIs(r, 1)
		t.contains(r.err, why)
	})
}

func TestTransportARedirectIsNotFollowedWithTheKey(t *testing.T) {
	run(t, func(t *T) {
		other := t.fake("{'content': 'stolen'}")
		srv := t.fake(fmt.Sprintf("{'error': 307, 'payload': {}, 'headers': {'Location': '%s/chat/completions'}}",
			other.base))
		o := opts{env: []string{"MY_KEY=sk-test-1"}}
		r := t.barecIn(o, "-p", "x", "--api-base", srv.base, "--api-key-env", "MY_KEY")
		t.exitIs(r, 1)
		t.contains(r.err, "HTTP 307")
		t.intEq(other.count(), 0)
	})
}

// transportAnswerSlowly answers the first request with a stream that sends a comment every 0.2s for 1.6s, or nothing,
// before its reply; and a second request at once.
func transportAnswerSlowly(listener net.Listener, pings bool) {
	const head = "HTTP/1.0 200 OK\r\nContent-Type: text/event-stream\r\n\r\n: ping\n\n"
	const reply = `data: {"choices":[{"delta":{"content":"%s"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
	buf := make([]byte, 65536)
	for k := 0; k < 2; k++ {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		// barec hangs up on the silent one: what is written after that fails, and that is all
		conn.Read(buf)
		io.WriteString(conn, head)
		for i := 0; k == 0 && i < 8; i++ {
			time.Sleep(200 * time.Millisecond)
			if pings {
				io.WriteString(conn, ": ping\n\n")
			}
		}
		text := "slow but whole"
		if k > 0 {
			text = "asked again"
		}
		fmt.Fprintf(conn, reply, text)
		conn.(*net.TCPConn).CloseWrite()
		io.Copy(io.Discard, conn)
		conn.Close()
	}
}

// A local server pings while it reads a long prompt, which can take longer than any limit on silence: those comments
// keep the request alive. A stream that sends nothing at all is cut and asked again.
func TestTransportPingsKeepASlowStreamAliveAndSilenceDoesNot(t *testing.T) {
	run(t, func(t *T) {
		t.settings("{'stream_idle_timeout_ms': 800, 'context_window': 8192}")
		for _, pings := range []bool{false, true} {
			listener, base := transportListen(t) // one each: the first may still be answering
			go transportAnswerSlowly(listener, pings)
			r := t.barec("-p", "x", "--json", "--api-base", base, "--model", "m")
			t.exitIs(r, 0)
			want, retries := "asked again", 1
			if pings {
				want, retries = "slow but whole", 0
			}
			t.eq(jstr(transportLast(t.events(r.out, "")), "summary"), want)
			t.intEq(len(t.events(r.out, "retry")), retries)
		}
	})
}

func TestTransportAnErrorInsideAStreamDropsTheHalfReply(t *testing.T) {
	run(t, func(t *T) {
		srv := t.fake("{'cut': [{'choices': [{'index': 0, 'delta': {'content': 'Half'}}]}, "+
			"{'error': {'message': 'slot was lost', 'code': 500}}]}", "{'content': 'whole'}")
		r := transportOne(t, srv, "do it")
		t.exitIs(r, 0)
		t.eq(r.out, "whole\n")
		t.intEq(srv.count(), 2)
		t.lacks(dump(t.transcript(t.lastSession())), "Half")
	})
}

func TestTransportWhatAStreamSendsBesideItsReplyIsIgnored(t *testing.T) {
	run(t, func(t *T) {
		message := transportAssembled(t, "data: not json\n\ndata: []\n\ndata: {}\n\ndata: {\"choices\":null}\n\n"+
			"data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{\"content\":null,\"tool_calls\":null}}]}\n\n"+
			"data: {\"choices\":[{\"delta\":{\"content\":\"b\"},\"finish_reason\":\"stop\"}]}\n\n"+
			"data: [DONE]\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"late\"}}]}\n\n", 5)
		t.jsonEq(message, "{'role': 'assistant', 'content': 'ab'}")
	})
}

// transportRan runs one command as the model would; what it is told, without the time taken.
func transportRan(t *T, command string) string {
	t.Helper()
	srv := t.fake("{}", "{'content': 'ok'}")
	srv.on(0, func(int, any) any { return bashCall(command) })
	t.exitIs(transportOne(t, srv, "do it"), 0)
	return transportToolResult(t, srv.request(1), 0)
}

func TestTransportHowACommandEndedIsAlwaysSaid(t *testing.T) {
	run(t, func(t *T) {
		cases := [][2]string{
			{"true", "[exit 0, 0.0s]"},                                           // nothing written
			{"exec >&- 2>&-; exit 4", "[exit 4, 0.0s]"},                          // its output closed before it ended
			{"kill -TERM $$", "[exit -15, 0.0s]"},                                //
			{"yes | head -n 1; echo ${PIPESTATUS[0]}", "y\n141\n[exit 0, 0.0s]"}, // SIGPIPE has its usual effect
			{"cat; echo end", "end\n[exit 0, 0.0s]"},                             // no input to wait for
		}
		for _, c := range cases {
			t.eq(transportRan(t, c[0]), c[1])
		}
	})
}

func TestTransportACommandReachesBashExactlyAsWritten(t *testing.T) {
	run(t, func(t *T) {
		t.eq(transportRan(t, "cat <<'EOF'\na\\b \"c\" 'd' $HOME `e` \\\\ %s\t\xe2\x9c\x93\nEOF\n"),
			"a\\b \"c\" 'd' $HOME `e` \\\\ %s\t\xe2\x9c\x93\n[exit 0, 0.0s]")
	})
}

func TestTransportACommandTooLongForTheSystemSaysSo(t *testing.T) {
	run(t, func(t *T) {
		const long = 3 << 20 // over the limit of one argument on Linux, of all on macOS
		result := transportRan(t, "true #"+strings.Repeat(" ", long-6))
		t.contains(result, "Argument list too long")
		t.expect(strings.HasSuffix(result, "[exit 127, 0.0s]"), "the status is 127")
	})
}

// What the tool description tells the model to do with a job that should keep running.
func TestTransportADetachedJobDoesNotHoldTheTurnAndOutlivesIt(t *testing.T) {
	run(t, func(t *T) {
		began := monoS()
		result := transportRan(t, "nohup sleep 60 > job.log 2>&1 & echo $!")
		t.expect(monoS()-began < 20, "the turn did not wait for the job")
		digits, end, _ := strings.Cut(result, "\n")
		pid, err := strconv.Atoi(digits)
		t.require(err == nil && pid > 1 && end == "[exit 0, 0.0s]", "a process id and the status: "+result)
		t.expect(syscall.Kill(pid, 0) == nil, "the job is still running")
		syscall.Kill(pid, syscall.SIGKILL)
	})
}
