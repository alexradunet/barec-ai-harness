// OpenAI-compatible Chat Completions against the configured server. The transcript is the `messages` list without
// the system message, which comes from prompt.md.
package main

import (
	"fmt"
	"math"
	"strings"
)

const maxCallIndex = 1024

func chatUser(text string) *Obj {
	return newObj().set("role", "user").set("content", text)
}

// chatToolResult is the message that answers a tool call; hasID false writes a null id.
func chatToolResult(callID string, hasID bool, output string) *Obj {
	return newObj().set("role", "tool").set("tool_call_id", strOrNull(callID, hasID)).set("content", output)
}

func roleIs(item any, role string) bool {
	r, ok := jstrOk(item, "role")
	return ok && r == role
}

// chatText is the text of a message's content: the string, or its text parts joined.
func chatText(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	var b strings.Builder
	for _, p := range jeach(content) {
		switch jstr(p, "type") {
		case "text", "input_text", "output_text":
			b.WriteString(jstr(p, "text"))
		}
	}
	return b.String()
}

func answered(items []any, id string, hasID bool) bool {
	for _, it := range items {
		have, has := jstrOk(it, "tool_call_id")
		if roleIs(it, "tool") && ((!hasID && !has) || (hasID && has && id == have)) {
			return true
		}
	}
	return false
}

// chatOpenCalls is the ids (a string, or Null) of the tool calls that have no result.
func chatOpenCalls(items []any) []any {
	out := []any{}
	for _, it := range items {
		if !roleIs(it, "assistant") {
			continue
		}
		for _, call := range jeach(jobj(it, "tool_calls")) {
			id, has := jstrOk(call, "id")
			if !answered(items, id, has) {
				out = append(out, strOrNull(id, has))
			}
		}
	}
	return out
}

// chatPairCalls gives every open call a result saying text: missing tool messages go right after their assistant
// message, which must be followed by tool messages. Returns the items and how many were added.
func chatPairCalls(items []any, text string) ([]any, int) {
	missing := chatOpenCalls(items)
	added := 0
	for i := 0; i < len(items); i++ {
		if !roleIs(items[i], "assistant") {
			continue
		}
		at := i
		for _, call := range jeach(jobj(items[i], "tool_calls")) {
			id, has := jstrOk(call, "id")
			open := false
			for _, m := range missing {
				s, isString := m.(string)
				open = open || (has && isString && s == id) || (!has && isNull(m))
			}
			if !open {
				continue
			}
			at++
			items = append(items[:at], append([]any{chatToolResult(id, has, text)}, items[at:]...)...)
			added++
		}
		i = at
	}
	return items, added
}

const imageRemoved = "[harness] an attached image was removed because the API rejected it as invalid image data"

func chatStripImages(items []any) int {
	removed := 0
	for _, it := range items {
		content, ok := jobj(it, "content").([]any)
		if !ok {
			continue
		}
		for i, part := range content {
			switch jstr(part, "type") {
			case "image_url", "input_image", "image":
				content[i] = newObj().set("type", "text").set("text", imageRemoved)
				removed++
			}
		}
	}
	return removed
}

// The API does not name this field; servers send it as one or the other.
var reasoningKeys = []string{"reasoning_content", "reasoning"}

func chatStripReasoning(items []any) int {
	removed := 0
	for _, it := range items {
		for _, key := range reasoningKeys {
			if asObj(it).del(key) != nil {
				removed++
			}
		}
	}
	return removed
}

// ---- the request ----------------------------------------------------------------------------------------------------

// Models that expect their earlier reasoning back during tool-call turns; a generic server often rejects unknown
// fields on assistant messages, so nothing is sent back to the rest.
const (
	interleaved = `^(deepseek-(reasoner|r[0-9]|v3\.2|v[4-9]|flash)|kimi-k[2-9]|glm-(4\.[5-9]|[5-9])|` +
		`minimax-m[2-9]|qwen[3-9]|qwq)`
	fillEmpty = `^(deepseek-(reasoner|r[0-9]|v[4-9])|kimi-k[2-9]|glm-)`
)

func modelSlug(model string) string {
	low := strLower(model)
	slug := low[strings.LastIndexByte(low, '/')+1:]
	slug, _, _ = strings.Cut(slug, "@")
	return slug
}

func sendsReasoning(setting any, slug string) (send, fill bool) {
	fill = reSearch(fillEmpty, slug)
	word, _ := setting.(string)
	flag, isBool := setting.(bool)
	switch {
	case (isBool && flag) || word == "on" || word == "true" || word == "always":
		return true, fill
	case (isBool && !flag) || word == "off" || word == "false" || word == "never":
		return false, false
	}
	return reSearch(interleaved, slug), fill
}

// normalizeParts: content parts the model wrote under another API's names are sent under this one's; the transcript
// keeps them.
func normalizeParts(message *Obj) {
	for _, part := range jeach(message.get("content")) {
		_, hasText := jstrOk(part, "text")
		if t := jstr(part, "type"); (t == "input_text" || t == "output_text") && hasText {
			asObj(part).set("type", "text")
		}
	}
}

func chatBody(a *Agent) *Obj {
	cfg := a.cfg
	sendReasoning, fill := sendsReasoning(cfg.get("send_reasoning"), modelSlug(jstr(cfg, "model")))
	messages := []any{newObj().set("role", "system").set("content", a.prompt)}
	for _, it := range a.items {
		m := asObj(jdup(it))
		if m == nil {
			continue
		}
		normalizeParts(m)
		if roleIs(m, "assistant") {
			if !sendReasoning {
				for _, key := range reasoningKeys {
					m.del(key)
				}
			}
			reasoning := jgetTruthy(m, "reasoning_content") || jgetTruthy(m, "reasoning")
			if !jgetTruthy(m, "content") && !jgetTruthy(m, "tool_calls") && !(sendReasoning && reasoning) {
				continue // nothing to send (a cut-off reply); most APIs reject it
			}
			// several OpenAI-compatible servers reject null assistant content
			if c := m.get("content"); c == nil || isNull(c) {
				m.set("content", "")
			}
			if sendReasoning && fill && jgetTruthy(m, "tool_calls") && m.get("reasoning_content") == nil {
				m.set("reasoning_content", jstr(m, "reasoning"))
			}
		} else if roleIs(m, "tool") {
			// A tool result the model wrote as content parts is refused by a server that wants a string there.
			m.set("content", chatText(m.get("content")))
		}
		messages = append(messages, m)
	}
	stream := cfg.get("stream") == nil || jgetTruthy(cfg, "stream")
	body := newObj().set("model", jstr(cfg, "model")).set("messages", messages).set("tools", toolSpecs(a.user)).
		set("stream", stream)
	if stream && !a.noStreamOptions {
		body.set("stream_options", newObj().set("include_usage", true))
	}
	if jgetTruthy(cfg, "max_output_tokens") {
		body.set("max_tokens", math.Floor(jnum(cfg, "max_output_tokens", 0)))
	}
	// The reasoning effort, as the API's top-level `reasoning_effort` field. The value is passed through unchecked:
	// the server is the judge of its levels. `request_extra` can add what a server wants under another name.
	if level := jstr(cfg, "reasoning_effort"); level != "" {
		body.set("reasoning_effort", level)
	}
	for _, extra := range asObj(cfg.get("request_extra")).members() { // the person's own fields always win
		body.set(extra.key, jdup(extra.val))
	}
	return body
}

// ---- the answer -----------------------------------------------------------------------------------------------------

// Reply is what a model call answered.
type Reply struct {
	message                          any  // the assistant message, as it goes into the transcript
	model                            any  // a string, or Null when the server named none
	cut                              bool // finish_reason "length": the reply stopped at the token limit
	input, cached, output, reasoning float64
	latencyS                         float64
}

const (
	callOK = iota
	callHTTP
	callStreamFailure
	callInterrupted
	callNetwork
	callUnreadable
	callCancelled
)

// CallResult is how one request ended.
type CallResult struct {
	kind                int
	status              int
	body, code, problem string
	retryAfter          float64 // -1: none
	net                 int
	reply               Reply
}

// tokens is a token count as the server gave it, or 0 when it is not one.
func tokens(obj any, key string) float64 {
	n := math.Floor(jnum(obj, key, 0))
	if math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 1e15 {
		return 0
	}
	return n
}

func replySet(message any, usage any, model any, finish string) Reply {
	return Reply{message: message, model: model, cut: finish == "length",
		input:     tokens(usage, "prompt_tokens"),
		cached:    tokens(jobj(usage, "prompt_tokens_details"), "cached_tokens"),
		output:    tokens(usage, "completion_tokens"),
		reasoning: tokens(jobj(usage, "completion_tokens_details"), "reasoning_tokens")}
}

// callSlot is one tool call as its deltas arrive. The two strings grow in place and go into call when the reply is
// complete: arguments can come in thousands of pieces.
type callSlot struct {
	index           int
	call            *Obj
	name, arguments strings.Builder
}

// chatStream is a streamed reply as its bytes arrive: feed (false: an event too large), end, then the reply it adds
// up to. The text is shown through the agent's observer as it comes.
type chatStream struct {
	agent              *Agent
	sse                sseParser
	content, reasoning strings.Builder
	model              any
	finish             string
	hasFinish          bool
	slots              []*callSlot // in the order of their index
	usage              any
	done               bool
	startedReasoning   bool
	failCode, failBody string // an error chunk inside the stream
	failed             bool
}

// callIndex is the slot a streamed tool call's index names, kept to a range a reply can have.
func callIndex(index any, fallback int) int {
	n, ok := index.(float64)
	if !ok || math.IsNaN(n) {
		return fallback
	}
	return int(math.Max(0, math.Min(n, maxCallIndex)))
}

// slotFor is the slot for index, made when it is new.
func (st *chatStream) slotFor(index int) *callSlot {
	at := 0
	for at < len(st.slots) && st.slots[at].index < index {
		at++
	}
	if at < len(st.slots) && st.slots[at].index == index {
		return st.slots[at]
	}
	slot := &callSlot{index: index, call: newObj().set("id", Null).set("type", "function").set("function", newObj())}
	st.slots = append(st.slots[:at], append([]*callSlot{slot}, st.slots[at:]...)...)
	return slot
}

// takeCalls is the finished calls as the message's tool_calls.
func (st *chatStream) takeCalls() []any {
	calls := []any{}
	for _, slot := range st.slots {
		asObj(slot.call.get("function")).set("name", slot.name.String()).set("arguments", slot.arguments.String())
		calls = append(calls, slot.call)
	}
	return calls
}

// addCallDelta adds one piece of a tool call to its slot.
func (st *chatStream) addCallDelta(tc any) {
	slot := st.slotFor(callIndex(jobj(tc, "index"), len(st.slots)))
	if id, ok := jstrOk(tc, "id"); ok && id != "" {
		slot.call.set("id", id)
	}
	slot.name.WriteString(jstr(jobj(tc, "function"), "name"))
	slot.arguments.WriteString(jstr(jobj(tc, "function"), "arguments"))
	for _, field := range asObj(tc).members() { // vendor fields on a tool call are kept
		k := field.key
		if k == "index" || k == "id" || k == "type" || k == "function" || isNull(field.val) {
			continue
		}
		have, sub := asObj(slot.call.get(k)), asObj(field.val)
		if have != nil && sub != nil {
			for _, m := range sub.m {
				have.set(m.key, jdup(m.val))
			}
		} else {
			slot.call.set(k, jdup(field.val))
		}
	}
}

// wrapError is an error member as the body of a failure, {"error": {...}} whatever shape the server gave it, and its
// code or type.
func wrapError(failure any) (body, code string) {
	err := asObj(jdup(failure))
	if err == nil {
		text, ok := failure.(string)
		if !ok {
			text = jsonDump(failure, 0)
		}
		err = newObj().set("message", text)
	}
	if jgetTruthy(err, "code") {
		code = jstr(err, "code")
	} else {
		code = jstr(err, "type")
	}
	return jsonDump(newObj().set("error", err), jfASCII), code
}

func (st *chatStream) onEvent(_, data string) {
	if st.done || st.failed {
		return
	}
	if strStrip(data) == "[DONE]" {
		st.done = true
		return
	}
	chunk := asObj(jsonLoose(data))
	if chunk == nil {
		return
	}
	if failure := chunk.get("error"); jtruthy(failure) {
		st.failBody, st.failCode = wrapError(failure)
		st.failed = true
		return
	}
	if model, ok := jstrOk(chunk, "model"); ok && model != "" {
		st.model = model
	}
	if jgetTruthy(chunk, "usage") {
		st.usage = jdup(chunk.get("usage"))
	}
	for _, choice := range jeach(chunk.get("choices")) {
		delta := jobj(choice, "delta")
		piece, ok := "", false
		if jgetTruthy(delta, "reasoning_content") {
			piece, ok = jstrOk(delta, "reasoning_content")
		} else if jgetTruthy(delta, "reasoning") {
			piece, ok = jstrOk(delta, "reasoning")
		}
		if ok {
			st.startedReasoning = true
			st.reasoning.WriteString(piece)
			st.agent.onStream("reasoning", piece)
		}
		if text := jstr(delta, "content"); text != "" {
			st.content.WriteString(text)
			st.agent.onStream("text", text)
		}
		for _, tc := range jeach(jobj(delta, "tool_calls")) {
			st.addCallDelta(tc)
		}
		if finish := jstr(choice, "finish_reason"); finish != "" {
			st.finish, st.hasFinish = finish, true
		}
	}
}

// nameCalls gives ids unique across the transcript: a result is paired with its call by id, so an id an earlier reply
// also used would count that reply's result as this call's.
func nameCalls(calls any) {
	for _, slot := range jeach(calls) {
		if o := asObj(slot); o != nil && !jgetTruthy(o, "id") {
			o.set("id", "call_"+randomHex(16))
		}
	}
}

func (st *chatStream) reply() Reply {
	st.agent.onStream("stream_end", "")
	calls := len(st.slots) > 0
	msg := newObj().set("role", "assistant")
	if st.content.Len() > 0 || calls {
		msg.set("content", st.content.String())
	} else {
		msg.set("content", Null)
	}
	if calls {
		list := st.takeCalls()
		nameCalls(list)
		msg.set("tool_calls", list)
	}
	if st.reasoning.Len() > 0 {
		msg.set("reasoning_content", st.reasoning.String())
	}
	model := st.model
	if model == nil {
		model = Null
	}
	return replySet(msg, st.usage, model, st.finish)
}

func newChatStream(a *Agent) *chatStream {
	st := &chatStream{agent: a}
	st.sse.cb = st.onEvent
	return st
}

func (st *chatStream) feed(data []byte) bool {
	return st.sse.feed(data)
}

func (st *chatStream) end() {
	st.sse.finish()
}

func replyFromJSON(data any) Reply {
	var choice any
	if choices := jeach(jobj(data, "choices")); len(choices) > 0 {
		choice = choices[0]
	}
	msg := jobj(choice, "message")
	out := newObj().set("role", "assistant")
	if jgetTruthy(msg, "content") {
		out.set("content", jdup(jobj(msg, "content")))
	} else {
		out.set("content", "")
	}
	if jgetTruthy(msg, "tool_calls") {
		calls := jdup(jobj(msg, "tool_calls"))
		nameCalls(calls)
		out.set("tool_calls", calls)
	}
	for _, key := range reasoningKeys {
		if jgetTruthy(msg, key) {
			out.set("reasoning_content", jdup(jobj(msg, key)))
			break
		}
	}
	model, hasModel := jstrOk(data, "model")
	return replySet(out, jobj(data, "usage"), strOrNull(model, hasModel), jstr(choice, "finish_reason"))
}

func netProblem(res *httpResult) string {
	switch res.net {
	case netTimeout:
		return "the service did not answer in time"
	case netRefused:
		return "the connection was refused (is the service running at that address?)"
	case netDNS:
		return "the service's address could not be found (DNS); check the network or api_base"
	}
	why := res.err
	if why == "" {
		why = "no answer"
	}
	return "could not reach the service: " + why
}

const cutProblem = "the connection was cut before the reply was finished"

// plainAnswer is the result of a server that ignored "stream" and answered with one JSON document, which must be a
// finished response.
func plainAnswer(raw string, out *CallResult) {
	data := jsonLoose(raw)
	var choice any
	if choices := jeach(jobj(data, "choices")); len(choices) > 0 {
		choice = choices[0]
	}
	finish := jobj(choice, "finish_reason")
	switch {
	case data == nil:
		why := jsonError(raw)
		if why == "" {
			why = "not JSON"
		}
		out.kind = callUnreadable
		out.body = fmt.Sprintf("the API returned a response that could not be parsed (%s)", why)
	case !isObj(data):
		out.kind = callInterrupted
		out.body = "the API returned something else than a response object"
	case jgetTruthy(data, "error"):
		out.kind = callStreamFailure
		out.body, out.code = wrapError(jobj(data, "error"))
	case !isObj(jobj(choice, "message")) || finish == nil || isNull(finish):
		out.kind = callInterrupted
		out.body = "the API returned an unfinished response: " + utf8Clip(jsonDump(data, jfASCII), 500)
	default:
		out.kind = callOK
		out.reply = replyFromJSON(data)
	}
	if out.kind == callInterrupted && out.problem == "" {
		out.problem = cutProblem
	}
}

func chatSendOnce(a *Agent, token string) (out CallResult, retryPlain bool) {
	cfg := a.cfg
	headers := [][2]string{{"Content-Type", "application/json"}}
	if token != "" {
		headers = append(headers, [2]string{"Authorization", "Bearer " + token})
	}
	body := chatBody(a)
	raw := jsonDump(body, jfTight)
	st := newChatStream(a)
	res := &httpResult{}
	var plain []byte
	streaming, decided, wantsStream := false, false, jgetTruthy(body, "stream")
	idle := math.Max(jnum(cfg, "stream_idle_timeout_ms", 300000)/1000, 0.001)
	req := &httpRequest{url: apiURL(jstr(cfg, "api_base"), "/chat/completions"), headers: headers, body: &raw,
		cancellable: true, idleTimeoutS: idle}
	// Where an answer's bytes go: a stream is parsed as it comes, one JSON document is kept whole.
	req.onData = func(data []byte) bool {
		if !decided {
			streaming = ciFind(res.contentType, "event-stream") >= 0 ||
				(wantsStream && ciFind(res.contentType, "json") < 0)
			decided = true
		}
		a.responseStarted = true
		if streaming {
			return st.feed(data)
		}
		if len(plain)+len(data) > maxAnswerBytes {
			return false
		}
		plain = append(plain, data...)
		return true
	}
	httpPerformInto(req, res)
	if streaming {
		st.end()
	}
	complete := st.done || st.hasFinish || st.failed
	out.retryAfter = -1
	switch {
	case res.net == netCancelled || gCancel.Load():
		out.kind = callCancelled
	case res.net == netTooLarge && !complete:
		out.kind, out.net, out.body = callUnreadable, res.net, res.err
	case res.net != netOK && (res.started || a.responseStarted) && !complete:
		out.kind = callInterrupted
		out.body, out.problem = res.err, cutProblem
		if out.body == "" {
			out.body = "the connection was cut"
		}
		if res.net == netTimeout {
			out.body, out.problem = "the service did not answer in time", "the service did not answer in time"
		}
	case res.net != netOK && !complete:
		out.kind, out.net, out.problem = callNetwork, res.net, netProblem(res)
	case res.status < 200 || res.status >= 300:
		out.kind, out.status = callHTTP, res.status
		out.body = utf8Clean(res.body)
		out.retryAfter = parseRetryAfter(res.retryAfter)
		if res.status == 400 && strings.Contains(out.body, "stream_options") && body.get("stream_options") != nil {
			a.noStreamOptions = true
			retryPlain = true
		}
		out.code, _ = errorCode(out.body)
	case streaming && st.failed:
		out.kind, out.code, out.body = callStreamFailure, st.failCode, st.failBody
		out.retryAfter = parseRetryAfter(res.retryAfter)
	case streaming && !st.done && !st.hasFinish:
		out.kind = callInterrupted
		out.body, out.problem = "the stream ended before its final chunk", cutProblem
	case streaming:
		out.kind = callOK
		out.reply = st.reply()
	default:
		plainAnswer(string(plain), &out)
	}
	return out, retryPlain
}

func chatSend(a *Agent, token string) CallResult {
	out, retryPlain := chatSendOnce(a, token)
	if retryPlain { // a server that does not know stream_options: asked again without
		out, _ = chatSendOnce(a, token)
	}
	return out
}
