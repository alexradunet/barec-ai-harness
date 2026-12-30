// One ReAct loop; the model decides everything else, including what stays in its context.
//
// A run lives in a session directory (session.go, docs/sessions.md). transcript.json holds the messages sent to the
// model, rewritten after every turn; an edited file replaces the in-memory transcript before the next call
// (reverted, with the error shown, if the API rejects it). state.json holds the counters and the hash of the
// transcript as last written, which is how an edit is told apart from this process's own save.
package main

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/user"
	"strings"
	"time"

	barec "github.com/alexradunet/barec-ai-harness"
)

const (
	retryDelayS    = 0.5 // the first wait; each retry doubles it
	maxWaitS       = 60.0
	defaultRetries = 5
	noResult       = "[harness] this tool call has no result: the agent process stopped before it returned"
	// A server's answer to a tool call without a result.
	unpaired        = "No tool output found for function call|must be followed by tool messages responding to each"
	contextOverflow = "context[_ ](length|window)|exceeds.*context (window|length)|maximum context|" +
		"prompt (is )?too long|input token count.*exceeds|maximum prompt length|" +
		"exceeded model token limit|context window exceeds|reduce the length of the messages|" +
		"exceeds the available context size|exceeded the model's context size"
	// In state.json while an edit waits for the server's verdict: how many items came from the edited file. Those
	// after them (the person's message, this turn's calls and results) are not part of the edit and outlive its
	// refusal.
	editedItemsKey = "transcript_edited_items"
)

var nonRetryableCodes = []string{"invalid_api_key", "authentication_error", "permission_error",
	"invalid_request_error", "context_length_exceeded", "model_not_found"}

func nonRetryable(code string) bool {
	for _, c := range nonRetryableCodes {
		if code == c {
			return true
		}
	}
	return false
}

// Agent is one open session and the turn it runs.
type Agent struct {
	h, outDir       string
	ioError         string // the last storage failure: the file and the cause
	cfg, meta       *Obj
	items           []any
	prompt          string
	sha             string
	savedLen        int
	savedBytes      int64
	editedPending   bool
	logToStderr     bool
	noStreamOptions bool
	responseStarted bool
	notes           []string
	user            string
	observer        func(kind string, data *Obj)
	lock            *os.File
	withContext     bool // a new session's first message starts with contextBlock (true but in tests)
}

// Outcome is how a submitted message ended, for the front end to show.
type Outcome struct {
	status  string // done, error, interrupted, context_full, stopped_max_turns
	summary string // the reply, or what stopped the turn
	exit    int    // exitStatusOf(status)
}

// ModelError is a model call that failed for good.
type ModelError struct {
	status     int
	body, code string
	retriedS   float64
}

func (a *Agent) metaInt(key string) int64 {
	return int64(jnum(a.meta, key, 0))
}

func (a *Agent) metaAdd(key string, by float64) {
	a.meta.set(key, jnum(a.meta, key, 0)+by)
}

// ---- files ----------------------------------------------------------------------------------------------------------

func newAgent(root string) *Agent {
	a := &Agent{h: root, outDir: pathJoin(root, "log/outputs"), cfg: defaultConfig(), items: []any{},
		logToStderr: true, withContext: true}
	m := newObj().set("turn", 0.0).set("t0", nowS()).set("status", "running").set("finish_summary", Null)
	for _, counter := range []string{"model_calls", "input_tokens", "cached_tokens", "output_tokens",
		"reasoning_tokens", "last_context_tokens", "model_latency_s", "throttle_waits", "throttle_wait_s",
		"tool_calls", "bash_calls", "transcript_edits"} {
		m.set(counter, 0.0)
	}
	a.meta = m.set("transcript_sha", "").set("version", barecVersion).set("auth", Null)
	a.user = os.Getenv("LOGNAME")
	if a.user == "" {
		a.user = os.Getenv("USER")
	}
	if a.user == "" {
		a.user = "the current user"
		if u, err := user.Current(); err == nil && u.Username != "" {
			a.user = u.Username
		}
	}
	return a
}

// observe reports one thing the agent did: output goes through here only.
func (a *Agent) observe(kind string, data *Obj) {
	if a.observer != nil {
		a.observer(kind, data)
	}
}

func (a *Agent) logf(format string, args ...any) {
	if a.logToStderr {
		fmt.Fprintf(os.Stderr, "%s %s\n", time.Now().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
}

func (a *Agent) loadConfig() {
	raw, err := readFile(pathJoin(a.h, "config.json"))
	if err != nil {
		return
	}
	data, err := jsonStrict(string(raw))
	if err != nil {
		a.notes = append(a.notes, fmt.Sprintf("[harness] config.json is not valid JSON (%s); the previous settings stay "+
			"in effect.", jsonError(string(raw))))
		return
	}
	if !isObj(data) {
		// valid JSON with a wrong value is not a syntax error, and the note must not send the model looking for one
		a.notes = append(a.notes, "[harness] config.json could not be used (config.json must be a JSON object); the "+
			"previous settings stay in effect.")
		return
	}
	merged := defaultConfig()
	for _, field := range asObj(data).m {
		merged.set(field.key, jdup(field.val))
	}
	if !jgetTruthy(data, "api_key_env") {
		merged.set("api_key_env", Null)
	}
	a.cfg = merged
}

// loadPrompt: not kept in the session: the prompt is the binary's, plus a note when a person is there.
func (a *Agent) loadPrompt() {
	raw := barec.PromptMD
	if jgetTruthy(a.meta, "interactive") {
		raw += interactiveNote
	}
	// The prompt names the transcript by its real path, wherever this session lives.
	named := strings.ReplaceAll(raw, "{transcript_path}", pathJoin(a.h, "transcript.json"))
	a.prompt = strings.ReplaceAll(named, "{image_part}", "an image_url part")
}

func (a *Agent) appendNote(text string) {
	a.items = append(a.items, chatUser(text))
}

func (a *Agent) flushNotes() {
	if len(a.notes) == 0 {
		return
	}
	a.appendNote(strings.Join(a.notes, "\n"))
	a.notes = nil
}

// ---- saving ---------------------------------------------------------------------------------------------------------
// transcript.json and state.json are each replaced whole by a rename, but a save of both is two renames. So a save
// first records in state.json what it is about to do (a "pending" entry with the transcript's old and new hashes),
// then replaces transcript.json, then writes state.json without the entry. Opening finds out from the transcript's
// hash which of the two happened. Between those saves, state.json also keeps the items of the turn under way (the
// "tail"): the model's reply with its calls is in it before any command runs, and each result after it.

// ioFailed keeps a storage failure with its file and cause for whoever reports the outcome.
func (a *Agent) ioFailed(err error) error {
	a.ioError = err.Error()
	return err
}

func (a *Agent) stateNow() *Obj {
	st := asObj(jdup(a.meta))
	st.set("transcript_edit_pending", a.editedPending)
	if a.savedLen < len(a.items) {
		st.set("tail", jdup(a.items[a.savedLen:]))
	}
	return st
}

// saveMeta writes state.json; a failure is kept in ioError: a save that fails stops the turn.
func (a *Agent) saveMeta() error {
	if err := stateSave(a.h, a.stateNow()); err != nil {
		return a.ioFailed(err)
	}
	return nil
}

// transcriptText is the conversation as transcript.json holds it.
func (a *Agent) transcriptText() string {
	return jsonDump(newObj().set("items", a.items), jfIndent) + "\n"
}

// saveLastGood keeps raw as the transcript to go back to when the server refuses an edit.
func (a *Agent) saveLastGood(raw []byte) error {
	last := pathJoin(a.h, lastGood)
	err := mkdirP(pathDir(last), 0o777)
	if err == nil {
		err = writeFileAtomic(last, raw)
	}
	if err != nil {
		return fmt.Errorf("could not save %s: %s", last, strerror(err))
	}
	return nil
}

// saveTranscript writes the conversation and the state that goes with it; a failure is kept in ioError.
func (a *Agent) saveTranscript(good bool) error {
	raw := []byte(a.transcriptText())
	path := pathJoin(a.h, "transcript.json")
	sha := sha256Hex(raw)
	// An edited transcript becomes "last good" only once the API has accepted it; a crashed turn never does.
	keep := good && !a.editedPending
	st := a.stateNow()
	st.set("pending", newObj().set("old", a.sha).set("new", sha).set("items", float64(len(a.items))).
		set("last_good", keep))
	if err := stateSave(a.h, st); err != nil {
		return a.ioFailed(err)
	}
	if err := writeFileAtomic(path, raw); err != nil {
		// The recorded sha stays that of the file on disk: otherwise the old file would look like a person's edit and
		// replace this turn in memory.
		return a.ioFailed(fmt.Errorf("could not save %s: %s", path, strerror(err)))
	}
	a.savedBytes = int64(len(raw))
	a.sha = sha
	a.savedLen = len(a.items)
	a.meta.set("transcript_sha", a.sha)
	a.meta.set("transcript_items", float64(a.savedLen))
	if keep {
		if err := a.saveLastGood(raw); err != nil {
			return a.ioFailed(err)
		}
	}
	return a.saveMeta()
}

func (a *Agent) editedItems() int {
	return int(jnum(a.meta, editedItemsKey, float64(len(a.items))))
}

// adopt takes items, an edited transcript, as the conversation. Items in memory past what was last written (this
// turn's model output and tool results, when the edit happened mid-turn through bash) are kept after them.
func (a *Agent) adopt(items []any, before int, when string, bytes int) {
	after := len(items)
	tail := 0
	if len(a.items) > a.savedLen {
		tail = len(a.items) - a.savedLen
		items = append(items, a.items[a.savedLen:]...)
	}
	a.items = items
	a.savedLen = after
	a.editedPending = true
	a.meta.set(editedItemsKey, float64(after))
	a.metaAdd("transcript_edits", 1)
	kept := ""
	if tail > 0 {
		kept = fmt.Sprintf("; the %d items of the current turn were appended after them", tail)
	}
	a.notes = append(a.notes, fmt.Sprintf("[harness] loaded your edited transcript.json (%d -> %d items%s).", before,
		after, kept))
	f := newObj().set("when", when).set("items_before", float64(before)).set("items_after", float64(after)).
		set("tail", float64(tail)).set("bytes_before", float64(a.savedBytes)).set("bytes_after", float64(bytes))
	a.savedBytes = int64(bytes)
	a.observe("transcript_edit", f)
}

// loadTranscriptIfEdited adopts transcript.json if it is no longer what this session last wrote.
func (a *Agent) loadTranscriptIfEdited(when string) {
	raw, err := readFile(pathJoin(a.h, "transcript.json"))
	if err != nil {
		return
	}
	sha := sha256Hex(raw)
	if sha == a.sha {
		return
	}
	items, why := transcriptParse(raw)
	a.sha = sha
	if why != "" {
		a.notes = append(a.notes, fmt.Sprintf("[harness] transcript.json was edited but could not be loaded (%s); the "+
			"previous transcript is used.", why))
		return
	}
	a.adopt(items, a.savedLen, when, len(raw))
}

// reconcile settles a save that was cut short: the transcript's hash says whether it was replaced. Anything else is
// a change nobody can attribute, and the session is not opened on a guess. dropTail: the new transcript holds it.
func (a *Agent) reconcile(pending any) (dropTail bool, err error) {
	path := pathJoin(a.h, "transcript.json")
	raw, readErr := readFile(path)
	sha := ""
	if readErr == nil {
		sha = sha256Hex(raw)
	}
	old := jstr(pending, "old")
	if updated, ok := jstrOk(pending, "new"); readErr == nil && ok && sha == updated {
		a.meta.set("transcript_sha", sha)
		a.meta.set("transcript_items", jnum(pending, "items", 0))
		if jgetTruthy(pending, "last_good") {
			err = a.saveLastGood(raw)
		}
		return true, err
	}
	if sha != old {
		return false, fmt.Errorf("a save of session %s was cut short, and transcript.json has changed since, so barec "+
			"cannot tell which conversation is current. Check %s (%s is the last one the server accepted), then remove "+
			"\"pending\" from %s/%s to open it", pathBase(a.h), path, lastGood, a.h, stateFile)
	}
	return false, nil
}

// loadTranscript is the conversation as it was left: the file, compared with the hash saved with it, then the turn
// that was under way (tail). A file changed while the session was closed is an edit like any other; one that cannot
// be read stops the open rather than starting empty.
func (a *Agent) loadTranscript(tail []any) error {
	a.items = tail
	if a.items == nil {
		a.items = []any{}
	}
	a.savedLen = 0
	path := pathJoin(a.h, "transcript.json")
	raw, err := readFile(path)
	if errors.Is(err, os.ErrNotExist) && a.sha == "" {
		return nil // a session that has not had its first message yet
	}
	if err != nil {
		return fmt.Errorf("cannot read %s: %s", path, strerror(err))
	}
	items, why := transcriptParse(raw)
	sha := sha256Hex(raw)
	if why != "" {
		return fmt.Errorf("%s cannot be read (%s). Fix it, or copy %s over it", path, why, lastGood)
	}
	if sha == a.sha {
		a.savedLen = len(items)
		a.savedBytes = int64(len(raw))
		a.items = append(items, a.items...)
	} else {
		a.adopt(items, int(jnum(a.meta, "transcript_items", 0)), "while closed", len(raw))
		a.sha = sha
	}
	return nil
}

// repairToolPairs gives tool calls left without a result (a crash mid-turn) an error result, so the next request is
// valid. Returns how many it added; an error when the repair could not be saved.
func (a *Agent) repairToolPairs() (int, error) {
	var own any
	if at := a.editedItems(); at >= 0 && at < len(a.items) {
		own = a.items[at]
	}
	items, added := chatPairCalls(a.items, noResult)
	a.items = items
	if added == 0 {
		return 0, nil
	}
	if a.editedPending { // results put among the edited items moved where they end
		edited := 0
		for edited < len(a.items) && (own == nil || a.items[edited] != own) {
			edited++
		}
		a.meta.set(editedItemsKey, float64(edited))
	}
	a.notes = append(a.notes, fmt.Sprintf("[harness] %d tool call(s) had no result because the agent process stopped "+
		"before they returned; each got an error result. Re-run them if still needed.", added))
	return added, a.saveTranscript(true)
}

// open takes the session's lock, held until close, and loads where it was left. The error carries exitBusy or
// exitError.
func (a *Agent) open() error {
	if why := sessionUnsupported(a.h); why != "" {
		return errors.New(why)
	}
	lock, err := sessionLock(a.h)
	if err != nil {
		return err
	}
	a.lock = lock
	if err := a.load(); err != nil {
		a.close()
		return err
	}
	return nil
}

func (a *Agent) load() error {
	state, err := stateLoad(a.h)
	if err != nil {
		return err
	}
	pending := state.del("pending")
	tail, _ := state.del("tail").([]any)
	for _, field := range state.m {
		a.meta.set(field.key, jdup(field.val))
	}
	settle := pending != nil
	if settle {
		dropTail, err := a.reconcile(pending)
		if dropTail {
			tail = nil
		}
		if err != nil {
			return err
		}
	}
	a.editedPending = jgetTruthy(a.meta, "transcript_edit_pending")
	a.sha = jstr(a.meta, "transcript_sha")
	a.loadConfig()
	a.loadPrompt()
	if err := a.loadTranscript(tail); err != nil {
		return err
	}
	if settle { // a save that was cut short is settled now, on disk too
		if err := a.saveMeta(); err != nil {
			return err
		}
	}
	_, err = a.repairToolPairs()
	return err
}

func (a *Agent) close() {
	sessionUnlock(&a.lock)
}

// onStream shows a piece of the reply as it comes: "text", "reasoning" or "stream_end".
func (a *Agent) onStream(kind, delta string) {
	if a.observer == nil {
		return
	}
	data := newObj()
	if kind != "stream_end" {
		data.set("delta", delta)
	}
	a.observe(kind, data)
}

// ---- model ----------------------------------------------------------------------------------------------------------

func modelError(status int, body string) *ModelError {
	code, _ := errorCode(body)
	return &ModelError{status: status, body: body, code: code}
}

func (e *ModelError) text() string {
	cut := utf8Clip(e.body, 2000)
	if e.status != 0 {
		return fmt.Sprintf("HTTP %d: %s", e.status, cut)
	}
	return cut
}

func (e *ModelError) overflow() bool {
	if reSearch("rate limit|too many requests|throttl", e.body) {
		return false
	}
	return e.status == 413 || e.code == "context_length_exceeded" || reSearch(contextOverflow, e.body)
}

func imageInputError(body string) bool {
	return reSearch("invalid_image(_[a-z]+)?|invalid image|image data.*(invalid|valid image|decode)", body)
}

func (e *ModelError) rejectsTranscriptEdit() bool {
	if e.status == 400 {
		return true
	}
	if e.status != 422 {
		return false
	}
	// Only content-schema diagnostics identify the edited history, not tool definitions or model settings.
	message := errorDetail(e.body)
	return reSearch(`(^|[^a-z0-9_])(messages|input)(\[[0-9]+\]|\.[0-9]+)(\.content)?([[:space:]]|:|$)`, message) &&
		reSearch("(missing field|invalid type|unknown variant|unknown field)", message)
}

func (a *Agent) localHost() bool {
	host := urlHost(jstr(a.cfg, "api_base"))
	return host == "localhost" || host == "::1" || host == "0.0.0.0" || strings.HasPrefix(host, "127.")
}

func (a *Agent) maxRetries() int {
	n, ok := a.cfg.get("max_retries").(float64)
	if !ok {
		n = defaultRetries
	}
	return int(math.Max(0, math.Min(n, 100)))
}

// retryDelay is exponential with jitter, so parallel runs do not retry in step, or the server's own Retry-After;
// either way at most a minute, since a run nobody watches must not sleep for whatever a header says.
func retryDelay(attempt int, retryAfter float64) float64 {
	wait := retryAfter
	if retryAfter < 0 {
		wait = retryDelayS * math.Pow(2, float64(min(attempt, 16))) * (0.9 + 0.2*rand.Float64())
	}
	return math.Min(wait, maxWaitS)
}

// cancellableSleep returns false when the person stopped the turn while it waited.
func cancellableSleep(seconds float64) bool {
	until := monoS() + seconds
	for !gCancel.Load() {
		left := until - monoS()
		if left <= 0 {
			return true
		}
		sleepS(math.Min(left, 0.05))
	}
	return false
}

func cutDetails() *Obj {
	return newObj().set("reason", "length")
}

// failureOf is the failure a result that is not a reply stands for.
func failureOf(r *CallResult) *ModelError {
	answered := r.kind == callHTTP || r.kind == callStreamFailure || r.kind == callUnreadable
	e := &ModelError{code: r.code, body: r.problem}
	if answered {
		e.status, e.body = 200, r.body
	}
	if r.kind == callHTTP {
		e.status = r.status
	}
	return e
}

// retryable reports whether another attempt can get another answer: none came, the reply broke off, or the server is
// busy or failing. Some servers report an overflow as a 5xx; resending cannot make it fit.
func (a *Agent) retryable(r *CallResult, e *ModelError) bool {
	switch {
	case r.kind == callNetwork:
		return r.net != netTLS && !(r.net == netRefused && a.localHost())
	case r.net == netTooLarge:
		return false // asked again, the server would send as much again
	case r.kind == callInterrupted || r.kind == callUnreadable:
		return true
	case r.kind == callHTTP && r.status != 429 && r.status < 500:
		return false
	}
	return !nonRetryable(e.code) && !e.overflow() && !imageInputError(e.body) &&
		!(a.editedPending && e.rejectsTranscriptEdit())
}

func retryReason(r *CallResult) string {
	switch r.kind {
	case callHTTP:
		return fmt.Sprintf("HTTP %d", r.status)
	case callStreamFailure:
		code := r.code
		if code == "" {
			code = "no error code"
		}
		return fmt.Sprintf("the stream failed (%s)", code)
	case callUnreadable:
		return "the response could not be read"
	}
	if r.problem == "" {
		return "no answer"
	}
	return r.problem
}

// shownURL is api_base as it may be shown: a user:password@ in it must not reach an error, the log or the output.
func shownURL(url string) string {
	from := strings.Index(url, "://")
	if from < 0 {
		from = 0
	} else {
		from += 3
	}
	end := from + len(urlNetloc(url))
	at := strings.IndexByte(url[from:], '@')
	if at < 0 || from+at > end {
		return url
	}
	return url[:from] + url[from+at+1:]
}

// nothingListening: a server on this machine that refuses the connection is not running; waiting does not start it.
func (a *Agent) nothingListening() *ModelError {
	return modelError(0, fmt.Sprintf("nothing is listening at %s (the connection was refused). That address is on "+
		"this machine: start the server there, or point api_base at the right port",
		urlNetloc(shownURL(jstr(a.cfg, "api_base")))))
}

// callModel returns the reply, or the failure, or neither when the person stopped the turn.
func (a *Agent) callModel() (*Reply, *ModelError) {
	if !jgetTruthy(a.cfg, "api_base") { // a session's config.json that was edited, or cannot be used
		return nil, modelError(0, noServer)
	}
	limit := a.maxRetries()
	waited := 0.0
	for attempt := 0; !gCancel.Load(); attempt++ {
		token, badKey := configAPIKey(a.cfg)
		if token != "" {
			a.meta.set("auth", "api_key")
		} else {
			a.meta.set("auth", "none")
		}
		if badKey != nil {
			return nil, modelError(0, badKey.Error())
		}
		t1 := nowS()
		a.responseStarted = false
		r := chatSend(a, token)
		if r.kind == callCancelled || gCancel.Load() {
			break
		}
		if r.kind == callOK {
			r.reply.latencyS = nowS() - t1
			return &r.reply, nil
		}
		e := failureOf(&r)
		if attempt >= limit || !a.retryable(&r, e) {
			if r.kind == callNetwork && r.net == netRefused && a.localHost() {
				e = a.nothingListening()
			}
			e.retriedS = waited
			a.logf("model call failed: %s", e.text())
			return nil, e
		}
		wait := retryDelay(attempt, r.retryAfter)
		reason, detail := retryReason(&r), ""
		if e.status != 0 {
			detail = errorDetail(e.body)
		}
		a.logf("model call failed (%s); retrying in %.1fs (retry %d of %d)", reason, wait, attempt+1, limit)
		var status any = Null
		if e.status > 0 {
			status = float64(e.status)
		}
		a.observe("retry", newObj().set("reason", reason).set("status", status).set("wait_s", wait).
			set("attempt", float64(attempt+1)).set("max_retries", float64(limit)).set("detail", utf8Clip(detail, 2000)))
		if !cancellableSleep(wait) {
			break
		}
		waited += wait
		if r.status == 429 || r.status >= 500 {
			a.metaAdd("throttle_waits", 1)
			a.metaAdd("throttle_wait_s", wait)
		}
	}
	return nil, nil
}

// failureText is a failed model call in words the person can act on: who answered, what it means, the service's own
// message, and what to do.
func (a *Agent) failureText(e *ModelError) string {
	host := urlHost(jstr(a.cfg, "api_base"))
	if host == "" {
		host = "the service"
	}
	raw := e.body
	if e.status != 0 {
		raw = errorDetail(e.body)
	}
	ended := raw != "" && strings.ContainsRune(".!?", rune(raw[len(raw)-1]))
	last := raw[strings.LastIndexByte(raw, ' ')+1:]
	link := strings.HasPrefix(last, "http://") || strings.HasPrefix(last, "https://")
	// a sentence ends with a full stop, unless it ends with a link, which the stop would break when clicked
	detail := raw
	if !ended && !link {
		detail += "."
	}
	retried := ""
	if e.retriedS >= 0.5 {
		retried = fmt.Sprintf(", still after retrying for %.0fs", e.retriedS)
	}
	env := jstr(a.cfg, "api_key_env")
	model, ok := jstrOk(a.cfg, "model")
	if !ok {
		model = "unset"
	}
	switch s := e.status; {
	case s == 0:
		return fmt.Sprintf("No answer from %s%s: %s", host, retried, detail)
	case s == 401 && env == "":
		return fmt.Sprintf("%s asked for an API key and none was sent (HTTP 401): %s Name the variable that holds the "+
			"key for this address with --api-key-env (or \"api_key_env\" in config.json).", host, detail)
	case s == 401:
		return fmt.Sprintf("%s did not accept the API key (HTTP 401): %s Check the key in $%s.", host, detail, env)
	case s == 403:
		return fmt.Sprintf("%s refused the request (HTTP 403): %s", host, detail)
	case s == 404:
		return fmt.Sprintf("%s does not know the model %s or the address (HTTP 404): %s Pick another model with "+
			"--model, or check api_base.", host, model, detail)
	case s == 413:
		return fmt.Sprintf("The request is too large for %s (HTTP 413): %s", host, detail)
	case s == 429:
		return fmt.Sprintf("%s is limiting requests from this account (HTTP 429)%s: %s", host, retried, detail)
	case s >= 500:
		return fmt.Sprintf("%s is failing (HTTP %d)%s: %s", host, s, retried, detail)
	case s == 200:
		return fmt.Sprintf("%s sent a reply that could not be read%s: %s", host, retried, detail)
	default:
		return fmt.Sprintf("%s answered HTTP %d: %s", host, s, detail)
	}
}

// hintToFold: the model decides what stays in its context, but one that never looks at the meter runs into the end
// of it. So it is told once each time the context grows past fold_hint_percent of the window: again only after it was
// brought below.
func (a *Agent) hintToFold(before, now float64) {
	window := jnum(a.cfg, "context_window", 0)
	mark := window * jnum(a.cfg, "fold_hint_percent", 50) / 100
	wanted := a.cfg.get("status_line") // folding cuts at status lines
	if mark <= 0 || before >= mark || now < mark || (wanted != nil && !jtruthy(wanted)) {
		return
	}
	room := ""
	if now < window*0.75 {
		room = "; there is still room"
	}
	// said calmly: told only that the run stops when it is full, a model took 22% for nearly full
	a.notes = append(a.notes, fmt.Sprintf("[harness] the context is %.0f%% full%s. If finished turns are no longer "+
		"needed in full, you can fold them into a summary (the context skill says how).", math.Floor(now/window*100),
		room))
}

func (a *Agent) account(reply *Reply) {
	a.metaAdd("input_tokens", reply.input)
	a.metaAdd("cached_tokens", reply.cached)
	a.metaAdd("output_tokens", reply.output)
	a.metaAdd("reasoning_tokens", reply.reasoning)
	a.metaAdd("model_calls", 1)
	a.hintToFold(jnum(a.meta, "last_context_tokens", 0), reply.input)
	a.meta.set("last_context_tokens", reply.input)
	a.meta.set("model_latency_s", math.Round((jnum(a.meta, "model_latency_s", 0)+reply.latencyS)*10)/10)
	f := newObj().set("model", reply.model)
	if requested := a.cfg.get("model"); requested != nil {
		f.set("request_model", jdup(requested))
	}
	status, incomplete := "completed", any(Null)
	if reply.cut {
		status, incomplete = "incomplete", cutDetails()
	}
	f.set("status", status).set("input_tokens", reply.input).set("cached_tokens", reply.cached).
		set("output_tokens", reply.output).set("reasoning_tokens", reply.reasoning).
		set("latency_s", math.Round(reply.latencyS*10)/10).set("incomplete", incomplete)
	a.observe("usage", f)
}

// ---- loop -----------------------------------------------------------------------------------------------------------

// statusLine is the line the model reads after each turn: where it is, and what it has used.
func (a *Agent) statusLine() string {
	window := ""
	if jgetTruthy(a.cfg, "context_window") {
		window = " / " + groupDigits(int64(jnum(a.cfg, "context_window", 0)))
	}
	return fmt.Sprintf("[harness] turn %d | context %s%s tokens | total in %s (cached %s) out %s | %.1f min elapsed",
		a.metaInt("turn"), groupDigits(a.metaInt("last_context_tokens")), window, groupDigits(a.metaInt("input_tokens")),
		groupDigits(a.metaInt("cached_tokens")), groupDigits(a.metaInt("output_tokens")),
		(nowS()-jnum(a.meta, "t0", nowS()))/60)
}

// finish saves where the turn ended with the conversation.
func (a *Agent) finish(status, summary string) error {
	a.meta.set("status", status)
	a.meta.set("finish_summary", summary)
	a.logf("finished: %s after %d turns", status, a.metaInt("turn"))
	return a.saveTranscript(true)
}

// interrupted: the person stopped the turn. Close tool calls left without a result so the transcript stays valid.
func (a *Agent) interrupted() error {
	for _, id := range chatOpenCalls(a.items) {
		s, ok := id.(string)
		a.items = append(a.items, chatToolResult(s, ok, "[interrupted by the user before this finished]"))
	}
	a.notes = append(a.notes, "[harness] the user interrupted your previous turn.")
	gCancel.Store(false)
	return a.saveTranscript(true)
}

// invalidArguments says why a tool call cannot run as given, or "". Streamed tool inputs can arrive truncated or
// mistyped.
func (a *Agent) invalidArguments(name string, args any) (timeout int64, why string) {
	if !isObj(args) {
		return 0, fmt.Sprintf("%s: arguments must be a JSON object; nothing was run", name)
	}
	if name != "bash" {
		return 0, ""
	}
	if !isStr(jobj(args, "command")) {
		return 0, fmt.Sprintf("%s: missing or invalid argument(s) command; nothing was run. Received: %s", name,
			utf8Clip(jsonDump(args, jfASCII), 500))
	}
	return bashTimeout(a.cfg, args)
}

func (a *Agent) contextFull() string {
	window := ""
	if jgetTruthy(a.cfg, "context_window") {
		window = " of " + groupDigits(int64(jnum(a.cfg, "context_window", 0)))
	}
	return fmt.Sprintf("the context no longer fits the model's window%s tokens (last request: %s tokens before this "+
		"turn)", window, groupDigits(a.metaInt("last_context_tokens")))
}

// turnEnd is how a turn ended; nil stands for "the person stopped it".
type turnEnd struct {
	status, summary string
}

// unsaved: a state that could not be kept ends the turn: nothing more is sent or run on top of it, and a command is
// never run again to make up for a lost result.
func (a *Agent) unsaved(ran bool) *turnEnd {
	if ran {
		return &turnEnd{"error", a.ioError + ". The command ran, but its result could not be saved; it is not run " +
			"again, and nothing more was sent or run"}
	}
	return &turnEnd{"error", a.ioError + ". Nothing more was sent or run"}
}

// exitStatusOf is the one place that says how each way a turn ends is reported to the shell: finished 0, error 1, a
// limit 2 (the task is not finished but a rerun or a bigger limit may finish it), interrupted 130.
func exitStatusOf(status string) int {
	switch status {
	case "", "interrupted":
		return exitInterrupted
	case "done":
		return exitDone
	case "stopped_max_turns", "context_full":
		return exitLimit
	}
	return exitError
}

func (a *Agent) addNote(what, body string, limit int) {
	a.appendNote(fmt.Sprintf("[harness] %s Error: %s", what, utf8Clip(body, limit)))
}

// takeBackEdit: the server refused the edited transcript: the last accepted one (restored) replaces the edited
// items, and what was added after them stays, in order, before the note.
func (a *Agent) takeBackEdit(restored []any, e *ModelError) {
	if edited := a.editedItems(); edited >= 0 && edited < len(a.items) {
		restored = append(restored, a.items[edited:]...)
	}
	a.items = restored
	a.editedPending = false
	a.appendNote(fmt.Sprintf("[harness] the API rejected your edited transcript (HTTP %d); the last accepted "+
		"transcript was restored. Error: %s", e.status, utf8Clip(e.body, 1500)))
}

// acceptEdit: the server accepted the edited transcript as it was sent, so a later edit it refuses goes back to this
// one.
func (a *Agent) acceptEdit() error {
	err := a.saveLastGood([]byte(a.transcriptText()))
	a.editedPending = false
	if err != nil {
		return a.ioFailed(err)
	}
	return nil
}

func imageRefusal(e *ModelError) bool {
	asked := e.status == 400 || e.status == 422
	return (asked && (hasWord(e.body, "image") || hasWord(e.body, "vision") || hasWord(e.body, "multimodal") ||
		imageInputError(e.body))) || (e.status == 200 && imageInputError(e.body))
}

// afterFailure handles a model call that failed for good. Either the conversation is repaired, saved, and the model
// is called again (nil), or the turn ends. Transport retries are not decided here: callModel made them.
func (a *Agent) afterFailure(e *ModelError) *turnEnd {
	lastGoodPath := pathJoin(a.h, lastGood)
	var restored []any
	restoredOK := false
	refusedEdit := a.editedPending && e.rejectsTranscriptEdit() && isFile(lastGoodPath)
	if refusedEdit && !(e.status == 400 && (hasWord(e.body, "effort") || hasWord(e.body, "reasoning_effort"))) &&
		!e.overflow() {
		restored, restoredOK = transcriptLoad(lastGoodPath)
	}
	switch {
	case e.status == 400 && (hasWord(e.body, "effort") || hasWord(e.body, "reasoning_effort")):
		// An effort validation error cannot be repaired by rewriting the conversation.
		return &turnEnd{"error", a.failureText(e)}
	case e.overflow():
		return &turnEnd{"context_full", a.contextFull()}
	case refusedEdit && !restoredOK:
		// saying it was restored when it was not would leave the model working from a false premise
		return &turnEnd{"error", fmt.Sprintf("%s The last transcript the server accepted (%s) could not be read, so "+
			"nothing was restored.", a.failureText(e), lastGoodPath)}
	case refusedEdit:
		a.takeBackEdit(restored, e)
	case e.status == 400 && reSearch(unpaired, e.body):
		repaired, err := a.repairToolPairs()
		if err != nil {
			return a.unsaved(false)
		}
		if repaired > 0 {
			return nil // repairToolPairs saved it
		}
		return a.afterUnrepaired(e)
	default:
		return a.afterUnrepaired(e)
	}
	if a.saveTranscript(true) != nil {
		return a.unsaved(false)
	}
	return nil
}

// afterUnrepaired: what an attachment or earlier reasoning the server refuses takes out of the conversation; when it
// is neither, the turn ends with the failure.
func (a *Agent) afterUnrepaired(e *ModelError) *turnEnd {
	switch {
	case imageRefusal(e) && chatStripImages(a.items) > 0:
		// A rejected image part poisons every later request: drop the attachments and keep going.
		if e.status == 400 || e.status == 422 {
			a.addNote(fmt.Sprintf("the API rejected an attached image (HTTP %d), so every image attached so far was "+
				"removed from your transcript. Inspect such files with bash before viewing them.", e.status), e.body, 1000)
		}
	case e.status == 400 && reSearch("reasoning|encrypted|thinking|signature|thought", e.body) &&
		chatStripReasoning(a.items) > 0:
		a.addNote("the API rejected earlier reasoning items (HTTP 400), so they were removed from your transcript.",
			e.body, 1000)
	default:
		return &turnEnd{"error", a.failureText(e)}
	}
	if a.saveTranscript(true) != nil {
		return a.unsaved(false)
	}
	return nil
}

const (
	callsRan     = 0
	callsStopped = -1 // the person stopped it
	callsUnsaved = -2 // a result could not be saved
)

// runCalls runs the calls of one reply in order, each result saved before the next starts. ran: a command ran before
// the save that failed.
func (a *Agent) runCalls(calls []any) (rc int, ran bool) {
	for i, call := range calls {
		k := i + 1
		if gCancel.Load() {
			return callsStopped, false
		}
		fn := jobj(call, "function")
		name := jstr(fn, "name")
		if name == "" {
			name = "(no name)"
		}
		raw := jstr(fn, "arguments")
		if raw == "" {
			raw = "{}"
		}
		// trailing text after the object is an error the model must see, not something quietly dropped
		args, err := jsonStrict(raw)
		result, timeout := "", int64(0)
		if err != nil {
			result = fmt.Sprintf("%s: arguments are not valid JSON (%s)", name, jsonError(raw))
			args = newObj()
		} else {
			timeout, result = a.invalidArguments(name, args)
		}
		a.metaAdd("tool_calls", 1)
		bash := name == "bash"
		runs := bash && result == ""
		// where the command's output is being written, for a display to show it as it comes
		var output any = Null
		if runs {
			output = toolOutputPath(a, k)
		}
		a.observe("tool_start", newObj().set("name", name).set("args", jdup(args)).set("output", output))
		if runs {
			stopped := false
			if result, stopped = toolBash(a, args, timeout, k); stopped {
				return callsStopped, false
			}
		} else if result == "" {
			result = "unknown tool " + name
		}
		id, hasID := jstrOk(call, "id")
		a.items = append(a.items, chatToolResult(id, hasID, result))
		a.observe("tool_result", newObj().set("name", name).set("args", args).set("result", result))
		a.loadTranscriptIfEdited("mid-turn") // edited by the command: keep the edit
		if a.saveMeta() != nil {             // the rest of the batch does not run
			return callsUnsaved, runs
		}
	}
	return callsRan, false
}

// emptyReply: a completed request can still contain no answer. Retried without adding empty assistant turns or extra
// notes to the context; usage keeps every attempt. Returns how the turn ends, or nil to call again; stopped when the
// person stopped it while waiting.
func (a *Agent) emptyReply(count int) (end *turnEnd, stopped bool) {
	if a.saveMeta() != nil {
		return a.unsaved(false), false
	}
	if count >= 3 {
		return &turnEnd{"error", "the model returned no assistant text or tool calls in 3 consecutive responses; no " +
			"final answer was received"}, false
	}
	a.logf("model returned no assistant text or tool calls; retrying in %gs (%d/2)", retryDelayS, count)
	a.observe("retry", newObj().set("reason", "the model sent an empty reply").set("status", Null).
		set("wait_s", retryDelayS).set("attempt", float64(count)).set("max_retries", 2.0).set("layer", "empty"))
	return nil, !cancellableSleep(retryDelayS)
}

// runTurn calls the model and runs its tools until the turn ends: check the limit, take up edits, call the model,
// handle a failure or an empty reply, run the calls, save, and finish or go round again. nil when the person stopped
// the turn.
func (a *Agent) runTurn() *turnEnd {
	startTurn := a.metaInt("turn")
	emptyReplies := 0
	for {
		maxTurns := 1e9
		if jgetTruthy(a.cfg, "max_turns") {
			maxTurns = jnum(a.cfg, "max_turns", 0)
		}
		if float64(a.metaInt("turn")-startTurn) >= math.Floor(maxTurns) {
			return &turnEnd{"stopped_max_turns", fmt.Sprintf("max_turns=%s reached", jsonDump(a.cfg.get("max_turns"), 0))}
		}
		if gCancel.Load() {
			return nil
		}
		a.loadTranscriptIfEdited("before the call")
		a.flushNotes()
		a.metaAdd("turn", 1)
		if a.saveMeta() != nil {
			return a.unsaved(false)
		}
		answer, failure := a.callModel()
		if failure != nil {
			if end := a.afterFailure(failure); end != nil {
				return end
			}
			continue
		}
		if answer == nil {
			return nil
		}
		if a.editedPending && a.acceptEdit() != nil {
			return a.unsaved(false)
		}
		a.account(answer)
		msg := asObj(answer.message)
		if msg == nil {
			msg = newObj().set("role", "assistant").set("content", "")
		}
		calls := jeach(jdup(msg.get("tool_calls")))
		reply := chatText(msg.get("content"))
		if len(calls) == 0 && strStrip(reply) == "" && !answer.cut {
			emptyReplies++
			end, stopped := a.emptyReply(emptyReplies)
			if end != nil || stopped {
				return end
			}
			continue
		}
		emptyReplies = 0
		a.items = append(a.items, msg)
		if answer.cut {
			a.notes = append(a.notes, "[harness] the model response was cut off: "+jsonDump(cutDetails(), jfASCII))
		}
		if reply != "" {
			a.observe("assistant", newObj().set("text", reply))
		}
		// the calls are on disk before any of them runs
		rc, ran := callsRan, false
		if len(calls) > 0 && a.saveMeta() != nil {
			rc = callsUnsaved
		} else {
			rc, ran = a.runCalls(calls)
		}
		if rc == callsStopped {
			return nil
		}
		if rc == callsUnsaved {
			return a.unsaved(ran)
		}
		a.loadTranscriptIfEdited("mid-turn") // edited through bash during this turn: keep the edit
		a.flushNotes()                       // so transcript.json is exactly what the next call sends
		line := a.statusLine()
		if wanted := a.cfg.get("status_line"); wanted == nil || jtruthy(wanted) {
			a.appendNote(line)
		}
		saved := a.saveTranscript(true)
		a.logf("%s | %d tool calls | %d items", line[10:], len(calls), len(a.items))
		if saved != nil {
			return a.unsaved(false)
		}
		// A reply cut off by the output limit is not the model's decision to stop: it gets another call.
		if len(calls) == 0 && !answer.cut {
			return &turnEnd{"done", reply}
		}
	}
}

func (a *Agent) setTitle(title string) error {
	a.meta.set("title", title)
	return a.saveMeta()
}

// submit is the one way a message reaches the model, for both front ends: on an open session, text becomes the next
// message (after the context block, when it is the first) and the turn runs until the model replies or something
// stops it.
func (a *Agent) submit(text string) Outcome {
	var end *turnEnd
	if !gCancel.Load() {
		first := len(a.items) == 0
		// a new session's first item is the task; notes come after it, with the call
		if !first {
			a.loadTranscriptIfEdited("between turns") // e.g. edited by the person with /edit
			a.flushNotes()
		}
		context := ""
		if first && a.withContext {
			where := "."
			if dir, ok := jstrOk(a.cfg, "workdir"); ok {
				where = dir
			}
			trusted, isBool := a.cfg.get("project_instructions").(bool)
			context = contextBlock(where, trusted || !isBool)
		}
		a.items = append(a.items, chatUser(context+text))
		a.meta.set("status", "running")
		a.meta.set("asked", nowS())
		a.logf("turn %d: model=%s, %d items", a.metaInt("turn")+1, jstr(a.cfg, "model"), len(a.items))
		if a.saveTranscript(true) != nil {
			end = a.unsaved(false)
		} else {
			end = a.runTurn()
		}
	}
	if end == nil {
		if a.interrupted() == nil {
			end = &turnEnd{"interrupted", "interrupted by the user"}
		} else {
			end = a.unsaved(false)
		}
	}
	if a.finish(end.status, end.summary) != nil && end.status != "error" {
		// the outcome is what was kept, not what the turn reached
		end = a.unsaved(false)
	}
	return Outcome{end.status, end.summary, exitStatusOf(end.status)}
}
