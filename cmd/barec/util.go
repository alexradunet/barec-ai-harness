// Strings, files, hashes and subprocesses.
package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
)

// gCancel is set when the person stopped the turn (Ctrl-C); every wait looks at it.
var gCancel atomic.Bool

var monoStart = time.Now()

func nowS() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func monoS() float64 {
	return time.Since(monoStart).Seconds()
}

func sleepS(seconds float64) {
	if seconds > 0 {
		time.Sleep(time.Duration(seconds * float64(time.Second)))
	}
}

// strerror is the cause of a failed system call in the words the C library has for it ("Permission denied"), which
// the model and the person have always been shown; any other error in its own words.
func strerror(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		if err == nil {
			return "Success"
		}
		return err.Error()
	}
	text := errno.Error()
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}

const spaces = " \t\n\v\f\r"

func strStrip(s string) string {
	return strings.Trim(s, spaces)
}

// strLower lowers ASCII letters only, as the C locale does.
func strLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

// ciFind is where needle first is in hay, whatever the case of its ASCII letters; -1 when nowhere.
func ciFind(hay, needle string) int {
	return strings.Index(strLower(hay), strLower(needle))
}

var (
	reCache = map[string]*regexp.Regexp{}
	reLock  sync.Mutex
)

// reSearch reports whether pattern, case-insensitive, matches anywhere in text.
func reSearch(pattern, text string) bool {
	reLock.Lock()
	re, ok := reCache[pattern]
	if !ok {
		re, _ = regexp.Compile("(?i)" + pattern)
		reCache[pattern] = re
	}
	reLock.Unlock()
	return re != nil && re.MatchString(text)
}

func wordChar(c byte) bool {
	return c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func hasWord(text, word string) bool {
	low, w := strLower(text), strLower(word)
	for from := 0; ; {
		at := strings.Index(low[from:], w)
		if at < 0 {
			return false
		}
		at += from
		end := at + len(w)
		if (at == 0 || !wordChar(low[at-1])) && (end >= len(low) || !wordChar(low[end])) {
			return true
		}
		from = at + 1
	}
}

// groupDigits: 1234567 -> "1,234,567".
func groupDigits(n int64) string {
	raw := strconv.FormatInt(n, 10)
	sign := ""
	if n < 0 {
		sign, raw = "-", raw[1:]
	}
	var b strings.Builder
	for i := range len(raw) {
		if i > 0 && (len(raw)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(raw[i])
	}
	return sign + b.String()
}

func shellQuote(s string) string {
	plain := s != ""
	for i := range len(s) {
		c := s[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'z') && !(c >= 'A' && c <= 'Z') &&
			!strings.ContainsRune("@%+=:,./-_", rune(c)) {
			plain = false
		}
	}
	if plain {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ---- UTF-8 --------------------------------------------------------------------------------------------------------

// utf8Len counts characters: every byte that does not continue one.
func utf8Len(s string) int {
	n := 0
	for i := range len(s) {
		if s[i]&0xC0 != 0x80 {
			n++
		}
	}
	return n
}

// utf8Offset is the byte offset of the chars-th character.
func utf8Offset(s string, chars int) int {
	i := 0
	for i < len(s) && chars > 0 {
		i++
		for i < len(s) && s[i]&0xC0 == 0x80 {
			i++
		}
		chars--
	}
	return i
}

func utf8Clip(s string, chars int) string {
	return s[:utf8Offset(s, chars)]
}

// utf8Clean replaces every byte that is not part of a well-formed character, and every NUL, with U+FFFD.
func utf8Clean(data []byte) string {
	var b strings.Builder
	for len(data) > 0 {
		r, size := utf8.DecodeRune(data)
		if (r == utf8.RuneError && size <= 1) || r == 0 {
			b.WriteString("\uFFFD")
			data = data[1:]
			continue
		}
		b.Write(data[:size])
		data = data[size:]
	}
	return b.String()
}

// ---- hashes and randomness ----------------------------------------------------------------------------------------

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// randomHex is at most 128 digits: what 64 random bytes fill.
func randomHex(hexChars int) string {
	hexChars = min(hexChars, 128)
	raw := make([]byte, (hexChars+1)/2)
	if _, err := rand.Read(raw); err != nil {
		for i := range raw {
			raw[i] = byte(time.Now().UnixNano() >> (i % 8))
		}
	}
	return hex.EncodeToString(raw)[:hexChars]
}

// ---- files --------------------------------------------------------------------------------------------------------

func readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o666)
}

// writeFileAtomic replaces what path names, not the name: a link keeps pointing at the file, which keeps its mode.
// The data is on disk before the rename, so a crash leaves the old file or the new one, never an empty one.
func writeFileAtomic(path string, data []byte) error {
	target := realPath(path)
	tmp := fmt.Sprintf("%s.%d.tmp", target, os.Getpid())
	st, statErr := os.Stat(target)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil && statErr == nil {
		err = f.Chmod(st.Mode() & 0o7777)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, target)
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}

// mkdirP makes path with mode and the folders above it as the umask allows; a folder already there is fine.
func mkdirP(path string, mode os.FileMode) error {
	if path == "" {
		return syscall.ENOENT
	}
	if parent := pathDir(path); parent != path && parent != "." {
		os.MkdirAll(parent, 0o777)
	}
	err := os.Mkdir(path, mode)
	if err == nil || errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func isFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// fileMtime is in whole seconds, 0 when the file is not there.
func fileMtime(path string) float64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return float64(st.ModTime().Unix())
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return st.Size()
}

// pathJoin does not tidy the path: what the person or the model wrote is what is shown and used.
func pathJoin(a, b string) string {
	if strings.HasPrefix(b, "/") {
		return b
	}
	if strings.HasSuffix(a, "/") {
		return a + b
	}
	return a + "/" + b
}

func pathDir(path string) string {
	slash := strings.LastIndexByte(path, '/')
	if slash < 0 {
		return "."
	}
	if slash == 0 {
		return "/"
	}
	return path[:slash]
}

func pathBase(path string) string {
	return path[strings.LastIndexByte(path, '/')+1:]
}

// realPath is path without links and made absolute, or path itself when it cannot be resolved.
func realPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return path
	}
	return real
}

// realPathOf is path without links and made absolute.
func realPathOf(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// blanks is n spaces.
func blanks(n int) string {
	return strings.Repeat(" ", max(n, 0))
}

// listDir is the names in path, sorted.
func listDir(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, err
}

// rmRf removes links, never follows them: what they point to is not ours to delete.
func rmRf(path string) error {
	return os.RemoveAll(path)
}

func dirBytes(path string) int64 {
	st, err := os.Lstat(path)
	if err != nil {
		return 0
	}
	if !st.IsDir() {
		if st.Mode().IsRegular() {
			return st.Size()
		}
		return 0
	}
	var total int64
	names, _ := listDir(path)
	for _, name := range names {
		total += dirBytes(pathJoin(path, name))
	}
	return total
}

func copyFile(from, to string) error {
	data, err := readFile(from)
	if err != nil {
		return err
	}
	if err := writeFile(to, data); err != nil {
		return err
	}
	if st, err := os.Stat(from); err == nil {
		os.Chmod(to, st.Mode()&0o777)
	}
	return nil
}

// tmpDir is $TMPDIR when set and not empty, else /tmp.
func tmpDir() string {
	if dir := os.Getenv("TMPDIR"); dir != "" {
		return dir
	}
	return "/tmp"
}

// editorCommand is $VISUAL, else $EDITOR, else fallback.
func editorCommand(fallback string) string {
	for _, name := range []string{"VISUAL", "EDITOR"} {
		if editor := os.Getenv(name); editor != "" {
			return editor
		}
	}
	return fallback
}

func executable(path string) bool {
	return syscall.Access(path, 1) == nil // X_OK
}

// which finds name on PATH when it has no slash; "" when there is no such program.
func which(name string) string {
	if strings.Contains(name, "/") {
		if executable(name) {
			return name
		}
		return ""
	}
	path, set := os.LookupEnv("PATH")
	if !set {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	for _, dir := range strings.Split(path, ":") {
		if dir == "" {
			dir = "."
		}
		full := pathJoin(dir, name)
		if executable(full) && isFile(full) {
			return full
		}
	}
	return ""
}

// ---- subprocesses -------------------------------------------------------------------------------------------------

type runOpts struct {
	cwd         string
	timeoutS    float64 // 0: none
	newGroup    bool
	cancellable bool // gCancel kills it: -3
}

// keepDescriptorsHere marks what barec was started with beyond 0-2 close-on-exec, so that no command it runs inherits
// a descriptor it had open. What barec opens itself is close-on-exec already: Go opens every file that way.
func keepDescriptorsHere() {
	if names, err := listDir("/proc/self/fd"); err == nil { // where the system lists them, only those that are open
		for _, name := range names {
			if fd, err := strconv.Atoi(name); err == nil && fd >= 3 {
				syscall.CloseOnExec(fd)
			}
		}
		return
	}
	top := 65536 // "unlimited" must not mean billions of calls
	var limit syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit) == nil && limit.Cur < uint64(top) {
		top = int(limit.Cur)
	}
	for fd := 3; fd < top; fd++ {
		syscall.CloseOnExec(fd)
	}
}

// exitCode is how a finished child ended: its status, or 128 plus the signal that killed it.
func exitCode(state *os.ProcessState) int {
	ws, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return state.ExitCode()
	}
	if ws.Exited() {
		return ws.ExitStatus()
	}
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return 128
}

// killChild ends the child, and with group all of its process group.
func killChild(pid int, group bool) {
	if group {
		syscall.Kill(-pid, syscall.SIGKILL)
	} else {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// runCapture runs argv, capturing stdout and stderr. Returns the exit status, -1 when it could not start, -2 on
// timeout, -3 when the person stopped it.
func runCapture(argv []string, opts runOpts) (rc int, stdout, stderr string) {
	path := which(argv[0])
	if path == "" {
		return -1, "", ""
	}
	var out, errOut bytes.Buffer
	cmd := &exec.Cmd{Path: path, Args: argv, Dir: opts.cwd, Stdout: &out, Stderr: &errOut}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: opts.newGroup}
	cmd.WaitDelay = time.Second // a grandchild that keeps the pipes open does not keep us
	if err := cmd.Start(); err != nil {
		return -1, "", ""
	}
	done := make(chan struct{})
	go func() {
		cmd.Wait()
		close(done)
	}()
	deadline := monoS() + opts.timeoutS
	timedOut, cancelled := false, false
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for waiting := true; waiting; {
		select {
		case <-done:
			waiting = false
		case <-tick.C:
			cancelled = opts.cancellable && gCancel.Load()
			timedOut = cancelled || (opts.timeoutS > 0 && monoS() >= deadline)
			if timedOut {
				killChild(cmd.Process.Pid, opts.newGroup)
				<-done
				waiting = false
			}
		}
	}
	switch {
	case cancelled:
		rc = -3
	case timedOut:
		rc = -2
	default:
		rc = exitCode(cmd.ProcessState)
	}
	return rc, out.String(), errOut.String()
}
