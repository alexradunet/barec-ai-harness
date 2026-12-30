// A scripted OpenAI-compatible Chat Completions server on 127.0.0.1, for the tests. Each connection gets a goroutine
// of its own, so a slow scripted answer never holds up the next request. Every answer closes its connection
// (HTTP/1.0), which also ends a stream.
//
// Script entries are JSON (J() notation), one per POST in order:
//
//	{'content': s, 'tool_calls': [[name, args, extra?]], 'reasoning': s, 'reasoning_details': [...], 'finish': s}
//	                                  streamed; args an object, or a string sent as it is
//	{'json': {...same...}}            one non-streamed answer
//	{'error': status, 'payload': {...}, 'headers': {...}}
//	{'cut': [chunk, ...]}             a stream that breaks off: no finish_reason, no [DONE]
//
// Past the end, each answer is the text "script exhausted".
package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// fakeFn makes a script entry per request.
type fakeFn func(k int, body any) any

type fakeChat struct {
	t         *T
	mu        sync.Mutex
	listener  net.Listener
	url, base string // http://127.0.0.1:PORT, and with /v1
	script    []any
	fns       map[int]fakeFn
	usageJSON any // nil: the default, which counts the request
	modelIDs  []string
	shape     string
	requests  []any // POST bodies
	heads     []any // and their headers, names lowercased
	postPaths []string
	getPaths  []string
}

// fake starts a server with script; it stops when the test ends.
func (t *T) fake(script ...string) *fakeChat {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeChat{t: t, listener: listener, fns: map[int]fakeFn{}, modelIDs: []string{"test-model"}, shape: "data"}
	for _, entry := range script {
		f.script = append(f.script, J(entry))
	}
	f.url = "http://" + listener.Addr().String()
	f.base = f.url + "/v1"
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	t.Cleanup(func() { listener.Close() })
	return f
}

// ---- answering ------------------------------------------------------------------------------------------------------

var reasons = map[int]string{200: "OK", 400: "Bad Request", 401: "Unauthorized", 403: "Forbidden", 404: "Not Found",
	413: "Request Entity Too Large", 429: "Too Many Requests", 500: "Internal Server Error", 502: "Bad Gateway",
	503: "Service Unavailable"}

func sendJSON(w io.Writer, status int, payload, headers any) {
	body := "null"
	if payload != nil {
		body = jsonDump(payload, jfASCII)
	}
	reason := reasons[status]
	if reason == "" {
		reason = "Status"
	}
	head := fmt.Sprintf("HTTP/1.0 %d %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n", status, reason,
		len(body))
	for _, h := range asObj(headers).members() {
		if value, ok := h.val.(string); ok {
			head += fmt.Sprintf("%s: %s\r\n", h.key, value)
		}
	}
	io.WriteString(w, head+"\r\n"+body)
}

func sseStart(w io.Writer) {
	io.WriteString(w, "HTTP/1.0 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
}

// sseSend sends one event; a string is sent as it is, anything else as JSON.
func sseSend(w io.Writer, payload any) {
	text, ok := payload.(string)
	if !ok {
		text = jsonDump(payload, jfASCII)
	}
	fmt.Fprintf(w, "data: %s\n\n", text)
}

func chunkOf(delta *Obj, finish string) *Obj {
	choice := newObj().set("index", 0.0).set("delta", delta)
	if finish != "" {
		choice.set("finish_reason", finish)
	}
	return newObj().set("choices", []any{choice})
}

func sseDelta(w io.Writer, key string, value any) {
	delta := newObj()
	if key == "content" {
		delta.set("role", "assistant")
	}
	sseSend(w, chunkOf(delta.set(key, value), ""))
}

// rawArguments is a tool call's arguments as the wire carries them: a string as it is, else the value as JSON.
func rawArguments(args any) string {
	if text, ok := args.(string); ok {
		return text
	}
	if args == nil {
		return "null"
	}
	return jsonDump(args, jfASCII)
}

func at(list any, i int) any {
	if items := jeach(list); i < len(items) {
		return items[i]
	}
	return nil
}

// toolName is a scripted call's name: a string, or null for a call without one.
func toolName(call any) any {
	name, ok := at(call, 0).(string)
	return strOrNull(name, ok)
}

func defaultUsage(k int) any {
	return J(fmt.Sprintf("{'prompt_tokens': %d, 'completion_tokens': 30, 'prompt_tokens_details': "+
		"{'cached_tokens': 800}, 'completion_tokens_details': {'reasoning_tokens': 5}}", 1000+k))
}

func answerJSON(w io.Writer, k int, e any, model string, usage any) {
	calls := jeach(jobj(e, "tool_calls"))
	text, hasText := jstrOk(e, "content")
	msg := newObj().set("role", "assistant").set("content", strOrNull(text, hasText))
	if len(calls) > 0 {
		list := []any{}
		for n, c := range calls {
			call := newObj().set("id", fmt.Sprintf("call_%d_%d", k, n)).set("type", "function").
				set("function", newObj().set("name", toolName(c)).set("arguments", rawArguments(at(c, 1))))
			for _, x := range asObj(at(c, 2)).members() {
				call.set(x.key, jdup(x.val))
			}
			list = append(list, call)
		}
		msg.set("tool_calls", list)
	}
	finish := "stop"
	if len(calls) > 0 {
		finish = "tool_calls"
	}
	choice := newObj().set("index", 0.0).set("message", msg).set("finish_reason", finish)
	sendJSON(w, 200, newObj().set("model", model).set("usage", usage).set("choices", []any{choice}), nil)
}

func answerStream(w io.Writer, k int, e any, model string, usage any) {
	sseStart(w)
	if reasoning := jstr(e, "reasoning"); reasoning != "" {
		sseDelta(w, "reasoning_content", reasoning)
	}
	if details := jeach(jobj(e, "reasoning_details")); len(details) > 0 {
		sseDelta(w, "reasoning_details", jdup(jobj(e, "reasoning_details")))
	}
	if text := jstr(e, "content"); text != "" {
		sseDelta(w, "content", text)
	}
	calls := jeach(jobj(e, "tool_calls"))
	// each call in two pieces, so the client has to join arguments split mid-way
	for n, c := range calls {
		raw := rawArguments(at(c, 1))
		cut := utf8Offset(raw, 5)
		first := newObj().set("index", float64(n)).set("id", fmt.Sprintf("call_%d_%d", k, n)).set("type", "function").
			set("function", newObj().set("name", toolName(c)).set("arguments", raw[:cut]))
		for _, x := range asObj(at(c, 2)).members() {
			first.set(x.key, jdup(x.val))
		}
		sseDelta(w, "tool_calls", []any{first})
		second := newObj().set("index", float64(n)).set("function", newObj().set("arguments", raw[cut:]))
		sseDelta(w, "tool_calls", []any{second})
	}
	finish := jstr(e, "finish")
	if finish == "" {
		finish = "stop"
		if len(calls) > 0 {
			finish = "tool_calls"
		}
	}
	sseSend(w, chunkOf(newObj(), finish))
	sseSend(w, newObj().set("choices", []any{}).set("usage", usage).set("model", model))
	sseSend(w, "[DONE]")
}

func (f *fakeChat) answerPost(w io.Writer, k int, body any) {
	f.mu.Lock()
	fn := f.fns[k]
	var entry any
	if fn == nil && k < len(f.script) {
		entry = jdup(f.script[k])
	}
	usage := jdup(f.usageJSON)
	if usage == nil {
		usage = defaultUsage(k)
	}
	f.mu.Unlock()
	if fn != nil {
		entry = fn(k, body)
	}
	if entry == nil {
		entry = J("{'content': 'script exhausted'}")
	}
	model := jstr(body, "model")
	if status, ok := jobj(entry, "error").(float64); ok {
		sendJSON(w, int(status), jobj(entry, "payload"), jobj(entry, "headers"))
	} else if cut := jobj(entry, "cut"); cut != nil {
		sseStart(w) // no finish_reason, no [DONE]: broken off
		for _, c := range jeach(cut) {
			sseSend(w, c)
		}
	} else if one := jobj(entry, "json"); one != nil {
		answerJSON(w, k, one, model, usage)
	} else {
		answerStream(w, k, entry, model, usage)
	}
}

func (f *fakeChat) answerGet(w io.Writer, path string) {
	f.mu.Lock()
	f.getPaths = append(f.getPaths, path)
	var out any
	if path == "/v1/models" {
		list := []any{}
		for _, id := range f.modelIDs {
			if f.shape == "models" {
				list = append(list, newObj().set("name", id).set("model", id))
			} else {
				list = append(list, newObj().set("id", id))
			}
		}
		switch f.shape {
		case "models":
			out = newObj().set("models", list)
		case "list":
			out = list
		default:
			out = newObj().set("object", "list").set("data", list)
		}
	}
	f.mu.Unlock()
	if out != nil {
		sendJSON(w, 200, out, nil)
	} else {
		sendJSON(w, 404, J("{'error': {'message': 'not found'}}"), nil)
	}
}

// ---- reading a request ----------------------------------------------------------------------------------------------

func (f *fakeChat) serve(conn net.Conn) {
	defer conn.Close()
	in := bufio.NewReaderSize(conn, 65536)
	first, err := in.ReadString('\n')
	if err != nil {
		return
	}
	method, path, _ := strings.Cut(strings.TrimSpace(first), " ")
	path, _, _ = strings.Cut(path, " ")
	headers := newObj()
	length := 0
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		if line = strings.TrimRight(line, "\r\n"); line == "" {
			break
		}
		if name, value, ok := strings.Cut(line, ":"); ok {
			name, value = strLower(name), strStrip(value)
			headers.set(name, value)
			if name == "content-length" {
				length, _ = strconv.Atoi(value)
			}
		}
	}
	raw := make([]byte, length)
	n, _ := io.ReadFull(in, raw)
	if method != "POST" {
		f.answerGet(conn, path)
		return
	}
	body := jsonLoose(string(raw[:n]))
	if body == nil {
		body = Null
	}
	f.mu.Lock()
	k := len(f.requests)
	f.requests = append(f.requests, body)
	f.heads = append(f.heads, headers)
	f.postPaths = append(f.postPaths, path)
	f.mu.Unlock()
	f.answerPost(conn, k, body)
}

// ---- the API --------------------------------------------------------------------------------------------------------

// on makes entry k come from fn.
func (f *fakeChat) on(k int, fn fakeFn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fns[k] = fn
}

// usage replaces the default usage with J() text.
func (f *fakeChat) usage(usage string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.usageJSON = J(usage)
}

// models sets what GET /v1/models answers: shape is "data", "models" or "list".
func (f *fakeChat) models(shape string, ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shape, f.modelIDs = shape, ids
}

// count is the POSTs received so far.
func (f *fakeChat) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

// wait waits until n POSTs came; fails the test after timeoutS.
func (f *fakeChat) wait(n int, timeoutS float64) {
	f.t.Helper()
	deadline := time.Now().Add(time.Duration(timeoutS * float64(time.Second)))
	for f.count() < n {
		if time.Now().After(deadline) {
			f.t.Fatalf("%d requests after %.0fs, want %d", f.count(), timeoutS, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// request is POST body k, or nil.
func (f *fakeChat) request(k int) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if k < 0 || k >= len(f.requests) {
		return nil
	}
	return f.requests[k]
}

// headers is the headers of POST k, names lowercased, or nil.
func (f *fakeChat) headers(k int) any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if k < 0 || k >= len(f.heads) {
		return nil
	}
	return f.heads[k]
}

func (f *fakeChat) postPath(k int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if k < 0 || k >= len(f.postPaths) {
		return ""
	}
	return f.postPaths[k]
}

// gets is the GET paths so far.
func (f *fakeChat) gets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.getPaths...)
}
