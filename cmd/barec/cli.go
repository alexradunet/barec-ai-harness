// The subcommands of the command line.
package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

func here() string {
	if cwd, err := os.Getwd(); err == nil {
		return cwd
	}
	return "."
}

// number is a whole non-negative number, or false: "5x" or "" is a usage error, not 5 or 0.
func number(text string) (int, bool) {
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil || v < 0 || v > 1000000000 {
		return 0, false
	}
	return int(v), true
}

func clock(seconds float64) string {
	return time.Unix(int64(seconds), 0).Format("2006-01-02 15:04")
}

// ---- models ---------------------------------------------------------------------------------------------------------

// connection is the address and key a new session here would use.
func connection(overrides *Obj) *Obj {
	user := loadSettings()
	c := defaultConfig()
	for i := range settings {
		s := &settings[i]
		if s.flag == "" {
			continue
		}
		v := overrides.get(s.key)
		if v == nil {
			v = user.get(s.key)
		}
		if v != nil {
			c.set(s.key, jdup(v))
		} else if s.key == "model" {
			c.set("model", Null)
		}
	}
	return c
}

func cliModels(args []string, overrides *Obj) int {
	if len(args) > 1 {
		return usage("models")
	}
	cfg := connection(overrides)
	if !jgetTruthy(cfg, "api_base") {
		fmt.Fprintf(os.Stderr, "barec: %s\n", noServer)
		return exitError
	}
	key, err := configAPIKey(cfg)
	var ids []string
	if err == nil {
		ids, err = fetchModels(jstr(cfg, "api_base"), key, 10)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not list the models at %s: %s\n", jstr(cfg, "api_base"), err)
		return 1
	}
	// ids come from the server: a script gets them as sent, a terminal without their escape sequences
	tty := isatty(1)
	for _, id := range ids {
		if tty {
			id = stripControls(id)
		}
		fmt.Println(id)
	}
	if len(ids) == 0 {
		fmt.Fprint(os.Stderr, "The server lists no models.\n")
	}
	return 0
}

// ---- sessions -------------------------------------------------------------------------------------------------------

func listSessionRows(all bool, limit int) int {
	cwd := ""
	if !all {
		cwd = here()
	}
	rows := sessionList(cwd, all, false)
	for i, row := range rows {
		if i >= limit {
			break
		}
		// a title is the first words of a message, which may hold anything
		title := row.title
		if title == "" {
			title = "(untitled)"
		}
		title = utf8Clip(stripControls(title), 60)
		// the folder of the machine it is from, synced from anywhere
		host, where := "", ""
		if clean := stripControls(row.host); clean != "" {
			host = "  (" + clean + ")"
		}
		if all {
			where = "  " + row.cwd
		}
		fmt.Printf("%s  %s  %4d calls  %6.2fM in  %s%s%s\n", row.id, clock(row.updated), row.modelCalls,
			float64(row.inputTokens)/1e6, title, host, where)
	}
	if len(rows) == 0 && all {
		fmt.Println("No sessions yet.")
	} else if len(rows) == 0 {
		fmt.Println("No sessions here yet.")
	}
	return 0
}

// confirmDelete asks before a session is deleted; false when the answer was not yes.
func confirmDelete(d string) bool {
	title := "untitled"
	if info, known := sessionInfo(d); known && info.title != "" {
		title = info.title
	}
	fmt.Printf("Delete session %s (%s)? [y/N] ", pathBase(d), title)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && answer == "" { // a script without -y, or Ctrl-D
		fmt.Println()
		fmt.Fprint(os.Stderr, "Nothing was deleted: there was no answer. -y deletes without asking.\n")
		return false
	}
	return strings.HasPrefix(answer, "y") || strings.HasPrefix(answer, "Y")
}

func removeSession(id string, yes bool) int {
	d := sessionFind(id)
	if d == "" {
		fmt.Fprintf(os.Stderr, "No single session matches '%s' (see `barec sessions`).\n", id)
		return 1
	}
	if sessionForeign(d) { // the deletion would reach that machine, where the session may be open
		fmt.Fprintf(os.Stderr, "Session %s is %s's: delete it there. This machine changes only its own sessions.\n",
			pathBase(d), stripControls(pathBase(pathDir(d))))
		return 1
	}
	// held while deleting, so that no barec opens it meanwhile; a folder without a lock file has none to hold
	var lock *os.File
	if isFile(pathJoin(d, lockFile)) {
		var err error
		if lock, err = sessionLock(d); err != nil {
			fmt.Fprintf(os.Stderr, "%s\n", err)
			return codeOf(err)
		}
	}
	defer sessionUnlock(&lock)
	if !yes && !confirmDelete(d) {
		return 1
	}
	if err := rmRf(d); err != nil {
		fmt.Fprintf(os.Stderr, "Could not delete all of %s: %s\n", d, strerror(err))
		return 1
	}
	fmt.Printf("Deleted %s\n", pathBase(d))
	return 0
}

func cliSessions(args []string, _ *Obj) int {
	action, id := "list", ""
	all, yes := false, false
	limit, words := 30, 0
	for i := 1; i < len(args); i++ {
		a := args[i]
		n, isNumber := 0, false
		if a == "--limit" && i+1 < len(args) {
			n, isNumber = number(args[i+1])
		}
		switch {
		case a == "--all":
			all = true
		case a == "-y" || a == "--yes":
			yes = true
		case isNumber:
			limit = n
			i++
		case !strings.HasPrefix(a, "-") && words == 0 && (a == "list" || a == "rm"):
			action = a
			words++
		case !strings.HasPrefix(a, "-") && words == 1:
			id = a
			words++
		default:
			return usage("sessions")
		}
	}
	if action == "list" {
		return listSessionRows(all, limit)
	}
	if id == "" {
		return usage("sessions")
	}
	return removeSession(id, yes)
}

// ---- skills ---------------------------------------------------------------------------------------------------------

func cliSkills(args []string, _ *Obj) int {
	if len(args) > 1 {
		return usage("skills")
	}
	cwd := here()
	trusted := trustLevel(cwd) == 1
	own := false
	for _, skill := range skillsFind(cwd, trusted) {
		builtin := ""
		if skill.builtin {
			builtin = " (built in)"
		}
		fmt.Printf("%s  %s%s\n    %s\n", stripControls(skill.name), utf8Clip(stripControls(skill.description), 100),
			builtin, skill.path)
		own = own || !skill.builtin
	}
	if !own {
		fmt.Println("No skills of your own. A skill is a directory with a SKILL.md that opens with `name:` and " +
			"`description:`, in:")
		for _, dir := range skillDirs(cwd, trusted) {
			fmt.Printf("  %s\n", dir)
		}
	}
	if !trusted {
		fmt.Println("This folder is not trusted, so its own skills are left out.")
	}
	return 0
}

// ---- fold -----------------------------------------------------------------------------------------------------------

// foldItems replaces turns 1..turn of a transcript with one summary message, or says why it cannot.
func foldItems(path string, turn int, from string) (before int, items []any, why string) {
	raw, readErr := readFile(path)
	var text []byte
	var textErr error
	if from == "-" {
		text, textErr = io.ReadAll(os.Stdin)
	} else {
		text, textErr = readFile(from)
	}
	summary := strStrip(string(text))
	mark := fmt.Sprintf("[harness] turn %d |", turn)
	bad := ""
	if readErr == nil {
		items, bad = transcriptParse(raw)
	}
	cut := -1
	for i := 1; i < len(items); i++ {
		content, ok := jstrOk(items[i], "content")
		if ok && roleIs(items[i], "user") && strings.HasPrefix(content, mark) {
			cut = i
		}
	}
	switch {
	case readErr != nil:
		return 0, nil, "cannot read " + path
	case bad != "":
		return 0, nil, fmt.Sprintf("%s is not a transcript (%s)", path, bad)
	case len(items) == 0:
		return 0, nil, path + " has no items"
	case cut < 0:
		return 0, nil, fmt.Sprintf("no status line for turn %d in %s; fold cuts at it, so it needs status_line on in "+
			"the session's config.json", turn, path)
	case textErr != nil || summary == "":
		return 0, nil, fmt.Sprintf("the summary (%s) is empty", from)
	}
	note := chatUser(fmt.Sprintf("[summary of turns 1-%d]\n%s", turn, summary))
	folded := append([]any{items[0], note}, items[cut+1:]...)
	return len(items), folded, ""
}

// cliFold is for the context skill. The cut is right after turn N's status line, so that no tool result loses the
// call it answers. The model runs it through bash while its session is open: it edits the file and nothing else, and
// the session takes the edit up as any other.
func cliFold(args []string, _ *Obj) int {
	turn, ok := 0, false
	if len(args) == 4 {
		turn, ok = number(args[2])
	}
	if !ok {
		return usage("fold")
	}
	path := args[1]
	before, items, why := foldItems(path, turn, args[3])
	if why == "" {
		if err := jsonSave(path, newObj().set("items", items), jfIndent); err != nil {
			why = fmt.Sprintf("cannot write %s: %s", path, strerror(err))
		}
	}
	if why != "" {
		fmt.Fprintf(os.Stderr, "barec fold: %s\n", why)
		return 1
	}
	fmt.Printf("fold: %d -> %d items\n", before, len(items))
	return 0
}

// Subcommand is one row of THE subcommand table: dispatch, `barec --help` and the usage after a bad argument all come
// from it.
type Subcommand struct {
	name  string
	run   func(args []string, overrides *Obj) int
	usage string // the arguments, after the name
}

var subcommands []Subcommand

func init() {
	subcommands = []Subcommand{
		{"models", cliModels, ""},
		{"sessions", cliSessions, " [list|rm] [ID] [--all] [--limit N] [-y]"},
		{"skills", cliSkills, ""},
		{"fold", cliFold, " TRANSCRIPT N SUMMARY_FILE|-"},
	}
}

func subcommand(name string) *Subcommand {
	for i := range subcommands {
		if subcommands[i].name == name {
			return &subcommands[i]
		}
	}
	return nil
}

// usage prints the subcommand's own line of the table, for the usage after a bad argument.
func usage(name string) int {
	args := ""
	if c := subcommand(name); c != nil {
		args = c.usage
	}
	fmt.Fprintf(os.Stderr, "usage: barec %s%s\n", name, args)
	return exitUsage
}

func commandUsage(out io.Writer) {
	fmt.Fprint(out, "\ncommands:\n")
	for _, c := range subcommands {
		fmt.Fprintf(out, "  barec %s%s\n", c.name, c.usage)
	}
}

func isCommand(word string) bool {
	return subcommand(word) != nil
}

func runCommand(args []string, overrides *Obj) int {
	if c := subcommand(args[0]); c != nil {
		return c.run(args, overrides)
	}
	return exitUsage
}
