// barec's folders, the person's settings, and what is asked of the model server about itself.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"strconv"
	"strings"
	"syscall"
)

// barecDir: $BAREC_HOME keeps everything in one folder (tests, a portable install). Otherwise the XDG variable, if it
// is an absolute path as the specification requires, else the default under the account's home.
func barecDir(xdgVar, fallback string) string {
	if named := os.Getenv("BAREC_HOME"); named != "" {
		return named
	}
	if xdg := os.Getenv(xdgVar); strings.HasPrefix(xdg, "/") {
		return pathJoin(xdg, "barec")
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/"
		if u, err := user.Current(); err == nil && u.HomeDir != "" {
			home = u.HomeDir
		}
	}
	return pathJoin(pathJoin(home, fallback), "barec")
}

// configDir is where config.json is, and the vault when none is set. Not created until something is saved.
func configDir() string {
	return barecDir("XDG_CONFIG_HOME", ".config")
}

// stateDir is what the program writes: sessions. Sessions under it are written with the default umask: the directory
// keeps other accounts out.
func stateDir() string {
	path := barecDir("XDG_STATE_HOME", ".local/state")
	if st, err := os.Stat(path); err != nil {
		mkdirP(path, 0o700)
	} else if st.Mode().Perm()&0o77 != 0 {
		os.Chmod(path, 0o700)
	}
	return path
}

func settingsPath() string {
	return pathJoin(configDir(), "config.json")
}

const (
	stStr = iota
	stNum
	stBool
	stAny
)

// Setting is one row of settings: a setting is that row and nothing else.
type Setting struct {
	key   string
	kind  int
	def   string // the default as text
	null  bool   // the default is null
	user  bool   // a new session may take it from the person's config.json
	flag  string // the command-line flag that sets it for one session
	fixed bool   // a resumed session keeps its own, and ignores the flag
}

// noServer is said when api_base is not set: there is no default server.
const noServer = "no model server is set: give its address with --api-base URL, or set api_base in config.json"

// settings is THE settings table: defaultConfig, the keys a person's config.json may set for new sessions, the
// command-line flags and the flags a resumed session ignores are all derived from it. workdir's default is replaced
// by the folder barec runs in.
var settings = []Setting{
	{key: "model", kind: stStr, def: "default", user: true, flag: "--model"},
	{key: "api_base", kind: stStr, null: true, user: true, flag: "--api-base", fixed: true},
	{key: "api_key_env", kind: stStr, null: true, user: true, flag: "--api-key-env", fixed: true},
	{key: "stream", kind: stBool, def: "true"},
	{key: "max_output_tokens", kind: stNum, null: true, user: true},
	{key: "workdir", kind: stStr, def: "."},
	{key: "bash_timeout_s", kind: stNum, def: "120", user: true},
	{key: "tool_output_max_chars", kind: stNum, def: "40000", user: true},
	{key: "status_line", kind: stBool, def: "true"},
	{key: "max_turns", kind: stNum, def: "1000"},
	{key: "context_window", kind: stNum, null: true, user: true},
	{key: "fold_hint_percent", kind: stNum, def: "50", user: true},
	{key: "reasoning_effort", kind: stStr, null: true, user: true, flag: "--effort"},
	{key: "send_reasoning", kind: stAny, def: "auto", user: true},
	{key: "show_thinking", kind: stBool, def: "true", user: true},
	{key: "request_extra", kind: stAny, null: true, user: true},
	{key: "max_retries", kind: stNum, def: "5", user: true},
	{key: "stream_idle_timeout_ms", kind: stNum, def: "300000", user: true},
}

// settingsTypeError: the person's value for a setting is copied into every new session, where one of the wrong type
// would quietly mean something else. "" when all are usable; null is always allowed, and settings that are not read
// from this file are not looked at.
func settingsTypeError(path string, data *Obj) string {
	wanted := []string{stStr: "a string", stNum: "a number", stBool: "true or false"}
	for _, s := range settings {
		v := data.get(s.key)
		if !s.user || v == nil || isNull(v) || s.kind == stAny {
			continue
		}
		ok := false
		switch s.kind {
		case stStr:
			ok = isStr(v)
		case stNum:
			ok = isNum(v)
		case stBool:
			_, ok = v.(bool)
		}
		if !ok {
			return fmt.Sprintf("%s: \"%s\" must be %s. Fix it, or move the file away to start from the defaults.", path,
				s.key, wanted[s.kind])
		}
	}
	return ""
}

// readSettings is the person's config.json: {} when absent; an error when it cannot be used.
func readSettings() (*Obj, error) {
	path := settingsPath()
	if !pathExists(path) {
		return newObj(), nil
	}
	raw, err := readFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read.", path)
	}
	text := string(raw)
	data, err := jsonStrict(text)
	if err != nil {
		var syn *jsonSyntax
		errors.As(err, &syn)
		line, col, _ := jsonLocate(text, syn.pos)
		return nil, fmt.Errorf("%s is not valid JSON (line %d, column %d). Fix it, or move the file away to start "+
			"from the defaults.", path, line, col)
	}
	obj := asObj(data)
	if obj == nil {
		return nil, fmt.Errorf("%s must hold a JSON object ({...}). Fix it, or move the file away to start from the "+
			"defaults.", path)
	}
	if wrong := settingsTypeError(path, obj); wrong != "" {
		return nil, errors.New(wrong)
	}
	return obj, nil
}

func loadSettings() *Obj {
	if data, err := readSettings(); err == nil {
		return data
	}
	return newObj()
}

// vaultSetting is the "vault" of config.json as a path: absolute, or under the account's home when it starts with
// "~/". "" when it is not set, and with an error when it cannot be used: going on without it would be a session that
// has silently lost its memory and instructions. Read apart from settings, as it belongs to the machine, not to a
// session.
func vaultSetting(cfg *Obj) (string, error) {
	v := cfg.get("vault")
	if v == nil || isNull(v) {
		return "", nil
	}
	named, _ := v.(string)
	home := os.Getenv("HOME")
	path := ""
	if strings.HasPrefix(named, "/") {
		path = named
	} else if strings.HasPrefix(named, "~/") && strings.HasPrefix(home, "/") {
		path = pathJoin(home, named[2:])
	}
	if path != "" && isDir(path) {
		return path, nil
	}
	if path != "" {
		return "", fmt.Errorf("%s: the \"vault\" folder %s does not exist. Create it, or fix the path.", settingsPath(),
			path)
	}
	return "", fmt.Errorf("%s: \"vault\" must be a folder's absolute path, or start with \"~/\".", settingsPath())
}

// hostName is this machine's name for its folder of sessions in the vault: $BAREC_HOST, else the hostname up to its
// first dot (Android's is often "localhost", hence the variable). An error when it cannot name a folder of its own.
func hostName() (string, error) {
	named := os.Getenv("BAREC_HOST")
	name := named
	if named == "" {
		host, _ := os.Hostname()
		name, _, _ = strings.Cut(host, ".")
	} else if len(named) > 255 {
		name = "" // too long for a name
	}
	if name != "" && !strings.Contains(name, "/") && name[0] != '.' {
		return name, nil
	}
	if named != "" {
		return "", fmt.Errorf("BAREC_HOST \"%s\" cannot name a folder: it must not hold a \"/\", start with \".\" or be "+
			"longer than 255 bytes.", named)
	}
	return "", errors.New("This machine's hostname cannot name its folder of sessions in the vault: set " +
		"BAREC_HOST to a name for it.")
}

// vaultCheck says at startup whether the vault can be used.
func vaultCheck(cfg *Obj) error {
	vault, err := vaultSetting(cfg)
	if err == nil && vault != "" {
		_, err = hostName()
	}
	return err
}

// vaultNamed is the vault config.json names, or "".
func vaultNamed() string {
	path, _ := vaultSetting(loadSettings())
	return path
}

// vaultDir is what the person and the model write for every session: SOUL.md, AGENTS.md, memory/, skills/. The
// "vault" of config.json, else configDir().
func vaultDir() string {
	if path := vaultNamed(); path != "" {
		return path
	}
	return configDir()
}

// sessionsRoot is sessions/ in the vault, which holds one folder per machine; "" when no vault is set.
func sessionsRoot() string {
	if vault := vaultNamed(); vault != "" {
		return pathJoin(vault, "sessions")
	}
	return ""
}

// sessionsDir is this machine's sessions: its own folder of the vault's sessions/, which only it writes, so that a
// synced vault never has two machines writing one file; without a vault, the state folder's sessions/.
func sessionsDir() string {
	root := sessionsRoot()
	if root == "" {
		return pathJoin(stateDir(), "sessions")
	}
	host, err := hostName() // main refused a bad name
	if err != nil {
		host = "localhost"
	}
	out := pathJoin(root, host)
	os.Mkdir(root, 0o700) // readable by this account only, like the state folder; a failure shows on writing
	os.Mkdir(out, 0o700)
	return out
}

// editSettings is a read-modify-write of config.json under its lock, so two barec processes saving at once both keep
// their change.
func editSettings(edit func(data *Obj)) error {
	home := configDir()
	path := settingsPath()
	mkdirP(home, 0o700)
	if lock, err := os.OpenFile(pathJoin(home, "config.lock"), os.O_CREATE|os.O_RDWR, 0o600); err == nil {
		syscall.Flock(int(lock.Fd()), syscall.LOCK_EX)
		defer func() {
			syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
			lock.Close()
		}()
	}
	data, err := readSettings() // never written over a file that could not be read
	if err != nil {
		return err
	}
	edit(data)
	if err := jsonSave(path, data, jfIndent); err != nil {
		return fmt.Errorf("%s could not be written.", path)
	}
	return nil
}

func saveSetting(key string, value any) error {
	return editSettings(func(data *Obj) { data.set(key, value) })
}

// ---- global display preferences -----------------------------------------------------------------------------------
// These deliberately do not go through settings: a terminal's colors are not session state and must not be sent to
// the model. A null value clears an inherited override; an omitted value leaves it alone.

// The color roles: each is a key of display.colors, an entry of DisplayConfig.colors and one of Palette. A new role
// is one name here and a value in each of render.go's palettes.
const (
	roleUser = iota
	roleChrome
	roleRail
	roleAdd
	roleDel
	roleReply
	roleTool
	nRoles
)

var roleNames = [nRoles]string{"user", "chrome", "rail", "add", "del", "reply", "tool"}

const (
	displayThemeAuto = iota
	displayThemeDark
	displayThemeLight
)

// DisplayConfig is global, unlike settings: it never enters a session's config or the model's context.
type DisplayConfig struct {
	theme  int
	colors [nRoles]string // "" keeps the built-in palette value
}

func roleIndex(name string) int {
	for i, role := range roleNames {
		if role == name {
			return i
		}
	}
	return -1
}

// displaySGR: SGR parameters are data, not terminal text: digits and semicolons only, so a config value cannot inject
// a control sequence. The accepted forms include 34, 1;34, 38;5;75 and 38;2;10;20;30.
func displaySGR(text string) bool {
	if text == "" || len(text) > 63 {
		return false
	}
	parts := strings.Split(text, ";")
	if len(parts) > 8 {
		return false
	}
	for _, part := range parts {
		if part == "" {
			return false
		}
		value := 0
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
			if value = value*10 + int(part[i]-'0'); value > 255 {
				return false
			}
		}
	}
	return true
}

func displayTheme(text string) int {
	switch text {
	case "auto":
		return displayThemeAuto
	case "dark":
		return displayThemeDark
	case "light":
		return displayThemeLight
	}
	return -1
}

func displayInvalid(what, why string) error {
	if what != "" {
		return fmt.Errorf("display.%s %s", what, why)
	}
	return fmt.Errorf("display %s", why)
}

func displayValidate(object any) error {
	obj := asObj(object)
	if obj == nil {
		return displayInvalid("", "must be an object")
	}
	for _, field := range obj.m {
		if field.key != "theme" && field.key != "colors" {
			return displayInvalid(field.key, "is not a display setting")
		}
	}
	if theme := obj.get("theme"); theme != nil && !isNull(theme) {
		if name, ok := theme.(string); !ok || displayTheme(name) < 0 {
			return displayInvalid("theme", "must be auto, dark or light")
		}
	}
	colors := obj.get("colors")
	if colors == nil || isNull(colors) {
		return nil
	}
	if !isObj(colors) {
		return displayInvalid("colors", "must be an object")
	}
	for _, field := range asObj(colors).m {
		if roleIndex(field.key) < 0 {
			return displayInvalid(field.key, "is not a color role")
		}
		if isNull(field.val) {
			continue
		}
		if sgr, ok := field.val.(string); !ok || !displaySGR(sgr) {
			return displayInvalid(field.key, "must be 1-8 numeric SGR parameters separated by semicolons")
		}
	}
	return nil
}

// displayConfigApply validates and layers one display object over config. On error, config is unchanged.
func displayConfigApply(config *DisplayConfig, object any) error {
	if err := displayValidate(object); err != nil {
		return err
	}
	if theme := jobj(object, "theme"); theme != nil {
		config.theme = displayThemeAuto
		if name, ok := theme.(string); ok {
			config.theme = displayTheme(name)
		}
	}
	colors := jobj(object, "colors")
	if isNull(colors) {
		config.colors = [nRoles]string{}
	}
	for _, field := range asObj(colors).members() {
		sgr, _ := field.val.(string)
		config.colors[roleIndex(field.key)] = sgr
	}
	return nil
}

func (o *Obj) members() []member {
	if o == nil {
		return nil
	}
	return o.m
}

func displayDefaultsRead(path string) (any, error) {
	raw, err := readFile(path)
	if err != nil {
		return nil, fmt.Errorf("%s cannot be read.", path)
	}
	data, err := jsonStrict(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %s", path, jsonError(string(raw)))
	}
	if !isObj(data) {
		return nil, fmt.Errorf("%s: display defaults must be a JSON object", path)
	}
	return data, nil
}

// displayConfigLoad: built-ins, then $BAREC_DISPLAY_DEFAULTS (a JSON display object), then the user's config.json
// display object.
func displayConfigLoad(userSettings *Obj) (DisplayConfig, error) {
	var config DisplayConfig
	if path := os.Getenv("BAREC_DISPLAY_DEFAULTS"); path != "" {
		if path[0] != '/' {
			return DisplayConfig{}, errors.New("BAREC_DISPLAY_DEFAULTS must be an absolute path")
		}
		defaults, err := displayDefaultsRead(path)
		if err != nil {
			return DisplayConfig{}, err
		}
		if err := displayConfigApply(&config, defaults); err != nil {
			return DisplayConfig{}, fmt.Errorf("%s: %s", path, err)
		}
	}
	if display := userSettings.get("display"); display != nil {
		if err := displayConfigApply(&config, display); err != nil {
			return DisplayConfig{}, fmt.Errorf("%s: %s", settingsPath(), err)
		}
	}
	return config, nil
}

// ---- the settings table's uses ------------------------------------------------------------------------------------

func settingDefault(s *Setting) any {
	switch {
	case s.null:
		return Null
	case s.kind == stBool:
		return s.def == "true"
	case s.kind == stNum:
		n, _ := strconv.ParseFloat(s.def, 64)
		return n
	}
	return s.def
}

func settingForFlag(flag string) *Setting {
	for i := range settings {
		if settings[i].flag != "" && settings[i].flag == flag {
			return &settings[i]
		}
	}
	return nil
}

func defaultConfig() *Obj {
	c := newObj()
	for i := range settings {
		s := &settings[i]
		if s.key == "workdir" {
			cwd, err := os.Getwd()
			if err != nil {
				cwd = "."
			}
			c.set(s.key, cwd)
		} else {
			c.set(s.key, settingDefault(s))
		}
	}
	return c
}

// takeFlag puts the flag at args[*i], if it is one of the settings' flags, into overrides together with its value (an
// empty value leaves the setting alone). 0: not such a flag; 1: taken, *i is on the value; -1: the value is missing.
func takeFlag(overrides *Obj, args []string, i *int) int {
	s := settingForFlag(args[*i])
	if s == nil {
		return 0
	}
	if *i+1 >= len(args) {
		return -1
	}
	*i++
	if value := args[*i]; value != "" {
		overrides.set(s.key, value)
	}
	return 1
}

// dropFixedOverrides: a resumed session keeps the API it started with: take those flags' settings out of the
// overrides and return the flags that were given.
func dropFixedOverrides(overrides *Obj) []string {
	var flags []string
	for _, s := range settings {
		if !s.fixed || overrides.get(s.key) == nil {
			continue
		}
		flags = append(flags, s.flag)
		overrides.del(s.key)
	}
	return flags
}

// ---- the folder barec runs in ---------------------------------------------------------------------------------------

// gitTop is the nearest folder from real up that holds a .git, or "" when none does.
func gitTop(real string) string {
	for dir := real; ; {
		if pathExists(pathJoin(dir, ".git")) {
			return dir
		}
		up := pathDir(dir)
		if up == dir {
			return ""
		}
		dir = up
	}
}

// gitAnswer is git's last answer: one session start asks for the same folder several times, and each question is a
// process. root is "" when cwd was outside any repository.
var gitAnswer struct {
	known     bool
	cwd, root string
}

// gitAsk: a repository's own .git/config can name a command (core.fsmonitor) that git would run in a folder nobody
// has looked at yet.
func gitAsk(cwd string) (rc int, root string) {
	argv := []string{"git", "-c", "core.fsmonitor=false", "rev-parse", "--show-toplevel"}
	rc, out, _ := runCapture(argv, runOpts{cwd: cwd, timeoutS: 5})
	if rc == 0 {
		root = strStrip(out)
	}
	return rc, root
}

// gitRoot: an answer is kept only when the .git folders on disk explain it, and used only while they still do: a
// repository made or removed during a session is seen, and a git that failed for a reason of its own is asked again.
func gitRoot(cwd string) string {
	real := realPath(cwd)
	top := gitTop(real)
	if gitAnswer.known && gitAnswer.cwd == real && gitAnswer.root == top {
		return top
	}
	rc, root := gitAsk(real)
	if rc >= 0 && root == top {
		gitAnswer.known, gitAnswer.cwd, gitAnswer.root = true, real, top
	}
	return root
}

// projectRoot is the repository root of cwd, or its real path outside one; here is the real path of cwd.
func projectRoot(cwd string) (root, here string) {
	here = realPath(cwd)
	if root = gitRoot(here); root == "" {
		root = here
	}
	return root, here
}

// trustLevel: 1 trusted, 0 untrusted, -1 not said.
func trustLevel(cwd string) int {
	cfg := loadSettings()
	key, _ := projectRoot(cwd)
	switch jstr(cfg.get("projects"), key) {
	case "trusted":
		return 1
	case "untrusted":
		return 0
	}
	return -1
}

func setTrust(cwd string, trusted bool) error {
	key, _ := projectRoot(cwd) // runs git: worked out before the lock is taken
	level := "untrusted"
	if trusted {
		level = "trusted"
	}
	return editSettings(func(data *Obj) {
		if !isObj(data.get("projects")) {
			data.set("projects", newObj())
		}
		asObj(data.get("projects")).set(key, level)
	})
}

// ---- the model server -----------------------------------------------------------------------------------------------

// apiURL is apiBase with any trailing slashes dropped, then path.
func apiURL(apiBase, path string) string {
	return strings.TrimRight(apiBase, "/") + path
}

// windowWarning is what barec tells the person, never the model, about a context window below the recommended size;
// "" when it is large enough or not known.
func windowWarning(cfg *Obj) string {
	window := jnum(cfg, "context_window", 0)
	if window <= 0 || window >= 131072 {
		return ""
	}
	return fmt.Sprintf("context window %s tokens: barec is meant for 128k or more; small windows fill quickly",
		groupDigits(int64(window)))
}

// fetchModels is the ids GET <apiBase>/models lists. The API answers {"data": [...]}; some servers answer a bare
// array or {"models": [...]} instead, whose rows may carry "name" or "model" instead of "id".
func fetchModels(apiBase, key string, timeoutS float64) ([]string, error) {
	data, err := httpGetJSON(apiURL(apiBase, "/models"), key, timeoutS)
	if err != nil {
		return nil, err
	}
	var rows any = data
	if !isArr(data) {
		if rows = jobj(data, "data"); !isArr(rows) {
			rows = jobj(data, "models")
		}
	}
	ids := []string{}
	for _, row := range jeach(rows) {
		id, ok := row.(string)
		for _, name := range []string{"id", "name", "model"} {
			if !ok {
				id, ok = jstrOk(row, name)
			}
		}
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func probeFirstModel(apiBase, key string) string {
	if ids, err := fetchModels(apiBase, key, 2.0); err == nil && len(ids) > 0 {
		return ids[0]
	}
	return ""
}

// configAPIKey is the key in the variable api_key_env names, without the whitespace around it (a file it was read
// from ends in a newline). "" when there is none, or with an error when it could end the header it goes in.
func configAPIKey(cfg *Obj) (string, error) {
	env := jstr(cfg, "api_key_env")
	if env == "" {
		return "", nil
	}
	key := strStrip(os.Getenv(env))
	for i := range len(key) {
		if key[i] < 0x20 || key[i] == 0x7f {
			return "", fmt.Errorf("the API key in $%s has a line break or another control character in it; nothing "+
				"was sent", env)
		}
	}
	return key, nil
}
