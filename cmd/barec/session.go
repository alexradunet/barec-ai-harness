// Sessions on disk, and the context the first message carries (environment, AGENTS.md, skills).
//
// A session is a directory under the vault's sessions/<host>/, or without a vault the state folder's sessions/, see
// docs/sessions.md. A machine writes only into its own folder; another machine's sessions it lists, and carries on in
// copies of its own. A session holds:
//
//	lock              held by the one process that has the session open, for as long as it does
//	config.json       its settings
//	state.json        where it was left: identity, title, counters, status and the transcript's hash
//	transcript.json   the conversation, which the model and the person may edit
//	log/              the last transcript the server accepted, and the full output of each command
package main

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	barec "github.com/alexradunet/barec-ai-harness"
	"golang.org/x/sys/unix"
)

// interactiveNote is appended to the system prompt in interactive sessions only; headless runs use prompt.md
// unchanged.
const interactiveNote = "\nThis is an interactive session with a person. A reply without a tool call ends your turn " +
	"and is shown to them; their next message continues the session.\n"

var projectFileNames = []string{"AGENTS.md", "CLAUDE.md"} // per directory, the first there

const (
	lockFile  = "lock"
	stateFile = "state.json"
	lastGood  = "log/transcript.last_good.json"
)

// Exit statuses of a headless run (docs/usage.md).
const (
	exitDone        = 0
	exitError       = 1
	exitLimit       = 2
	exitUsage       = 64
	exitBusy        = 75
	exitInterrupted = 130
)

// codeError is an error with the exit status it ends barec with.
type codeError struct {
	code int
	text string
}

func (e *codeError) Error() string {
	return e.text
}

// codeOf is the exit status err carries, exitError when it carries none.
func codeOf(err error) int {
	var ce *codeError
	if errors.As(err, &ce) {
		return ce.code
	}
	return exitError
}

// newConfig is the config.json a session started in cwd now would get: the defaults that differ per session, the
// person's settings, the overrides of the command line.
func newConfig(cwd string, interactive bool, overrides *Obj) *Obj {
	user := loadSettings()
	c := defaultConfig()
	c.set("workdir", cwd)
	c.set("model", Null) // unless the person set one, asked of the server below
	for _, s := range settings {
		if v := user.get(s.key); s.user && v != nil {
			c.set(s.key, jdup(v))
		}
	}
	if interactive {
		c.set("max_turns", Null) // no turn cap: the person can interrupt any time
	}
	for _, field := range overrides.members() {
		c.set(field.key, jdup(field.val))
	}
	if !jgetTruthy(c, "model") {
		// Ask the server which model to use once, when the session starts.
		model := ""
		if base, ok := jstrOk(c, "api_base"); ok {
			key, _ := configAPIKey(c)
			model = probeFirstModel(base, key)
		}
		if model == "" {
			model = "default"
		}
		c.set("model", model)
	}
	// A window smaller than the default limit (in characters, ~4 per token) would fill with one command's output.
	// Decided here, into the session's config, so a resumed session behaves as it started; a set value wins.
	window := jnum(c, "context_window", 0)
	if user.get("tool_output_max_chars") == nil && overrides.get("tool_output_max_chars") == nil && window > 0 &&
		window < jnum(c, "tool_output_max_chars", 0) {
		c.set("tool_output_max_chars", window)
	}
	return c
}

// ---- the folder: lock, state, transcript ----------------------------------------------------------------------------

// sessionLock: the lock is a file of its own that is never replaced: a lock on a file that a rename swaps out would
// lock nothing. The error carries exitBusy or exitError.
func sessionLock(dir string) (*os.File, error) {
	path := pathJoin(dir, lockFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, &codeError{exitError, fmt.Sprintf("cannot open %s: %s", path, strerror(err))}
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &codeError{exitBusy, fmt.Sprintf("session %s is open in another barec; close it there first",
				pathBase(dir))}
		}
		return nil, &codeError{exitError, fmt.Sprintf("cannot lock %s: %s", path, strerror(err))}
	}
	return f, nil
}

func sessionUnlock(lock **os.File) {
	if *lock == nil {
		return
	}
	syscall.Flock(int((*lock).Fd()), syscall.LOCK_UN)
	(*lock).Close()
	*lock = nil
}

// sessionUnsupported says whether dir can be opened, and if not, why: an earlier barec kept its state in a journal
// this one does not read.
func sessionUnsupported(dir string) string {
	if isFile(pathJoin(dir, stateFile)) {
		return ""
	}
	if isFile(pathJoin(dir, "journal.jsonl")) {
		return fmt.Sprintf("session %s was written by an earlier barec (it has journal.jsonl and no %s); this version "+
			"cannot open it, and leaves its folder as it is", pathBase(dir), stateFile)
	}
	return fmt.Sprintf("%s is not a barec session (it has no %s)", dir, stateFile)
}

func stateLoad(dir string) (*Obj, error) {
	path := pathJoin(dir, stateFile)
	raw, err := readFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %s", path, strerror(err))
	}
	data, err := jsonStrict(string(raw))
	if err != nil || !isObj(data) || strings.IndexByte(string(raw), 0) >= 0 {
		return nil, fmt.Errorf("%s is damaged: it is not a JSON object", path)
	}
	return asObj(data), nil
}

func stateSave(dir string, state *Obj) error {
	path := pathJoin(dir, stateFile)
	if err := jsonSave(path, state, jfIndent); err != nil {
		return fmt.Errorf("cannot write %s: %s", path, strerror(err))
	}
	return nil
}

// sessionIdentity is what a new session holds before its first turn: where and how it was started.
func sessionIdentity(cwd string, interactive, project bool) *Obj {
	return newObj().set("session_id", randomHex(32)).set("cwd", cwd).
		set("created", time.Now().Format("2006-01-02T15:04:05-0700")).
		set("interactive", interactive).set("project", project)
}

// transcriptParse is the one reader of a transcript, for opening, edits, forks and fold: {"items": [...]} or a bare
// list of message objects, and nothing after it. Otherwise why says, in the words the model and the person are
// shown, what is wrong.
func transcriptParse(raw []byte) (items []any, why string) {
	text := string(raw)
	if strings.IndexByte(text, 0) >= 0 {
		return nil, "it contains a NUL byte"
	}
	data, err := jsonStrict(text)
	if err != nil {
		return nil, jsonError(text)
	}
	if isObj(data) && jobj(data, "items") == nil {
		return nil, "it has no \"items\" list"
	}
	items, ok := transcriptItems(data)
	for _, it := range items {
		_, role := jstrOk(it, "role")
		ok = ok && isObj(it) && role
	}
	if !ok {
		return nil, "expected {\"items\": [ {...}, ... ]}"
	}
	return items, ""
}

// transcriptItems is the item list of a parsed transcript.
func transcriptItems(data any) ([]any, bool) {
	if arr, ok := data.([]any); ok {
		return arr, true
	}
	arr, ok := jobj(data, "items").([]any)
	return arr, ok
}

// transcriptLoad is the items of the file; ok is false when it is unreadable or not a transcript.
func transcriptLoad(path string) (items []any, ok bool) {
	raw, err := readFile(path)
	if err != nil {
		return nil, false
	}
	items, why := transcriptParse(raw)
	return items, why == ""
}

// ---- making one -----------------------------------------------------------------------------------------------------

// newFolder: a session is built in a folder that lists and lookups skip, and renamed to its name only once every file
// it needs is written: a failure leaves no half-made session behind.
func newFolder() (tmp, sid string, err error) {
	sid = fmt.Sprintf("%s-%s", time.Now().Format("20060102-150405"), randomHex(6))
	root := sessionsDir()
	if err := mkdirP(root, 0o777); err != nil {
		return "", sid, fmt.Errorf("cannot write %s: %s", root, strerror(err))
	}
	tmp = fmt.Sprintf("%s/.new-%s", root, sid)
	if err := os.Mkdir(tmp, 0o777); err != nil {
		return "", sid, fmt.Errorf("cannot write %s: %s", tmp, strerror(err))
	}
	return tmp, sid, nil
}

func writeBytes(dir, name string, data []byte) error {
	path := pathJoin(dir, name)
	err := mkdirP(pathDir(path), 0o777)
	if err == nil {
		err = writeFileAtomic(path, data)
	}
	if err != nil {
		return fmt.Errorf("cannot write %s: %s", path, strerror(err))
	}
	return nil
}

// publish renames tmp to its session name; the session's path, or an error after removing tmp.
func publish(tmp, sid string) (string, error) {
	d := pathJoin(sessionsDir(), sid)
	lock := pathJoin(tmp, lockFile)
	f, err := os.OpenFile(lock, os.O_CREATE|os.O_WRONLY, 0o666)
	if err == nil {
		err = f.Close()
	}
	if err != nil {
		err = fmt.Errorf("cannot write %s: %s", lock, strerror(err))
	} else if err = os.Rename(tmp, d); err != nil {
		err = fmt.Errorf("cannot write %s: %s", d, strerror(err))
	}
	if err != nil {
		rmRf(tmp)
		return "", err
	}
	return d, nil
}

// sessionCreate makes a new session, published only once complete.
func sessionCreate(cwd string, interactive bool, overrides *Obj, project bool) (string, error) {
	tmp, sid, err := newFolder()
	if err != nil {
		return "", err
	}
	config := newConfig(cwd, interactive, overrides)
	// Decided once, when the session starts: a folder the person has not said they trust keeps its AGENTS.md and
	// project skills out of the context, wherever the session was started from.
	if !project {
		config.set("project_instructions", false)
	} else if config.get("project_instructions") == nil {
		config.set("project_instructions", trustLevel(cwd) == 1)
	}
	state := sessionIdentity(cwd, interactive, project)
	if !jgetTruthy(config, "api_base") {
		err = errors.New(noServer)
	}
	if err == nil {
		err = writeBytes(tmp, "config.json", []byte(jsonDump(config, jfIndent)+"\n"))
	}
	if err == nil {
		err = stateSave(tmp, state)
	}
	if err != nil {
		rmRf(tmp)
		return "", err
	}
	return publish(tmp, sid)
}

// copyIn copies dir's file name into tmp, when dir has it.
func copyIn(dir, tmp, name string) error {
	from := pathJoin(dir, name)
	if !isFile(from) {
		return nil
	}
	raw, err := readFile(from)
	if err != nil {
		return fmt.Errorf("cannot read %s: %s", from, strerror(err))
	}
	return writeBytes(tmp, name, raw)
}

// sessionForeign reports whether dir is another machine's session, in its folder of the vault's sessions/: one this
// machine only reads.
func sessionForeign(dir string) bool {
	return pathDir(dir) != sessionsDir() && isDir(dir)
}

// copyState is the state a copy of dir starts from: dir's, with an identity of its own. A branch is a conversation of
// its own, "(branch)" in its title; otherwise the copy carries on another machine's session and says which.
func copyState(state *Obj, dir string, branch bool) {
	own := sessionIdentity(jstr(state, "cwd"), false, false)
	if branch {
		state.del("continues")
	} else {
		state.set("continues", pathBase(dir)) // its folder's name, as lists and --resume know it
	}
	state.set("session_id", own.get("session_id"))
	state.set("created", own.get("created"))
	state.set("status", "idle")
	state.set("finish_summary", Null)
	if !branch {
		return
	}
	base := ""
	if jgetTruthy(state, "title") {
		base = jstr(state, "title")
	}
	if base == "" {
		base = firstUserText(dir)
	}
	if base == "" {
		base = "Untitled"
	}
	if !strings.HasSuffix(base, "(branch)") {
		base += " (branch)"
	}
	state.set("title", base)
}

// copySession makes a new session in this machine's folder holding dir's conversation, settings, counters and
// recovery copy. The full outputs of earlier commands are not copied: the transcript keeps pointing at dir's. held is
// dir's lock when the caller has it open, else it is taken here; another machine's session is not locked, as a lock
// there would keep out no one but this machine, and it is only read.
func copySession(dir string, held bool, branch bool) (string, error) {
	if why := sessionUnsupported(dir); why != "" {
		return "", errors.New(why)
	}
	if !held && !sessionForeign(dir) {
		lock, err := sessionLock(dir)
		if err != nil {
			return "", err
		}
		defer sessionUnlock(&lock)
	}
	state, err := stateLoad(dir)
	if err != nil {
		return "", err
	}
	path := pathJoin(dir, "transcript.json")
	var raw []byte
	if isFile(path) {
		if raw, err = readFile(path); err != nil {
			return "", fmt.Errorf("cannot read %s: %s", path, strerror(err))
		}
		if _, why := transcriptParse(raw); why != "" {
			return "", fmt.Errorf("%s cannot be read (%s)", path, why)
		}
	}
	tmp, sid, err := newFolder()
	if err != nil {
		return "", err
	}
	copyState(state, dir, branch)
	err = copyIn(dir, tmp, "config.json")
	if err == nil && raw != nil {
		err = writeBytes(tmp, "transcript.json", raw)
	}
	if err == nil {
		err = copyIn(dir, tmp, lastGood)
	}
	if err == nil {
		err = stateSave(tmp, state)
	}
	if err != nil {
		rmRf(tmp)
		return "", err
	}
	return publish(tmp, sid)
}

// sessionFork is a copy of dir as a new session; held says the caller holds dir's lock.
func sessionFork(dir string, held bool) (string, error) {
	return copySession(dir, held, true)
}

// ---- finding and listing --------------------------------------------------------------------------------------------

// clipTitle: a first line too long to be a title, ended at a word with an ellipsis: cut mid-word, it reads as a
// fault.
func clipTitle(line string) string {
	const limit = 80
	if utf8Len(line) <= limit {
		return line
	}
	cut := utf8Clip(line, limit-1)
	// text without spaces (Chinese, a path) is cut where it is
	if space := strings.LastIndexByte(cut, ' '); space >= 0 && utf8Len(cut)-utf8Len(cut[space:]) > limit/2 {
		cut = cut[:space]
	}
	return strings.TrimRight(cut, " ,;:-") + "…"
}

// firstUserText is the person's first words in the session, without the context block that precedes them.
func firstUserText(dir string) string {
	items, _ := transcriptLoad(pathJoin(dir, "transcript.json"))
	for _, it := range items {
		if jstr(it, "role") != "user" {
			continue
		}
		text := chatText(jobj(it, "content"))
		if at := strings.LastIndex(text, "</context>"); at >= 0 {
			text = text[at+len("</context>"):]
		}
		body := strStrip(text)
		if end := strings.IndexAny(body, "\r\n"); end >= 0 {
			body = body[:end]
		}
		return clipTitle(body)
	}
	return ""
}

// SessionInfo is what a session's state says about it.
type SessionInfo struct {
	id, path, cwd, title, created  string
	host                           string // in a list: the machine whose folder it is in; "" for this one
	interactive, hasProject        bool
	turns, modelCalls, inputTokens int64
	updated, asked                 float64
	meta                           *Obj
}

// readInfo is what a session's state says, read without its lock: a list must not wait for, or disturb, a session
// that is open. The title falls back to the transcript's first message, which means parsing the whole transcript:
// done only when the title will be shown.
func readInfo(dir string, titled bool) (*SessionInfo, bool) {
	path := pathJoin(dir, stateFile)
	if !isFile(path) {
		return nil, false
	}
	meta, err := stateLoad(dir)
	if err != nil {
		return nil, false
	}
	out := &SessionInfo{id: pathBase(dir), path: dir, cwd: jstr(meta, "cwd"), created: jstr(meta, "created"), meta: meta}
	out.interactive = jgetTruthy(meta, "interactive")
	// whether the folder it ran in was a project the person chose to work in
	out.hasProject = meta.get("project") == nil || jgetTruthy(meta, "project")
	out.turns = int64(jnum(meta, "turn", 0))
	out.modelCalls = int64(jnum(meta, "model_calls", 0))
	out.inputTokens = int64(jnum(meta, "input_tokens", 0))
	out.updated = fileMtime(path)
	// when the person last sent a message: what lists are ordered by, so a session does not move while it works
	if out.asked = jnum(meta, "asked", 0); out.asked == 0 {
		out.asked = out.updated
	}
	if jgetTruthy(meta, "title") {
		out.title = jstr(meta, "title")
	}
	if out.title == "" && titled {
		out.title = firstUserText(dir)
	}
	return out, true
}

func sessionInfo(dir string) (*SessionInfo, bool) {
	return readInfo(dir, true)
}

// sessionFolders is the folders that hold sessions: this machine's first, then, in a vault, every other machine's.
func sessionFolders() []string {
	own, root := sessionsDir(), sessionsRoot()
	out := []string{own}
	if root == "" {
		return out
	}
	hosts, _ := listDir(root)
	for _, host := range hosts {
		d := pathJoin(root, host)
		if host[0] != '.' && d != own && isDir(d) {
			out = append(out, d)
		}
	}
	return out
}

type found struct {
	cwd             string // with anyCwd false: only this folder's
	anyCwd          bool
	interactiveOnly bool
	titled          bool
	v               []*SessionInfo
}

// listFolder adds the sessions of one machine's folder (host "" for this machine's) that f asks for.
func listFolder(root, host string, f *found) {
	names, _ := listDir(root)
	for _, name := range names {
		if name[0] == '.' { // one being made
			continue
		}
		d := pathJoin(root, name)
		if !isDir(d) {
			continue
		}
		s, ok := readInfo(d, false)
		if !ok || s.turns <= 0 || (!f.anyCwd && s.cwd != f.cwd) || (!s.interactive && f.interactiveOnly) {
			continue
		}
		if f.titled && s.title == "" {
			s.title = firstUserText(d)
		}
		s.host = host
		f.v = append(f.v, s)
	}
}

// carriesOn reports whether copy carries on orig, another machine's session, and orig has had no message since it was
// copied: then the copy is where the conversation is, and orig need not be listed or copied again.
func carriesOn(copy, orig *SessionInfo) bool {
	from, ok := jstrOk(copy.meta, "continues")
	return ok && from == orig.id && copy.asked >= orig.asked
}

// dropCarriedOn leaves out the sessions of other machines that a session listed carries on.
func dropCarriedOn(f *found) {
	kept := f.v[:0:0]
	for _, s := range f.v {
		carried := false
		for _, other := range f.v {
			carried = carried || (s.host != "" && carriesOn(other, s))
		}
		if !carried {
			kept = append(kept, s)
		}
	}
	f.v = kept
}

func listSessions(cwd string, anyCwd, interactiveOnly, titled bool) []*SessionInfo {
	f := &found{cwd: cwd, anyCwd: anyCwd, interactiveOnly: interactiveOnly, titled: titled}
	for i, folder := range sessionFolders() {
		host := ""
		if i > 0 {
			host = pathBase(folder)
		}
		listFolder(folder, host, f)
	}
	dropCarriedOn(f)
	sort.SliceStable(f.v, func(i, j int) bool { return f.v[i].asked > f.v[j].asked })
	return f.v
}

// sessionList is the sessions with a turn, newest first; anyCwd: every folder's.
func sessionList(cwd string, anyCwd, interactiveOnly bool) []*SessionInfo {
	return listSessions(cwd, anyCwd, interactiveOnly, true)
}

// sessionLatest is the newest session that ran in cwd (any folder with anyCwd), or "".
func sessionLatest(cwd string, anyCwd, interactiveOnly bool) string {
	if rows := listSessions(cwd, anyCwd, interactiveOnly, false); len(rows) > 0 {
		return rows[0].path
	}
	return ""
}

// sessionPick opens the session --resume ID, or --resume / -c ("latest here"), asks for. dir stays "" when a new one
// is to be started. ok is false after printing the error when ID matches no single session; see ends that message.
func sessionPick(cwd string, interactiveOnly, cont bool, resume, see string) (dir string, ok bool) {
	if resume != "" {
		if dir = sessionFind(resume); dir == "" {
			fmt.Fprintf(os.Stderr, "No single session matches '%s'%s.\n", resume, see)
			return "", false
		}
		return dir, true
	}
	if cont {
		if dir = sessionLatest(cwd, false, interactiveOnly); dir == "" {
			fmt.Fprint(os.Stderr, "No earlier session in this directory; starting a new one.\n")
		}
	}
	return dir, true
}

// sessionFind is the one session whose name starts with prefix, or "".
func sessionFind(prefix string) string {
	found, matches := "", 0
	for _, folder := range sessionFolders() {
		names, _ := listDir(folder)
		for _, name := range names {
			if name[0] == '.' || !strings.HasPrefix(name, prefix) {
				continue
			}
			if d := pathJoin(folder, name); isDir(d) {
				matches++
				found = d
			}
		}
	}
	if matches != 1 {
		return ""
	}
	return found
}

// carriedOnHere is the session of this machine that carries on dir, another machine's, or "".
func carriedOnHere(dir string) string {
	orig, ok := readInfo(dir, false)
	if !ok {
		return ""
	}
	f := &found{anyCwd: true}
	listFolder(sessionsDir(), "", f)
	var best *SessionInfo
	for _, s := range f.v {
		if carriesOn(s, orig) && (best == nil || s.asked > best.asked) {
			best = s
		}
	}
	if best == nil {
		return ""
	}
	return best.path
}

// sessionAdopt is the session to open for dir: dir itself when it is this machine's; else this machine's copy that
// carries it on, made now unless one is there already.
func sessionAdopt(dir string) (string, error) {
	if !sessionForeign(dir) {
		return dir, nil
	}
	if here := carriedOnHere(dir); here != "" {
		return here, nil
	}
	return copySession(dir, false, false)
}

// ---- context for the first message ----------------------------------------------------------------------------------

func under(root, dir string) bool {
	return root == dir || (strings.HasPrefix(dir, root) && (dir[len(root)] == '/' || strings.HasSuffix(root, "/")))
}

// projectFiles is AGENTS.md (or CLAUDE.md) from the repository root down to cwd, outermost first.
func projectFiles(cwd string) []string {
	root, here := projectRoot(cwd)
	dirs := []string{here}
	for p := pathDir(here); under(root, p) && p != dirs[len(dirs)-1]; p = pathDir(p) {
		dirs = append(dirs, p)
	}
	var out []string
	for i := len(dirs) - 1; i >= 0; i-- {
		for _, name := range projectFileNames {
			if f := pathJoin(dirs[i], name); isFile(f) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

func unameFields() (sysname, release, machine string) {
	var u unix.Utsname
	if unix.Uname(&u) != nil {
		return "unknown", "", ""
	}
	return unix.ByteSliceToString(u.Sysname[:]), unix.ByteSliceToString(u.Release[:]),
		unix.ByteSliceToString(u.Machine[:])
}

func environment(cwd string) string {
	sysname, release, machine := unameFields()
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "sh"
	}
	var b strings.Builder
	if sysname == "Darwin" {
		_, version, _ := runCapture([]string{"sw_vers", "-productVersion"}, runOpts{})
		fmt.Fprintf(&b, "cwd: %s\nos: macOS %s (%s)\n", cwd, strStrip(version), machine)
	} else {
		fmt.Fprintf(&b, "cwd: %s\nos: %s %s (%s)\n", cwd, sysname, release, machine)
	}
	fmt.Fprintf(&b, "shell: %s (commands run in bash -lc)\ndate: %s", pathBase(shell), time.Now().Format("2006-01-02"))
	if root := gitRoot(cwd); root != "" {
		fmt.Fprintf(&b, "\ngit repository: %s", root)
	}
	return b.String()
}

func readText(path string) (string, bool) {
	raw, err := readFile(path)
	if err != nil {
		return "", false
	}
	return utf8Clean(raw), true
}

func collapseSpaces(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r < 0x80 && strings.ContainsRune(spaces, r) }),
		" ")
}

// frontMatter is the `key: value` lines between the two `---` lines that open a SKILL.md; a value may be quoted, or
// run over indented lines after `>` or `|`. Nothing else of YAML is read.
func frontMatter(text string) map[string]string {
	out := map[string]string{}
	text = strings.TrimPrefix(text, "\xEF\xBB\xBF") // a byte order mark some editors write
	key := ""
	for n, line := range strings.Split(text, "\n") {
		bare := strStrip(line)
		if n == 0 {
			if bare != "---" {
				break
			}
			continue
		}
		if bare == "---" {
			break
		}
		if key != "" && line != "" && (line[0] == ' ' || line[0] == '\t') {
			out[key] = strStrip(out[key] + " " + bare)
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		name, value = strStrip(name), strStrip(value)
		if !ok || name == "" || name[0] == '#' {
			continue
		}
		key = name
		switch value {
		case ">", "|", ">-", "|-":
			value = ""
		default:
			value = strings.Trim(value, `"'`)
		}
		out[key] = value
	}
	return out
}

// Skill is one SKILL.md.
type Skill struct {
	name, description, path string
	modelInvocation         bool
	builtin                 bool // compiled into the binary, not replaced by a file of the same name
}

// skillDirs is where skills are looked for: the person's own, then (in a folder they trust) the repository's and
// cwd's.
func skillDirs(cwd string, project bool) []string {
	out := []string{pathJoin(vaultDir(), "skills")}
	if !project {
		return out
	}
	root, here := projectRoot(cwd)
	for i, base := range []string{root, here} {
		if i > 0 && root == here {
			break
		}
		out = append(out, pathJoin(base, ".agents/skills"), pathJoin(base, ".barec/skills"))
	}
	return out
}

// skillAdd reads one SKILL.md into the list under its name; a later one of the same name replaces an earlier one.
func skillAdd(found []Skill, path, dirname, raw string, builtin bool) []Skill {
	meta := frontMatter(utf8Clip(raw, 8000))
	name := meta["name"]
	if name == "" {
		name = dirname
	}
	off := strLower(meta["disable-model-invocation"])
	s := Skill{name, utf8Clip(collapseSpaces(meta["description"]), 500), path,
		off != "true" && off != "yes" && off != "1", builtin}
	for i := range found {
		if found[i].name == s.name {
			found[i] = s
			return found
		}
	}
	return append(found, s)
}

// builtinSkills are the skills compiled into the binary. The model reads a skill by its path, so each is kept as a
// file under the state folder, rewritten only when this binary's copy differs from what is there.
var builtinSkills = []struct{ name, text string }{{"context", barec.SkillContextMD}, {"memory", barec.SkillMemoryMD}}

// The person is told once per process: skills are looked for several times while a session starts.
var builtinSkillTold bool

// builtinSkillFile is the path of the skill's file, or "" when it could not be written: the model is never sent to a
// file that is not there, or that holds another version's text.
func builtinSkillFile(name, text string) string {
	dir := fmt.Sprintf("%s/builtin-skills/%s", stateDir(), name)
	path := pathJoin(dir, "SKILL.md")
	if old, ok := readText(path); ok && isFile(path) && old == text {
		return path
	}
	err := mkdirP(dir, 0o700)
	if err == nil {
		err = writeFileAtomic(path, []byte(text))
	}
	if err != nil {
		if !builtinSkillTold {
			fmt.Fprintf(os.Stderr, "barec: cannot write %s: %s; a built-in skill that cannot be written is left out\n",
				path, strerror(err))
		}
		builtinSkillTold = true
		return ""
	}
	return path
}

// skillsFind is the skills as the Agent Skills format has them: a directory with a SKILL.md that opens with a name
// and a description. One entry per name: the person's replaces a built-in one, and the project's replaces the
// person's.
func skillsFind(cwd string, project bool) []Skill {
	var found []Skill
	for _, b := range builtinSkills {
		if path := builtinSkillFile(b.name, b.text); path != "" {
			found = skillAdd(found, path, b.name, b.text, true)
		}
	}
	for _, dir := range skillDirs(cwd, project) {
		if !isDir(dir) {
			continue
		}
		names, _ := listDir(dir)
		for _, name := range names {
			f := fmt.Sprintf("%s/%s/SKILL.md", dir, name)
			if !isFile(f) {
				continue
			}
			if raw, ok := readText(f); ok {
				found = skillAdd(found, f, name, raw, false)
			}
		}
	}
	return found
}

// projectFilesPresent reports whether an untrusted folder has instructions or skills of its own that are being left
// out.
func projectFilesPresent(cwd string) bool {
	if len(projectFiles(cwd)) > 0 {
		return true
	}
	with, without := skillsFind(cwd, true), skillsFind(cwd, false)
	if len(with) != len(without) {
		return true
	}
	for i := range with {
		if with[i].path != without[i].path {
			return true
		}
	}
	return false
}

// contextBlock is the environment and instructions, sent once at the start of a session as part of the first
// message: the person's persona and AGENTS.md, the project's AGENTS.md, the index of the model's memory, and where
// the skills are. Nothing is added for what is not there.
func contextBlock(cwd string, project bool) string {
	const maxChars = 40000
	var b strings.Builder
	fmt.Fprintf(&b, "<context>\n<environment>\n%s\n</environment>", environment(cwd))
	type tagged struct{ path, tag string }
	var files []tagged
	vault := vaultDir()
	add := func(rel, tag string) { // these come from the person, so trust does not gate them
		if path := pathJoin(vault, rel); isFile(path) {
			files = append(files, tagged{path, tag})
		}
	}
	add("SOUL.md", "persona")
	add("AGENTS.md", "user_instructions")
	if project {
		for _, path := range projectFiles(cwd) {
			files = append(files, tagged{path, "project_instructions"})
		}
	}
	add("memory/MEMORY.md", "memory")
	for _, f := range files {
		text, ok := readText(f.path)
		if !ok {
			continue
		}
		if utf8Len(text) > maxChars {
			text = fmt.Sprintf("%s\n…[truncated; full file: %s]", utf8Clip(text, maxChars), f.path)
		}
		fmt.Fprintf(&b, "\n<%s path=\"%s\">\n%s\n</%s>", f.tag, f.path, strStrip(text), f.tag)
	}
	listed := false
	for _, s := range skillsFind(cwd, project) {
		if !s.modelInvocation {
			continue
		}
		if !listed {
			b.WriteString("\n<skills>\nInstructions the person keeps for particular kinds of task, one file each. Read a " +
				"file when your task matches its description.")
		}
		listed = true
		fmt.Fprintf(&b, "\n- %s: %s (%s)", s.name, s.description, s.path)
	}
	if listed {
		b.WriteString("\n</skills>")
	}
	b.WriteString("\n</context>\n\n")
	return b.String()
}
