// filesync — sync single files across projects through one canonical git repo.
//
// The canonical repo is a normal git repo this tool creates with `init`.
// You attach remotes to it yourself (git remote add ...); the tool uses them
// if they exist. Each tracked copy carries a one-line provenance header:
//
//	// @sync path/in/canonical.ts sha=<fork-commit>
//
// That header is the only state. Everything else (the merge base, canonical
// HEAD) is recovered from git history at runtime. The header is stripped
// before content goes up to canonical and re-stamped on the way down, so the
// sha line never participates in a merge.
package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/BurntSushi/toml"
)

type header struct {
	context string // optional namespace within the repo (path prefix); "" = repo root
	path    string // the file's slot name within the context
	sha     string
}

// canonical is the file's path inside the canonical repo: context is a prefix.
func (h header) canonical() string {
	if h.context == "" {
		return h.path
	}
	return h.context + "/" + h.path
}

// commentSpec describes how a header line is written for a file type.
// Prefix is required (e.g. "//", "#"); Suffix is set only for block comments
// (e.g. "<!--" / "-->").
type commentSpec struct {
	Prefix string `toml:"prefix"`
	Suffix string `toml:"suffix"`
}

// baseConfig is the global default repo. remote is the durable identity; path
// is an optional explicit cache location (otherwise derived from the remote).
type baseConfig struct {
	Remote string `toml:"remote"`
	Path   string `toml:"path"`
}

type config struct {
	Default  commentSpec            `toml:"default"`
	Comments map[string]commentSpec `toml:"comments"`
	Base     baseConfig             `toml:"base"`
}

// projectConfig (filesync.config.toml at a project root) names exactly one repo
// by remote — never any other repo, so nothing cross-repo can leak if committed.
type projectConfig struct {
	Remote string `toml:"remote"`
}

// cfg is the active configuration. It starts at built-in defaults so tests and
// any code path work without a file; main() overlays the user's config file.
var cfg = defaultConfig()

func defaultConfig() *config {
	line := func(p string) commentSpec { return commentSpec{Prefix: p} }
	block := func(p, s string) commentSpec { return commentSpec{Prefix: p, Suffix: s} }
	c := &config{Default: line("//"), Comments: map[string]commentSpec{}}
	set := func(spec commentSpec, exts ...string) {
		for _, e := range exts {
			c.Comments[e] = spec
		}
	}
	set(line("//"), "ts", "tsx", "js", "jsx", "mjs", "cjs", "go", "rs", "c", "h",
		"cpp", "cxx", "cc", "hpp", "hh", "java", "kt", "kts", "swift", "scala",
		"dart", "php", "scss", "less", "proto", "zig")
	set(line("#"), "py", "rb", "sh", "bash", "zsh", "fish", "toml", "yaml", "yml", "just", "justfile",
		"pl", "r", "jl", "ex", "exs", "cr", "nim", "tf", "hcl", "conf",
		"makefile", "dockerfile")
	set(line("--"), "sql", "lua", "hs", "elm", "adb")
	set(line(";;"), "clj", "cljs", "el", "lisp", "scm")
	set(block("<!--", "-->"), "html", "htm", "xml", "svg", "vue", "md", "markdown")
	set(block("/*", "*/"), "css")
	return c
}

// specFor resolves the comment style for a path by extension, then by base
// filename (for extensionless names like Makefile/Dockerfile), else default.
func (c *config) specFor(path string) commentSpec {
	if ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), ".")); ext != "" {
		if s, ok := c.Comments[ext]; ok {
			return s
		}
	}
	if s, ok := c.Comments[strings.ToLower(filepath.Base(path))]; ok {
		return s
	}
	return c.Default
}

func configPath() string {
	if p := os.Getenv("FILESYNC_CONFIG"); p != "" {
		return p
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "filesync", "config.toml")
}

func loadConfig() *config {
	c := defaultConfig()
	b, err := os.ReadFile(configPath())
	if err != nil {
		return c // no file: defaults only
	}
	var fc config
	if _, err := toml.Decode(string(b), &fc); err != nil {
		fmt.Fprintf(os.Stderr, "warning: ignoring invalid config %s: %v\n", configPath(), err)
		return c
	}
	if fc.Default.Prefix != "" {
		c.Default = fc.Default
	}
	if fc.Base.Remote != "" || fc.Base.Path != "" {
		c.Base = fc.Base
	}
	for k, v := range fc.Comments {
		c.Comments[strings.ToLower(strings.TrimPrefix(k, "."))] = v
	}
	return c
}

// --- repo resolution -----------------------------------------------------

func dataDir() string {
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share")
}

// cacheDir is the local clone location for a remote: a readable slug plus a
// short hash of the full remote so distinct remotes can never share a dir.
func cacheDir(remote string) string {
	slug := remoteSlug(remote)
	sum := sha256.Sum256([]byte(remote))
	return filepath.Join(dataDir(), "filesync", "repos", slug+"-"+hex.EncodeToString(sum[:])[:8])
}

var slugStrip = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func remoteSlug(remote string) string {
	s := strings.TrimSuffix(remote, ".git")
	s = regexp.MustCompile(`^[a-zA-Z]+://`).ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "@", "-")
	s = strings.Trim(slugStrip.ReplaceAllString(s, "-"), "-")
	if len(s) > 60 {
		s = s[:60]
	}
	if s == "" {
		s = "repo"
	}
	return s
}

// repoRef identifies the canonical repo a command should act on.
type repoRef struct {
	path   string
	remote string
	isBase bool
}

// findProjectConfig walks up from dir looking for filesync.config.toml.
func findProjectConfig(dir string) (projectConfig, bool) {
	dir, _ = filepath.Abs(dir)
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "filesync.config.toml")); err == nil {
			var pc projectConfig
			if _, err := toml.Decode(string(b), &pc); err == nil && pc.Remote != "" {
				return pc, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return projectConfig{}, false
		}
		dir = parent
	}
}

// ensureRepoAt makes sure a local clone exists at path: clone the remote if it
// has content, otherwise initialize a fresh repo wired to that remote.
func ensureRepoAt(remote, path string) error {
	if _, err := os.Stat(filepath.Join(path, ".git")); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if _, err := git("", "clone", "-q", remote, path); err == nil {
		// A clone of an empty remote has no commit; seed one so HEAD resolves.
		if _, err := git(path, "rev-parse", "HEAD"); err != nil {
			git(path, "-c", "user.name=filesync", "-c", "user.email=filesync@local",
				"commit", "--allow-empty", "-q", "-m", "init")
		}
		return nil
	}
	// Remote unreachable / not yet created: start fresh and attach it.
	if err := os.MkdirAll(path, 0o755); err != nil {
		return err
	}
	if _, err := git(path, "init", "-q"); err != nil {
		return err
	}
	if _, err := git(path, "-c", "user.name=filesync", "-c", "user.email=filesync@local",
		"commit", "--allow-empty", "-q", "-m", "init"); err != nil {
		return err
	}
	git(path, "remote", "add", "origin", remote)
	return nil
}

// baseRepo resolves the global base repo, which exists only when a base remote
// is set. With no base remote, there is nothing to resolve.
func baseRepo() (repoRef, error) {
	if cfg.Base.Remote == "" {
		return repoRef{}, fmt.Errorf("no base repo set — run `filesync init -g <remote>`, or add a filesync.config.toml")
	}
	path := cfg.Base.Path
	if path == "" {
		path = cacheDir(cfg.Base.Remote)
	}
	if err := ensureRepoAt(cfg.Base.Remote, path); err != nil {
		return repoRef{}, err
	}
	return repoRef{path: path, remote: cfg.Base.Remote, isBase: true}, nil
}

// resolveRepo picks the repo for a command acting on a file under dir: the
// nearest project config wins, otherwise the global base. FILESYNC_REPO
// overrides everything (used for tests and quick one-offs).
func resolveRepo(dir string) (repoRef, error) {
	if p := os.Getenv("FILESYNC_REPO"); p != "" {
		return repoRef{path: p, isBase: true}, nil
	}
	if pc, ok := findProjectConfig(dir); ok {
		path := cacheDir(pc.Remote)
		if err := ensureRepoAt(pc.Remote, path); err != nil {
			return repoRef{}, err
		}
		return repoRef{path: path, remote: pc.Remote, isBase: false}, nil
	}
	return baseRepo()
}

// --- git plumbing --------------------------------------------------------

func git(dir string, args ...string) (string, error) {
	out, err := gitRaw(dir, args...)
	return strings.TrimSpace(string(out)), err
}

func gitRaw(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

func commit(repo, msg string) error {
	_, err := git(repo, "-c", "user.name=filesync", "-c", "user.email=filesync@local", "commit", "-m", msg)
	return err
}

func headSha(repo string) (string, error) { return git(repo, "rev-parse", "HEAD") }

func existsInHead(repo, path string) bool {
	_, err := gitRaw(repo, "cat-file", "-e", "HEAD:"+path)
	return err == nil
}

func hasUpstream(repo string) bool {
	_, err := git(repo, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{u}")
	return err == nil
}

func syncFromRemote(repo string) error {
	if !hasUpstream(repo) {
		return nil
	}
	if _, err := git(repo, "pull", "--ff-only"); err != nil {
		return fmt.Errorf("canonical could not fast-forward from its remote (%w); resolve it in %s", err, repo)
	}
	return nil
}

func pushToRemote(repo string) {
	if hasUpstream(repo) {
		if _, err := git(repo, "push"); err != nil {
			fmt.Fprintf(os.Stderr, "warning: committed locally but `git push` failed: %v\n", err)
		}
	}
}

// --- header handling -----------------------------------------------------

func headerRegex(s commentSpec) *regexp.Regexp {
	suffix := ""
	if s.Suffix != "" {
		suffix = `[ \t]*` + regexp.QuoteMeta(s.Suffix)
	}
	return regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(s.Prefix) +
		`[ \t]*@sync[ \t]+(?:context=(\S+)[ \t]+)?(\S+)[ \t]+sha=([0-9a-fA-F]+)` + suffix + `[ \t]*$`)
}

func parseHeader(content []byte, s commentSpec) (header, bool) {
	m := headerRegex(s).FindSubmatch(content)
	if m == nil {
		return header{}, false
	}
	return header{context: string(m[1]), path: string(m[2]), sha: string(m[3])}, true
}

func stripHeader(content []byte, s commentSpec) []byte {
	loc := headerRegex(s).FindIndex(content)
	if loc == nil {
		return content
	}
	end := loc[1]
	if end < len(content) && content[end] == '\n' {
		end++
	}
	return append(append([]byte{}, content[:loc[0]]...), content[end:]...)
}

func addHeader(body []byte, h header, s commentSpec) []byte {
	line := s.Prefix + " @sync "
	if h.context != "" {
		line += "context=" + h.context + " "
	}
	line += h.path + " sha=" + h.sha
	if s.Suffix != "" {
		line += " " + s.Suffix
	}
	line += "\n"
	// A shebang or an XML/PHP prolog must stay on line 1; stamp after it.
	if bytes.HasPrefix(body, []byte("#!")) || bytes.HasPrefix(body, []byte("<?")) {
		if nl := bytes.IndexByte(body, '\n'); nl >= 0 {
			out := make([]byte, 0, len(body)+len(line))
			out = append(out, body[:nl+1]...)
			out = append(out, line...)
			return append(out, body[nl+1:]...)
		}
	}
	return append([]byte(line), body...)
}

// --- 3-way merge via `git merge-file` ------------------------------------

// --- local regions -------------------------------------------------------
//
// Two families of marker, all recognized regardless of the file's comment
// style (so a misdetected prefix never silently skips them):
//
//   FULL MASK — content is project-local and never reaches canonical:
//     <c> @filesync disable ... <c> @filesync enable   (block)
//     <c> @filesync ignore                             (next line)
//
//   LOCAL-WINS — content lives in canonical and merges normally, but on a
//   conflicting line the local side wins silently (names propagate across
//   projects; each project keeps its own values):
//     <c> @filesync local-start ... <c> @filesync local-end   (block)
//     <c> @filesync local-line                                (next line)

var markerLine = regexp.MustCompile(`^[ \t]*(?://|#+|--|;+|/\*|<!--|%)[ \t]*@filesync[ \t]+(\S+)[ \t]*(.*)$`)

const redactPlaceholder = "xxxxx"

// parseMarker returns the @filesync keyword and its optional argument (e.g. the
// redaction delimiter on a local-start line), stripping any block-comment close.
func parseMarker(line string) (kw, arg string) {
	m := markerLine.FindStringSubmatch(line)
	if m == nil {
		return "", ""
	}
	arg = strings.TrimSpace(m[2])
	arg = strings.TrimSpace(strings.TrimSuffix(arg, "-->"))
	arg = strings.TrimSpace(strings.TrimSuffix(arg, "*/"))
	return strings.ToLower(m[1]), arg
}

func markerKeyword(line string) string { kw, _ := parseMarker(line); return kw }

// redactDelim compiles a local-start argument into a delimiter matcher.
// "r/PAT/" is a regex; anything else is a literal string; "" means no redaction.
func redactDelim(arg string) *regexp.Regexp {
	if arg == "" {
		return nil
	}
	if len(arg) > 3 && strings.HasPrefix(arg, "r/") && strings.HasSuffix(arg, "/") {
		if re, err := regexp.Compile(arg[2 : len(arg)-1]); err == nil {
			return re
		}
		return nil
	}
	return regexp.MustCompile(regexp.QuoteMeta(arg))
}

// transformForCanonical converts local content into the form stored in canonical
// and fed to the merge: full-mask interiors (disable/enable, ignore) removed and
// saved; redacted local-start blocks have each value replaced by a placeholder
// (the real line saved by key for later restore). Everything else is unchanged.
func transformForCanonical(content []byte) (out []byte, fullRegions []string, localVals map[string]string) {
	localVals = map[string]string{}
	lines := strings.Split(string(content), "\n")
	res := make([]string, 0, len(lines))
	for i := 0; i < len(lines); {
		kw, arg := parseMarker(lines[i])
		switch kw {
		case "disable":
			res = append(res, lines[i])
			j := i + 1
			var reg []string
			for j < len(lines) && markerKeyword(lines[j]) != "enable" {
				reg = append(reg, lines[j])
				j++
			}
			fullRegions = append(fullRegions, strings.Join(reg, "\n"))
			i = j
		case "ignore":
			res = append(res, lines[i])
			if i+1 < len(lines) {
				fullRegions = append(fullRegions, lines[i+1])
				i += 2
			} else {
				fullRegions = append(fullRegions, "")
				i++
			}
		case "local-start":
			res = append(res, lines[i])
			delim := redactDelim(arg)
			j := i + 1
			for j < len(lines) && markerKeyword(lines[j]) != "local-end" {
				ln := lines[j]
				if delim != nil {
					if loc := delim.FindStringIndex(ln); loc != nil {
						localVals[ln[:loc[0]]] = ln
						ln = ln[:loc[1]] + redactPlaceholder
					}
				}
				res = append(res, ln)
				j++
			}
			i = j
		default:
			res = append(res, lines[i])
			i++
		}
	}
	return []byte(strings.Join(res, "\n")), fullRegions, localVals
}

// transformToLocal rebuilds the local file from canonical-space content: it
// re-injects full-mask interiors and restores redacted values by key. ok is
// false (so callers fall back) when the full-mask marker structure no longer
// matches the saved regions.
func transformToLocal(canon []byte, fullRegions []string, localVals map[string]string) (out []byte, ok bool) {
	lines := strings.Split(string(canon), "\n")
	res := make([]string, 0, len(lines)+len(fullRegions))
	idx := 0
	for i := 0; i < len(lines); {
		kw, arg := parseMarker(lines[i])
		switch kw {
		case "disable", "ignore":
			res = append(res, lines[i])
			if idx >= len(fullRegions) {
				return nil, false
			}
			if r := fullRegions[idx]; r != "" {
				res = append(res, strings.Split(r, "\n")...)
			}
			idx++
			i++
		case "local-start":
			res = append(res, lines[i])
			delim := redactDelim(arg)
			j := i + 1
			for j < len(lines) && markerKeyword(lines[j]) != "local-end" {
				ln := lines[j]
				if delim != nil {
					if loc := delim.FindStringIndex(ln); loc != nil {
						if orig, found := localVals[ln[:loc[0]]]; found {
							ln = orig
						}
					}
				}
				res = append(res, ln)
				j++
			}
			i = j
		default:
			res = append(res, lines[i])
			i++
		}
	}
	if idx != len(fullRegions) {
		return nil, false
	}
	return []byte(strings.Join(res, "\n")), true
}

// resolveLocalWins rewrites conflict blocks so the local side wins inside
// local-wins regions (local-start/local-end blocks, and the line after a
// local-line marker). If forceAll is set, every conflict is resolved local-wins
// regardless of region (used by the no-ignore-tags fallback). Conflicts
// elsewhere are left as standard markers.
func resolveLocalWins(merged []byte, forceAll bool) []byte {
	lines := strings.Split(string(merged), "\n")
	out := make([]string, 0, len(lines))
	inBlock := false
	lineMode := false // a local-line directive applies to the next unit
	for i := 0; i < len(lines); {
		line := lines[i]
		switch markerKeyword(line) {
		case "local-start":
			inBlock = true
			out = append(out, line)
			i++
			continue
		case "local-end":
			inBlock = false
			out = append(out, line)
			i++
			continue
		case "local-line":
			lineMode = true
			out = append(out, line)
			i++
			continue
		}
		if strings.HasPrefix(line, "<<<<<<<") {
			localSide, end := conflictLocalSide(lines, i)
			if forceAll || inBlock || lineMode {
				out = append(out, localSide...)
			} else {
				out = append(out, lines[i:end]...) // keep the conflict markers
			}
			lineMode = false
			i = end
			continue
		}
		out = append(out, line)
		lineMode = false
		i++
	}
	return []byte(strings.Join(out, "\n"))
}

// conflictLocalSide returns the local ("ours") lines of the conflict block that
// starts at lines[start], and the index just past the block's closing marker.
func conflictLocalSide(lines []string, start int) (local []string, end int) {
	i := start + 1
	for i < len(lines) && !strings.HasPrefix(lines[i], "=======") {
		local = append(local, lines[i])
		i++
	}
	for i < len(lines) && !strings.HasPrefix(lines[i], ">>>>>>>") { // skip canonical side
		i++
	}
	if i < len(lines) {
		i++ // step past the >>>>>>> line
	}
	return local, i
}

func hasConflict(b []byte) bool { return bytes.Contains(b, []byte("<<<<<<<")) }

// finalLocal produces the local file body from a resolved merge: re-inject
// full-mask interiors and restore redacted values, or — if the marker structure
// no longer aligns — fall back to a plain local-wins merge of the raw content
// (no ignore tags), which keeps local values on conflict and never aborts.
func finalLocal(resolved []byte, fullRegions []string, localVals map[string]string, mineRaw, base, theirs []byte) (body []byte, usedFallback bool, err error) {
	if out, ok := transformToLocal(resolved, fullRegions, localVals); ok {
		return out, false, nil
	}
	rawMerged, _, err := merge3(mineRaw, base, theirs)
	if err != nil {
		return nil, false, err
	}
	return resolveLocalWins(rawMerged, true), true, nil
}

func writeTemp(b []byte) (string, error) {
	f, err := os.CreateTemp("", "filesync-*")
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = f.Write(b)
	return f.Name(), err
}

func merge3(mine, base, theirs []byte) (merged []byte, conflicts bool, err error) {
	mp, err := writeTemp(mine)
	if err != nil {
		return nil, false, err
	}
	defer os.Remove(mp)
	bp, err := writeTemp(base)
	if err != nil {
		return nil, false, err
	}
	defer os.Remove(bp)
	tp, err := writeTemp(theirs)
	if err != nil {
		return nil, false, err
	}
	defer os.Remove(tp)

	cmd := exec.Command("git", "merge-file", "-p",
		"-L", "local", "-L", "base", "-L", "canonical", mp, bp, tp)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() > 0 {
			return out.Bytes(), true, nil // markers are in out
		}
		return nil, false, fmt.Errorf("merge-file: %s", strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), false, nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// --- commands ------------------------------------------------------------

// init has three shapes:
//   init                  create the legacy local base repo (no remote)
//   init -g <remote>       set/repoint the global base repo to a remote
//   init <remote>          write filesync.config.toml here pointing at a remote
func cmdInit(args []string) error {
	global := false
	var rest []string
	for _, a := range args {
		if a == "-g" || a == "--global" {
			global = true
		} else {
			rest = append(rest, a)
		}
	}

	if global {
		if len(rest) < 1 {
			return fmt.Errorf("usage: filesync init -g <remote>")
		}
		remote := rest[0]
		if err := ensureRepoAt(remote, cacheDir(remote)); err != nil {
			return err
		}
		if err := setBaseRemote(remote); err != nil {
			return err
		}
		cfg.Base = baseConfig{Remote: remote}
		fmt.Printf("base repo set to %s\n", remote)
		return nil
	}

	if len(rest) >= 1 {
		remote := rest[0]
		if err := ensureRepoAt(remote, cacheDir(remote)); err != nil {
			return err
		}
		path := "filesync.config.toml"
		if _, err := os.Stat(path); err == nil {
			fmt.Printf("%s already exists; leaving it in place\n", path)
			return nil
		}
		body := fmt.Sprintf("# filesync project repo — this project syncs here.\nremote = %q\n", remote)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote %s pointing at %s\n", path, remote)
		return nil
	}

	// Bare init is only meaningful with an explicit FILESYNC_REPO override
	// (quick one-offs / tests); otherwise a remote is required.
	repo := os.Getenv("FILESYNC_REPO")
	if repo == "" {
		return fmt.Errorf("usage: filesync init <remote>   (project repo)\n" +
			"       filesync init -g <remote>   (global base repo)")
	}
	if _, err := os.Stat(filepath.Join(repo, ".git")); err == nil {
		fmt.Printf("repo already exists at %s\n", repo)
		return nil
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		return err
	}
	if _, err := git(repo, "init", "-q"); err != nil {
		return err
	}
	if _, err := git(repo, "-c", "user.name=filesync", "-c", "user.email=filesync@local",
		"commit", "--allow-empty", "-q", "-m", "init"); err != nil {
		return err
	}
	fmt.Printf("repo created at %s\n", repo)
	return nil
}

// setBaseRemote writes [base].remote into the global config, preserving the
// rest of the file.
func setBaseRemote(remote string) error {
	path := configPath()
	existing, _ := os.ReadFile(path)
	var fc config
	if len(existing) > 0 {
		toml.Decode(string(existing), &fc)
	}
	fc.Base.Remote = remote
	fc.Base.Path = "" // derived from remote
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString("[base]\n")
	fmt.Fprintf(&b, "remote = %q\n", remote)
	if len(fc.Comments) > 0 || fc.Default.Prefix != "" {
		b.WriteString("\n# (comment styles preserved below)\n")
	}
	if fc.Default.Prefix != "" {
		fmt.Fprintf(&b, "[default]\nprefix = %q\n", fc.Default.Prefix)
	}
	if len(fc.Comments) > 0 {
		b.WriteString("[comments]\n")
		exts := make([]string, 0, len(fc.Comments))
		for e := range fc.Comments {
			exts = append(exts, e)
		}
		sort.Strings(exts)
		for _, e := range exts {
			s := fc.Comments[e]
			if s.Suffix == "" {
				fmt.Fprintf(&b, "%s = { prefix = %q }\n", e, s.Prefix)
			} else {
				fmt.Fprintf(&b, "%s = { prefix = %q, suffix = %q }\n", e, s.Prefix, s.Suffix)
			}
		}
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

// cmdFlags holds the optional flags shared across first-contact commands.
type cmdFlags struct {
	context string
	yes     bool
	run     bool
}

// parseArgs splits positional args from recognized flags.
func parseArgs(args []string) (pos []string, f cmdFlags) {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-c", "--context":
			if i+1 < len(args) {
				f.context = args[i+1]
				i++
			}
		case "-y", "--yes", "--force":
			f.yes = true
		case "-r", "--run":
			f.run = true
		default:
			pos = append(pos, args[i])
		}
	}
	return pos, f
}

// confirm asks a yes/no question on stderr, defaulting to No. autoYes (from
// --yes) takes the affirmative branch without prompting, for scripts and tests.
func confirm(prompt string, autoYes bool) bool {
	if autoYes {
		return true
	}
	fmt.Fprint(os.Stderr, prompt+" [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

// get: bring a file that already exists in canonical into the current project.
// pullFetch handles `pull <path>` when no local file exists: copy the slot out
// of canonical into the project (the former `get`).
func pullFetch(arg string, pos []string, flags cmdFlags) error {
	h := header{context: flags.context, path: arg}
	dest := filepath.Base(h.path)
	if len(pos) >= 2 {
		dest = pos[1]
	}
	ref, err := resolveRepo(filepath.Dir(dest))
	if err != nil {
		return err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return err
	}
	sha, err := headSha(repo)
	if err != nil {
		return err
	}
	h.sha = sha
	body, err := gitRaw(repo, "show", "HEAD:"+h.canonical())
	if err != nil {
		return fmt.Errorf("%s is not in canonical (and no local file at %q to merge or adopt)", h.canonical(), arg)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dest, addHeader(body, h, cfg.specFor(dest)), 0o644); err != nil {
		return err
	}
	fmt.Printf("got %s -> %s @ %s\n", h.canonical(), dest, short(sha))
	return nil
}

// pull is the unified read path:
//   no local file      -> fetch the slot out of canonical (former `get`)
//   local file, header  -> 3-way merge canonical changes in
//   local file, none    -> offer to adopt it as a copy of the slot (similarity)
func cmdPull(args []string) error {
	pos, flags := parseArgs(args)
	if len(pos) < 1 {
		return fmt.Errorf("usage: filesync pull [-c context] <file> [dest]")
	}
	arg := pos[0]
	content, err := os.ReadFile(arg)
	if err != nil {
		return pullFetch(arg, pos, flags) // no local file: fetch
	}
	spec := cfg.specFor(arg)
	if h, ok := parseHeader(content, spec); ok {
		return pullMerge(arg, content, h, spec, flags) // tracked: merge
	}
	return pullAdopt(arg, content, spec, flags) // untracked copy: offer adopt
}

// pullAdopt handles an untracked local file that may be a drifted copy of a
// canonical slot: it reports similarity and, on yes, binds the file at HEAD.
func pullAdopt(local string, content []byte, spec commentSpec, flags cmdFlags) error {
	h := header{context: flags.context, path: filepath.Base(local)}
	canon := h.canonical()
	ref, err := resolveRepo(filepath.Dir(local))
	if err != nil {
		return err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return err
	}
	theirs, err := gitRaw(repo, "show", "HEAD:"+canon)
	if err != nil {
		return fmt.Errorf("%s has no @sync header and %s is not in canonical — use `push` to publish it as new", local, canon)
	}
	mineMasked, _, _ := transformForCanonical(content)
	pct := similarityPct(mineMasked, theirs)
	msg := fmt.Sprintf("%s has no header, but %s exists in canonical and is %d%% similar.\n"+
		"Is this a copy of that file that should be adopted (bound to it and tracked)?", local, canon, pct)
	if !confirm(msg, flags.yes) {
		return fmt.Errorf("pull cancelled; use `-c <context>` if it's a different file, or `push` to publish it as new")
	}
	head, err := headSha(repo)
	if err != nil {
		return err
	}
	h.sha = head
	if err := os.WriteFile(local, addHeader(content, h, spec), 0o644); err != nil {
		return err
	}
	fmt.Printf("adopted %s as %s @ %s — now tracked; `push` to share your version\n", local, canon, short(head))
	return nil
}

// pullMerge merges canonical changes into a tracked local file.
func pullMerge(local string, content []byte, h header, spec commentSpec, flags cmdFlags) error {
	ref, err := resolveRepo(filepath.Dir(local))
	if err != nil {
		return err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return err
	}
	// If the file's history isn't in the project repo but is in base, offer a
	// one-time promotion that re-homes the file into the project repo.
	if !ref.isBase {
		if _, e := gitRaw(repo, "cat-file", "-e", h.sha+":"+h.canonical()); e != nil {
			if bref, berr := baseRepo(); berr == nil && bref.path != repo {
				if _, e2 := gitRaw(bref.path, "cat-file", "-e", h.sha+":"+h.canonical()); e2 == nil {
					return promoteToProject(local, h, spec, repo, ref.remote, bref.remote, flags.yes)
				}
			}
		}
	}
	head, err := headSha(repo)
	if err != nil {
		return err
	}
	if head == h.sha {
		fmt.Println("already up to date")
		return nil
	}
	base, err := gitRaw(repo, "show", h.sha+":"+h.canonical())
	if err != nil {
		return fmt.Errorf("fork base %s is missing from canonical history", short(h.sha))
	}
	theirs, err := gitRaw(repo, "show", "HEAD:"+h.canonical())
	if err != nil {
		return fmt.Errorf("%s no longer exists in canonical HEAD", h.canonical())
	}
	mineRaw := stripHeader(content, spec)
	mineMasked, fullRegions, localVals := transformForCanonical(mineRaw)
	merged, _, err := merge3(mineMasked, base, theirs)
	if err != nil {
		return err
	}
	resolved := resolveLocalWins(merged, false)
	final, usedFallback, err := finalLocal(resolved, fullRegions, localVals, mineRaw, base, theirs)
	if err != nil {
		return err
	}
	if err := os.WriteFile(local, addHeader(final, header{h.context, h.path, head}, spec), 0o644); err != nil {
		return err
	}
	if usedFallback {
		fmt.Fprintf(os.Stderr, "warning: @filesync regions no longer aligned with canonical; merged without them (local kept on conflict)\n")
	}
	if hasConflict(final) {
		fmt.Printf("pulled into %s WITH CONFLICTS — resolve the markers, then `push`\n", local)
	} else {
		fmt.Printf("pulled %s @ %s\n", local, short(head))
	}
	return nil
}

// promoteToProject re-homes a file from the base repo into the project repo:
// it warns explicitly that this is a one-way hard copy, and on yes writes the
// local content into the project repo and re-stamps the header to ground there.
func promoteToProject(local string, h header, spec commentSpec, repo, projectRemote, baseRemote string, autoYes bool) error {
	msg := fmt.Sprintf(
		"This file does not exist in the configured remote %s, but we found it in your default repo %s.\n"+
			"If you continue, it will copy the file into %s, and all future changes synced from this copy will go to %s and not sync with your default repo.\n"+
			"Do you want to continue and hard-copy this file?",
		quoteRemote(projectRemote), quoteRemote(baseRemote), quoteRemote(projectRemote), quoteRemote(projectRemote))
	if !confirm(msg, autoYes) {
		return fmt.Errorf("pull cancelled; the file stays in your default repo")
	}
	content, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	canonContent, _, _ := transformForCanonical(stripHeader(content, spec))
	dest := filepath.Join(repo, h.canonical())
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dest, canonContent, 0o644); err != nil {
		return err
	}
	if _, err := git(repo, "add", "--", h.canonical()); err != nil {
		return err
	}
	if st, _ := git(repo, "status", "--porcelain"); st != "" {
		if err := commit(repo, "promote "+h.canonical()); err != nil {
			return err
		}
	}
	newSha, _ := headSha(repo)
	pushToRemote(repo)
	h.sha = newSha
	if err := os.WriteFile(local, addHeader(stripHeader(content, spec), h, spec), 0o644); err != nil {
		return err
	}
	fmt.Printf("promoted %s into %s @ %s — future syncs use that repo\n", h.canonical(), quoteRemote(projectRemote), short(newSha))
	return nil
}

func quoteRemote(r string) string {
	if r == "" {
		return "the project repo"
	}
	return "`" + r + "`"
}

// push: send the local copy up to canonical (creating it there if new).
func cmdPush(args []string) error {
	pos, flags := parseArgs(args)
	if len(pos) < 1 {
		return fmt.Errorf("usage: filesync push [-c context] <file> [slot-path]")
	}
	local := pos[0]
	spec := cfg.specFor(local)
	content, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	ref, err := resolveRepo(filepath.Dir(local))
	if err != nil {
		return err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return err
	}
	head, err := headSha(repo)
	if err != nil {
		return err
	}

	h, tracked := parseHeader(content, spec)
	if !tracked {
		h.context = flags.context
		h.path = filepath.Base(local)
		if len(pos) >= 2 {
			h.path = pos[1]
		}
	} else if flags.context != "" || len(pos) >= 2 {
		// Explicit -c / slot on a tracked file re-slots this copy to a new
		// canonical address. Treat it as a fresh push to that slot (so the
		// occupied-slot guard applies); the old slot is left in place because
		// other projects may still track it.
		reslot := false
		if flags.context != "" && flags.context != h.context {
			h.context = flags.context
			reslot = true
		}
		if len(pos) >= 2 && pos[1] != h.path {
			h.path = pos[1]
			reslot = true
		}
		if reslot {
			fmt.Printf("re-slotting %s -> %s (old slot left for other projects)\n", local, h.canonical())
			tracked = false
		}
	}
	mineRaw := stripHeader(content, spec)
	mineMasked, fullRegions, localVals := transformForCanonical(mineRaw)
	canon := h.canonical()

	// Guard: an untracked push into an already-occupied slot would clobber a
	// possibly-unrelated file. Stop and confirm, recommending a context.
	if !tracked && existsInHead(repo, canon) {
		theirsContent, _ := gitRaw(repo, "show", "HEAD:"+canon)
		pct := similarityPct(mineMasked, theirsContent)
		msg := fmt.Sprintf("slot %q already holds a file %d%% similar to yours.\n"+
			"  yes = same file, merge into this slot\n"+
			"  no  = different file (re-run with `-c <context>` to give it its own slot)\n"+
			"merge into the existing slot?", canon, pct)
		if !confirm(msg, flags.yes) {
			return fmt.Errorf("push cancelled; re-run with `-c <context>` to use a separate slot")
		}
	}

	canonical := mineMasked          // first push: full-mask empty, local-wins content present
	var base, theirs []byte
	if existsInHead(repo, canon) && tracked && h.sha != head {
		base, err = gitRaw(repo, "show", h.sha+":"+canon)
		if err != nil {
			return fmt.Errorf("fork base %s missing from canonical history", short(h.sha))
		}
		theirs, err = gitRaw(repo, "show", "HEAD:"+canon)
		if err != nil {
			return err
		}
		merged, _, err := merge3(mineMasked, base, theirs)
		if err != nil {
			return err
		}
		resolved := resolveLocalWins(merged, false)
		if hasConflict(resolved) {
			// real shared-code conflict: write markers locally, do not push
			if local2, _, ferr := finalLocal(resolved, fullRegions, localVals, mineRaw, base, theirs); ferr == nil {
				os.WriteFile(local, addHeader(local2, header{h.context, h.path, head}, spec), 0o644)
			}
			return fmt.Errorf("canonical moved since your fork and the merge conflicts — markers written to %s; resolve then push again", local)
		}
		canonical = resolved
	}

	// Compute the local restamp (with fallback) before committing, so nothing
	// is half-done; canonical stays free of full-mask content regardless.
	localFinal, usedFallback, err := finalLocal(canonical, fullRegions, localVals, mineRaw, base, theirs)
	if err != nil {
		return err
	}

	dest := filepath.Join(repo, canon)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dest, canonical, 0o644); err != nil {
		return err
	}
	if _, err := git(repo, "add", "--", canon); err != nil {
		return err
	}
	if st, _ := git(repo, "status", "--porcelain"); st == "" {
		fmt.Println("no changes to push")
		os.WriteFile(local, addHeader(localFinal, header{h.context, h.path, head}, spec), 0o644)
		return nil
	}
	if err := commit(repo, "update "+canon); err != nil {
		return err
	}
	newSha, _ := headSha(repo)
	pushToRemote(repo)
	if err := os.WriteFile(local, addHeader(localFinal, header{h.context, h.path, newSha}, spec), 0o644); err != nil {
		return err
	}
	if usedFallback {
		fmt.Fprintf(os.Stderr, "warning: @filesync regions no longer aligned; local file merged without them (local kept on conflict)\n")
	}
	fmt.Printf("pushed %s @ %s\n", canon, short(newSha))
	return nil
}

// similarityPct is a rough 0–100 similarity between two contents (100 = same),
// derived from the line-diff size, used to advise the occupied-slot guard.
func similarityPct(a, b []byte) int {
	d, _ := diffSize(a, b)
	total := len(strings.Split(string(a), "\n")) + len(strings.Split(string(b), "\n"))
	if total == 0 {
		return 100
	}
	if pct := 100 - (d*100)/total; pct > 0 {
		return pct
	}
	return 0
}

// adopt: stamp a header onto an existing, untracked local file that predates
// the tool. The body is left exactly as-is; only a header is added, recording
// the chosen base (default: canonical HEAD).
//
// To converge several copies that drifted before the tool existed: push the
// best copy as a seed, then `adopt --base <seed-sha>` every other copy at that
// same seed, then `push` each in turn. Because they share one recorded base,
// each push is a true 3-way merge against the seed, and non-overlapping edits
// combine without conflict.
func cmdAdopt(args []string) error {
	var base string
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--base" && i+1 < len(args) {
			base, i = args[i+1], i+1
			continue
		}
		rest = append(rest, args[i])
	}
	pos, flags := parseArgs(rest)
	if len(pos) < 1 {
		return fmt.Errorf("usage: filesync adopt [-c context] <file> [slot-path] [--base <sha>]")
	}
	local := pos[0]
	spec := cfg.specFor(local)
	content, err := os.ReadFile(local)
	if err != nil {
		return err
	}
	if _, ok := parseHeader(content, spec); ok {
		return fmt.Errorf("%s is already tracked (has an @sync header)", local)
	}
	h := header{context: flags.context, path: filepath.Base(local)}
	if len(pos) >= 2 {
		h.path = pos[1]
	}
	canon := h.canonical()
	ref, err := resolveRepo(filepath.Dir(local))
	if err != nil {
		return err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return err
	}
	if base == "" {
		if base, err = headSha(repo); err != nil {
			return err
		}
	} else if base, err = git(repo, "rev-parse", "--verify", base+"^{commit}"); err != nil {
		return fmt.Errorf("--base is not a commit in canonical")
	}
	h.sha = base
	if _, err := gitRaw(repo, "cat-file", "-e", base+":"+canon); err != nil {
		return fmt.Errorf("%s is not in canonical at %s — push a seed copy first, then adopt at that sha", canon, short(base))
	}
	if err := os.WriteFile(local, addHeader(content, h, spec), 0o644); err != nil {
		return err
	}
	fmt.Printf("adopted %s as %s, base %s — now `push` your version or `pull` canonical\n", local, canon, short(base))
	return nil
}

// --- plan: recommend a seed for converging drifted copies ---------------
//
// plan is read-only. It stats the candidate copies, strips any headers, and
// reports two signals: mtime (an age proxy for "closest to the ancestor") and
// centrality (total diff to all other copies — the structurally best seed).
// When they agree it picks; when they disagree it recommends centrality and
// leaves the choice to you. It never writes, merges, or touches canonical.

const ageNoiseWindow = time.Hour

// diffSize returns added+removed lines between two contents (git diff --numstat).
func diffSize(a, b []byte) (int, error) {
	ap, err := writeTemp(a)
	if err != nil {
		return 0, err
	}
	defer os.Remove(ap)
	bp, err := writeTemp(b)
	if err != nil {
		return 0, err
	}
	defer os.Remove(bp)
	// --no-index exits 1 when files differ; that is not an error here.
	out, _ := exec.Command("git", "diff", "--no-index", "--numstat", ap, bp).Output()
	f := strings.Fields(string(out))
	if len(f) < 2 {
		return 0, nil // identical, or binary ("-")
	}
	add, _ := strconv.Atoi(f[0])
	rem, _ := strconv.Atoi(f[1])
	return add + rem, nil
}

type planResult struct {
	seed        int    // index of recommended seed
	reason      string // human explanation
	ageReliable bool   // false when mtimes are clustered
	agree       bool   // oldest and most-central are the same copy
}

func choosePlan(mtimes []time.Time, dists []int) planResult {
	oldest, central := 0, 0
	min, max := mtimes[0], mtimes[0]
	for i := range mtimes {
		if mtimes[i].Before(mtimes[oldest]) {
			oldest = i
		}
		if dists[i] < dists[central] {
			central = i
		}
		if mtimes[i].Before(min) {
			min = mtimes[i]
		}
		if mtimes[i].After(max) {
			max = mtimes[i]
		}
	}
	if max.Sub(min) < ageNoiseWindow {
		return planResult{central, "timestamps are clustered (looks like a mass copy), so age is unreliable — using centrality", false, false}
	}
	if oldest == central {
		return planResult{oldest, "the oldest copy is also the most central", true, true}
	}
	reason := "oldest and most-central copies disagree — recommending the most-central (least total merging)"
	if dists[oldest] > dists[central]*2 {
		reason = "the oldest copy is a heavy outlier — recommending the most-central instead"
	}
	return planResult{central, reason, true, false}
}

// unsync stops a file from syncing: it removes the slot from canonical and
// untracks the local copy. The slot is shared, so this affects every project
// tracking it and confirms first (default no). The local file on disk is NOT
// deleted — only its @sync header is stripped.
func cmdUnsync(args []string) error {
	pos, flags := parseArgs(args)
	if len(pos) < 1 {
		return fmt.Errorf("usage: filesync unsync [-c context] <file-or-slot>")
	}
	arg := pos[0]
	h := header{context: flags.context, path: arg}
	local := ""
	if content, err := os.ReadFile(arg); err == nil {
		local = arg
		if hh, ok := parseHeader(content, cfg.specFor(arg)); ok {
			h = hh
		} else {
			h.path = filepath.Base(arg)
		}
	}
	canon := h.canonical()
	startDir := "."
	if local != "" {
		startDir = filepath.Dir(local)
	}
	ref, err := resolveRepo(startDir)
	if err != nil {
		return err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return err
	}
	if !existsInHead(repo, canon) {
		return fmt.Errorf("%s is not in canonical", canon)
	}
	if !confirm(fmt.Sprintf("remove %s from %s? this unsyncs it for EVERY project tracking it (your local file is kept)", canon, quoteRemote(ref.remote)), flags.yes) {
		return fmt.Errorf("unsync cancelled")
	}
	if _, err := git(repo, "rm", "-q", "--", canon); err != nil {
		return err
	}
	if err := commit(repo, "remove "+canon); err != nil {
		return err
	}
	pushToRemote(repo)
	// Untrack the local copy (strip the header) but keep the file on disk.
	if local != "" {
		if content, err := os.ReadFile(local); err == nil {
			spec := cfg.specFor(local)
			if _, ok := parseHeader(content, spec); ok {
				os.WriteFile(local, stripHeader(content, spec), 0o644)
			}
		}
	}
	fmt.Printf("unsynced %s from canonical — local file kept%s\n", canon, untrackedNote(local))
	return nil
}

func untrackedNote(local string) string {
	if local == "" {
		return ""
	}
	return " and untracked at " + local
}

// ls shows the canonical repo's files as a tree (via `tree` if present,
// otherwise a plain git listing).
func cmdLs(args []string) error {
	ref, err := resolveRepo(".")
	if err != nil {
		return err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return err
	}
	fmt.Printf("%s\n", quoteRemote(ref.remote))
	if _, err := exec.LookPath("tree"); err == nil {
		cmd := exec.Command("tree", "-a", "-I", ".git", "--noreport", repo)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	out, err := git(repo, "ls-files")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) == "" {
		fmt.Println("(empty)")
		return nil
	}
	fmt.Print(out)
	return nil
}

// maskedBodies returns each path's shared content (header + local regions out)
// and mtimes, for similarity/centrality.
func maskedBodies(paths []string) ([][]byte, []time.Time, error) {
	bodies := make([][]byte, len(paths))
	mtimes := make([]time.Time, len(paths))
	for i, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", p, err)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return nil, nil, err
		}
		masked, _, _ := transformForCanonical(stripHeader(raw, cfg.specFor(p)))
		bodies[i] = masked
		mtimes[i] = info.ModTime()
	}
	return bodies, mtimes, nil
}

func centrality(bodies [][]byte) []int {
	dists := make([]int, len(bodies))
	for i := range bodies {
		for j := range bodies {
			if i != j {
				d, _ := diffSize(bodies[i], bodies[j])
				dists[i] += d
			}
		}
	}
	return dists
}

// planAdvise is the read-only output: recommend a seed and the convergence order.
func planAdvise(canon string, paths []string) error {
	bodies, mtimes, err := maskedBodies(paths)
	if err != nil {
		return err
	}
	dists := centrality(bodies)
	res := choosePlan(mtimes, dists)
	order := make([]int, len(paths))
	for i := range order {
		order[i] = i
	}
	sort.Slice(order, func(a, b int) bool { return mtimes[order[a]].Before(mtimes[order[b]]) })

	fmt.Printf("plan for %s across %d copies (headers/local regions ignored):\n\n", canon, len(paths))
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "  copy\tlast modified\tdistance\t")
	for _, i := range order {
		tag := ""
		if i == res.seed {
			tag = "  <- recommended seed"
		}
		fmt.Fprintf(w, "  %s\t%s\t%d\t%s\n", paths[i], mtimes[i].Format("2006-01-02 15:04"), dists[i], tag)
	}
	w.Flush()
	fmt.Printf("\n%s\nrecommended seed: %s\n\n", res.reason, paths[res.seed])
	fmt.Println("run `filesync plan ... --run` to walk through")
	fmt.Println("the convergence one copy at a time.")
	return nil
}

type planStatus int

const (
	planStepped planStatus = iota
	planDone
	planBlocked
)

// cmdPlan: read-only advice by default; an interactive convergence driver when
// cmdPlan: read-only advice by default; an interactive convergence driver with
// --run (or --yes to auto-drive for scripts). Driving does one step per pass,
// re-classifying each copy from its header every time, so re-running resumes
// statelessly. Falls back to advice when no repo is resolvable.
func cmdPlan(args []string) error {
	pos, flags := parseArgs(args)
	if len(pos) < 2 {
		return fmt.Errorf("usage: filesync plan <slot> <copy> <copy> [copy...]   (add --run to walk through)")
	}
	canon, paths := pos[0], pos[1:]
	if !flags.run && !flags.yes {
		return planAdvise(canon, paths) // read-only advice
	}
	if _, err := resolveRepo(filepath.Dir(paths[0])); err != nil {
		fmt.Println("(no repo configured — showing advice only)")
		return planAdvise(canon, paths)
	}
	pause := flags.run && !flags.yes // --run walks through; --yes auto-drives
	for {
		st, err := planStep(canon, paths, flags.yes, pause)
		if err != nil {
			return err
		}
		switch st {
		case planDone:
			return nil
		case planBlocked:
			if !pause {
				return fmt.Errorf("conflict pending — resolve the markers, then re-run the same `filesync plan` command")
			}
			if !waitEnter("resolve the conflict above, then press enter to continue (Ctrl-C to stop) ") {
				return nil
			}
		case planStepped:
			if pause && !waitEnter("press enter to continue (Ctrl-C to stop) ") {
				return nil
			}
		}
	}
}

// waitEnter prompts and waits for a line; returns false on EOF (no input),
// so a --run in a non-interactive context stops cleanly instead of looping.
func waitEnter(prompt string) bool {
	fmt.Fprint(os.Stderr, prompt)
	_, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return err == nil
}

type planItem struct {
	path    string
	tracked bool
	pct     int
}

// planStep performs at most one convergence step and reports status. It always
// re-reads every copy's header, so it is idempotent: converged copies are
// skipped, and a re-run picks up wherever the files now stand.
func planStep(canon string, paths []string, autoYes, interactive bool) (planStatus, error) {
	ref, err := resolveRepo(filepath.Dir(paths[0]))
	if err != nil {
		return planBlocked, err
	}
	repo := ref.path
	if err := syncFromRemote(repo); err != nil {
		return planBlocked, err
	}
	slotExists := existsInHead(repo, canon)
	head := ""
	if slotExists {
		if head, err = headSha(repo); err != nil {
			return planBlocked, err
		}
	}

	var pending []planItem
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			return planBlocked, fmt.Errorf("%s: %w", p, err)
		}
		if hasConflict(raw) {
			fmt.Printf("conflict markers still in %s — resolve them before continuing\n", p)
			return planBlocked, nil
		}
		spec := cfg.specFor(p)
		h, tracked := parseHeader(raw, spec)
		if tracked && h.canonical() == canon && h.sha == head {
			continue // converged
		}
		pct := 0
		if slotExists {
			theirs, _ := gitRaw(repo, "show", "HEAD:"+canon)
			masked, _, _ := transformForCanonical(stripHeader(raw, spec))
			pct = similarityPct(masked, theirs)
		}
		pending = append(pending, planItem{p, tracked, pct})
	}
	if len(pending) == 0 {
		fmt.Println("all copies converged")
		return planDone, nil
	}

	// Seed step (no canonical slot yet): pick the copy that establishes it.
	if !slotExists {
		bodies, mtimes, err := maskedBodies(paths)
		if err != nil {
			return planBlocked, err
		}
		seed := paths[choosePlan(mtimes, centrality(bodies)).seed]
		if interactive && !autoYes {
			if c := promptPick("pick the seed (establishes canonical)", pending, seed); c != "" {
				seed = c
			} else {
				fmt.Println("stopped; re-run to resume")
				return planDone, nil
			}
		} else {
			fmt.Printf("seeding canonical from %s\n", seed)
		}
		if err := cmdPush([]string{seed, canon}); err != nil {
			return planBlocked, err
		}
		return planStepped, nil
	}

	// Merge step: recommend the copy closest to canonical (easiest), show all.
	pick := pending[0]
	for _, it := range pending {
		if it.pct > pick.pct {
			pick = it
		}
	}
	chosen := pick.path
	if interactive && !autoYes {
		if c := promptPick("pick the next copy to merge", pending, pick.path); c != "" {
			chosen = c
		} else {
			fmt.Println("stopped; re-run to resume")
			return planDone, nil
		}
	} else {
		fmt.Printf("merging %s (%d%% similar)\n", chosen, pick.pct)
	}

	raw, _ := os.ReadFile(chosen)
	spec := cfg.specFor(chosen)
	if _, tracked := parseHeader(raw, spec); !tracked {
		if err := cmdAdopt([]string{chosen, canon, "--base", head}); err != nil {
			return planBlocked, err
		}
	}
	if err := cmdPush([]string{chosen}); err != nil {
		fmt.Printf("merging %s hit a conflict — resolve the markers in it, then continue\n", chosen)
		return planBlocked, nil
	}
	return planStepped, nil
}

// promptPick shows the pending copies with their similarity and reads a choice;
// empty input takes the recommended default, "s" skips/stops.
func promptPick(prompt string, items []planItem, recommended string) string {
	fmt.Fprintf(os.Stderr, "\n%s:\n", prompt)
	for i, it := range items {
		tag := ""
		if it.path == recommended {
			tag = "  (recommended)"
		}
		fmt.Fprintf(os.Stderr, "  %d) %s — %d%% similar%s\n", i+1, it.path, it.pct, tag)
	}
	fmt.Fprintf(os.Stderr, "choose [1-%d, enter=recommended, s=stop]: ", len(items))
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil { // EOF / no real input: stop rather than act
		return ""
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return recommended
	}
	if line == "s" || line == "stop" {
		return ""
	}
	if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(items) {
		return items[n-1].path
	}
	return recommended
}

func usage() {
	fmt.Fprint(os.Stderr, `filesync — sync single files across projects through one canonical git repo

usage:
  filesync init -g <remote>          set the global base repo to a remote
  filesync init <remote>             write filesync.config.toml so this project syncs to <remote>
  filesync push [-c ctx] <file> [slot-path]  send local copy up to canonical (creates it if new)
  filesync pull [-c ctx] <file> [dest]       fetch (if absent), merge (if tracked),
                                     or offer to adopt (if an untracked copy)
  filesync adopt [-c ctx] <file> [slot-path] [--base <sha>]
                                     explicitly stamp a header onto a drifted copy
  filesync plan <slot> <copies...>   advise which copy to seed from (read-only);
                                     add --run to walk through convergence,
                                     or --yes to auto-drive it
  filesync unsync [-c ctx] <file>    stop syncing a file: remove its slot from canonical
                                     (affects every project) and untrack it — local file kept
  filesync ls                        show the canonical repo's files as a tree
  filesync config [--init]           show the config path, or scaffold a default config.toml

comment style per file extension is configurable (TOML); built-in defaults cover
common languages. config lives at $FILESYNC_CONFIG, else $XDG_CONFIG_HOME/filesync/config.toml.

local regions (markers shared, recognized in any comment style):
  "<c> @filesync disable" ... "<c> @filesync enable" (block), "<c> @filesync ignore"
    (next line): fully local — never pushed, never merged, never in conflict.
  "<c> @filesync local-start" ... "<c> @filesync local-end" (block),
    "<c> @filesync local-line" (next line): merges normally, but the local side
    wins on a conflicting line — names propagate, values stay per-project.
    Optional redaction on a block: "local-start =" stores key + placeholder in
    canonical (real value kept local); "local-start r/PAT/" uses a regex
    delimiter. Redaction also lets new names propagate even next to overrides.

to converge copies that drifted before the tool: push the best one as a seed,
adopt every other copy at that seed sha, then push each in turn.

repo resolution: a file's repo is the nearest filesync.config.toml (by remote),
else the global base repo (set with init -g). With neither, there is no repo and
commands error. On pull, if a file is missing in the project repo but present in
base, you're prompted to hard-copy it into the project repo (default no).
$FILESYNC_REPO overrides resolution for quick one-offs. Each repo is a local
clone under $XDG_DATA_HOME/filesync/repos, one per remote (slug + short hash).
`)
}

func cmdConfig(args []string) error {
	path := configPath()
	if len(args) > 0 && args[0] == "--init" {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("config already exists at %s", path)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		var b strings.Builder
		d := defaultConfig()
		fmt.Fprintf(&b, "# filesync comment styles by file extension.\n")
		fmt.Fprintf(&b, "# default is used for any extension not listed below.\n\n")
		fmt.Fprintf(&b, "[default]\nprefix = %q\n\n[comments]\n", d.Default.Prefix)
		exts := make([]string, 0, len(d.Comments))
		for e := range d.Comments {
			exts = append(exts, e)
		}
		sort.Strings(exts)
		for _, e := range exts {
			s := d.Comments[e]
			if s.Suffix == "" {
				fmt.Fprintf(&b, "%s = { prefix = %q }\n", e, s.Prefix)
			} else {
				fmt.Fprintf(&b, "%s = { prefix = %q, suffix = %q }\n", e, s.Prefix, s.Suffix)
			}
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote default config to %s\n", path)
		return nil
	}
	fmt.Printf("config path: %s\n", path)
	if _, err := os.Stat(path); err != nil {
		fmt.Println("(no file yet — built-in defaults in use; run `filesync config --init` to create one)")
	}
	return nil
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cfg = loadConfig()
	var err error
	switch os.Args[1] {
	case "init":
		err = cmdInit(os.Args[2:])
	case "config":
		err = cmdConfig(os.Args[2:])
	case "get": // alias: pull handles the no-local-file fetch case
		err = cmdPull(os.Args[2:])
	case "adopt":
		err = cmdAdopt(os.Args[2:])
	case "unsync":
		err = cmdUnsync(os.Args[2:])
	case "ls", "tree":
		err = cmdLs(os.Args[2:])
	case "plan":
		err = cmdPlan(os.Args[2:])
	case "pull":
		err = cmdPull(os.Args[2:])
	case "push":
		err = cmdPush(os.Args[2:])
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
