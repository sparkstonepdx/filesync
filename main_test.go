package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// --- pure-function unit tests -------------------------------------------

var lineTS = commentSpec{Prefix: "//"}

func TestHeaderRoundTrip(t *testing.T) {
	h := header{path: "lib/parse.ts", sha: "a1b2c3d4e5f6"}
	body := []byte("export const x = 1\n")
	stamped := addHeader(body, h, lineTS)

	got, ok := parseHeader(stamped, lineTS)
	if !ok {
		t.Fatal("parseHeader did not find the stamped header")
	}
	if got != h {
		t.Fatalf("round trip mismatch: got %+v want %+v", got, h)
	}
	if s := stripHeader(stamped, lineTS); string(s) != string(body) {
		t.Fatalf("stripHeader did not recover the exact body: %q", s)
	}
}

func TestParseHeaderVariants(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"// @sync a.ts sha=deadbeef\nx", true},
		{"//@sync a.ts sha=DEADBEEF\nx", true},          // no space, uppercase hex
		{"//\t@sync  path/b.ts   sha=abc123\n", true},   // tabs and extra spaces
		{"// not a header\nx", false},                   // not a sync header
		{"const s = '// @sync a.ts sha=ab'\nx", false},  // not at line start
		{"// @sync a.ts sha=nothex!!\n", false},         // invalid sha chars
	}
	for _, c := range cases {
		if _, ok := parseHeader([]byte(c.in), lineTS); ok != c.want {
			t.Errorf("parseHeader(%q) = %v, want %v", c.in, ok, c.want)
		}
	}
}

func TestStripHeaderNoop(t *testing.T) {
	body := []byte("no header here\nsecond line\n")
	if s := stripHeader(body, lineTS); string(s) != string(body) {
		t.Fatalf("stripHeader altered headerless content: %q", s)
	}
}

func TestBlockCommentRoundTrip(t *testing.T) {
	spec := commentSpec{Prefix: "<!--", Suffix: "-->"}
	h := header{path: "page.html", sha: "abc1234"}
	body := []byte("<div>hello</div>\n")
	stamped := addHeader(body, h, spec)
	if !strings.Contains(string(stamped), "<!-- @sync page.html sha=abc1234 -->") {
		t.Fatalf("block header not formatted as expected: %q", stamped)
	}
	got, ok := parseHeader(stamped, spec)
	if !ok || got != h {
		t.Fatalf("block header round trip failed: ok=%v got=%+v", ok, got)
	}
	if s := stripHeader(stamped, spec); string(s) != string(body) {
		t.Fatalf("block strip did not recover body: %q", s)
	}
}

func TestShebangPreserved(t *testing.T) {
	spec := commentSpec{Prefix: "#"}
	body := []byte("#!/usr/bin/env python3\nprint('hi')\n")
	stamped := addHeader(body, header{path: "tool.py", sha: "abc1234"}, spec)
	// shebang must remain the very first line
	if !bytes.HasPrefix(stamped, []byte("#!/usr/bin/env python3\n")) {
		t.Fatalf("shebang was displaced: %q", stamped)
	}
	if !strings.Contains(string(stamped), "\n# @sync tool.py sha=abc1234\n") {
		t.Fatalf("header not placed after shebang: %q", stamped)
	}
	if got, ok := parseHeader(stamped, spec); !ok || got.path != "tool.py" {
		t.Fatalf("parse after shebang failed: ok=%v got=%+v", ok, got)
	}
	if s := stripHeader(stamped, spec); string(s) != string(body) {
		t.Fatalf("strip did not restore original (with shebang): %q", s)
	}
}

func TestSpecFor(t *testing.T) {
	c := defaultConfig()
	cases := map[string]commentSpec{
		"a.ts":         {Prefix: "//"},
		"b.py":         {Prefix: "#"},
		"c.html":       {Prefix: "<!--", Suffix: "-->"},
		"d.css":        {Prefix: "/*", Suffix: "*/"},
		"e.sql":        {Prefix: "--"},
		"Makefile":     {Prefix: "#"},
		"weird.xyz":    {Prefix: "//"}, // falls back to default
		"UPPER.TS":     {Prefix: "//"}, // case-insensitive
	}
	for path, want := range cases {
		if got := c.specFor(path); got != want {
			t.Errorf("specFor(%q) = %+v, want %+v", path, got, want)
		}
	}
}

func TestConfigOverlay(t *testing.T) {
	cfgFile := filepath.Join(t.TempDir(), "config.toml")
	write(t, cfgFile, `
default = { prefix = ";" }
[comments]
foo = { prefix = "REM" }
ts = { prefix = "//", suffix = "<<" }
`)
	t.Setenv("FILESYNC_CONFIG", cfgFile)
	c := loadConfig()
	if got := c.specFor("x.foo"); got.Prefix != "REM" {
		t.Errorf("custom ext not loaded: %+v", got)
	}
	if got := c.specFor("x.ts"); got.Suffix != "<<" {
		t.Errorf("override of built-in ext failed: %+v", got)
	}
	if got := c.specFor("x.unknown"); got.Prefix != ";" {
		t.Errorf("custom default not applied: %+v", got)
	}
	// untouched built-in still present
	if got := c.specFor("x.py"); got.Prefix != "#" {
		t.Errorf("built-in default lost after overlay: %+v", got)
	}
}

func TestMerge3CleanDistinctLines(t *testing.T) {
	base := []byte("a\nb\nc\n")
	mine := []byte("a\nb\nc\nMINE\n")     // line added at end
	theirs := []byte("THEIRS\na\nb\nc\n") // line added at start
	merged, conflict, err := merge3(mine, base, theirs)
	if err != nil {
		t.Fatal(err)
	}
	if conflict {
		t.Fatalf("unexpected conflict: %q", merged)
	}
	if !strings.Contains(string(merged), "MINE") || !strings.Contains(string(merged), "THEIRS") {
		t.Fatalf("clean merge dropped a side: %q", merged)
	}
}

func TestMerge3Conflict(t *testing.T) {
	base := []byte("a\nLINE\nc\n")
	mine := []byte("a\nMINE\nc\n")
	theirs := []byte("a\nTHEIRS\nc\n")
	merged, conflict, err := merge3(mine, base, theirs)
	if err != nil {
		t.Fatal(err)
	}
	if !conflict {
		t.Fatal("expected a conflict on the same line")
	}
	if !strings.Contains(string(merged), "<<<<<<<") {
		t.Fatalf("no conflict markers present: %q", merged)
	}
}

// --- integration tests (drive the commands against a temp canonical) ----

func setupRepo(t *testing.T) {
	t.Helper()
	t.Setenv("FILESYNC_REPO", filepath.Join(t.TempDir(), "canonical"))
	if err := cmdInit(nil); err != nil {
		t.Fatalf("init: %v", err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func body(t *testing.T, path string) string { return string(stripHeader(read(t, path), lineTS)) }

func TestLifecyclePushGetPull(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()

	a := filepath.Join(dir, "a", "parse.ts")
	write(t, a, "v1\n")
	if err := cmdPush([]string{a, "parse.ts"}); err != nil {
		t.Fatalf("push: %v", err)
	}
	if _, ok := parseHeader(read(t, a), lineTS); !ok {
		t.Fatal("push did not stamp a header on the local file")
	}

	b := filepath.Join(dir, "b", "parse.ts")
	if err := cmdPull([]string{"parse.ts", b}); err != nil {
		t.Fatalf("get: %v", err)
	}
	if body(t, b) != "v1\n" {
		t.Fatalf("get produced wrong body: %q", body(t, b))
	}

	// B hardens the file and pushes it back.
	hb, _ := parseHeader(read(t, b), lineTS)
	write(t, b, "// @sync parse.ts sha="+hb.sha+"\nv1\nedge-case\n")
	if err := cmdPush([]string{b}); err != nil {
		t.Fatalf("push b: %v", err)
	}

	// A pulls and should gain B's hardening cleanly.
	if err := cmdPull([]string{a}); err != nil {
		t.Fatalf("pull a: %v", err)
	}
	if got := body(t, a); !strings.Contains(got, "edge-case") {
		t.Fatalf("A did not receive the hardening: %q", got)
	}
	// Pulling again is a no-op and must not error.
	if err := cmdPull([]string{a}); err != nil {
		t.Fatalf("second pull: %v", err)
	}
}

// The headline case: copies that drifted before the tool existed, converged
// by adopting them all at one seed sha.
func TestAdoptConvergesPreexistingDivergence(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()

	// A is chosen as the seed and pushed first.
	a := filepath.Join(dir, "a", "util.ts")
	write(t, a, "common\nA-line\n")
	if err := cmdPush([]string{a, "util.ts"}); err != nil {
		t.Fatalf("seed push: %v", err)
	}
	ha, _ := parseHeader(read(t, a), lineTS)
	seed := ha.sha

	// B and C are pre-existing, header-less, drifted copies.
	b := filepath.Join(dir, "b", "util.ts")
	c := filepath.Join(dir, "c", "util.ts")
	write(t, b, "common\nA-line\nB-extra\n")  // B appended a line
	write(t, c, "C-header\ncommon\nA-line\n") // C prepended a line

	// Adopt BOTH at the same seed before pushing either.
	if err := cmdAdopt([]string{b, "util.ts", "--base", seed}); err != nil {
		t.Fatalf("adopt b: %v", err)
	}
	if err := cmdAdopt([]string{c, "util.ts", "--base", seed}); err != nil {
		t.Fatalf("adopt c: %v", err)
	}

	if err := cmdPush([]string{b}); err != nil {
		t.Fatalf("push b: %v", err)
	}
	// C's push is a real 3-way merge of B's and C's edits against the seed.
	if err := cmdPush([]string{c}); err != nil {
		t.Fatalf("push c: %v", err)
	}

	// Everyone converges: pull A and confirm all three divergences survive.
	if err := cmdPull([]string{a}); err != nil {
		t.Fatalf("pull a: %v", err)
	}
	got := body(t, a)
	for _, want := range []string{"A-line", "B-extra", "C-header"} {
		if !strings.Contains(got, want) {
			t.Fatalf("convergence lost %q; final body:\n%s", want, got)
		}
	}
}

func TestAdoptRejectsTrackedFile(t *testing.T) {
	setupRepo(t)
	f := filepath.Join(t.TempDir(), "x.ts")
	write(t, f, "// @sync x.ts sha=deadbeef\nbody\n")
	if err := cmdAdopt([]string{f}); err == nil {
		t.Fatal("adopt should refuse a file that already has a header")
	}
}

func TestAdoptRejectsMissingCanonicalPath(t *testing.T) {
	setupRepo(t)
	f := filepath.Join(t.TempDir(), "ghost.ts")
	write(t, f, "no header, not in canonical\n")
	if err := cmdAdopt([]string{f, "ghost.ts"}); err == nil {
		t.Fatal("adopt should refuse when the path is absent from canonical")
	}
}

func TestDiffSize(t *testing.T) {
	if d, _ := diffSize([]byte("a\nb\nc\n"), []byte("a\nb\nc\n")); d != 0 {
		t.Fatalf("identical files should have distance 0, got %d", d)
	}
	if d, _ := diffSize([]byte("a\nb\nc\n"), []byte("a\nX\nc\n")); d == 0 {
		t.Fatal("differing files should have nonzero distance")
	}
}

func TestChoosePlanAgree(t *testing.T) {
	now := time.Now()
	mtimes := []time.Time{now.Add(-72 * time.Hour), now.Add(-2 * time.Hour), now}
	dists := []int{10, 50, 60} // oldest is also most central
	r := choosePlan(mtimes, dists)
	if !r.agree || r.seed != 0 {
		t.Fatalf("expected agree on index 0, got %+v", r)
	}
}

func TestChoosePlanDisagreeOutlier(t *testing.T) {
	now := time.Now()
	mtimes := []time.Time{now.Add(-72 * time.Hour), now.Add(-2 * time.Hour), now}
	dists := []int{200, 30, 80} // oldest (0) is a heavy outlier; central is 1
	r := choosePlan(mtimes, dists)
	if r.agree {
		t.Fatal("expected disagreement")
	}
	if r.seed != 1 {
		t.Fatalf("expected centrality to win (index 1), got %d", r.seed)
	}
	if !strings.Contains(r.reason, "outlier") {
		t.Fatalf("expected outlier reasoning, got %q", r.reason)
	}
}

func TestChoosePlanClusteredUsesCentrality(t *testing.T) {
	base := time.Now()
	// all within a few minutes -> age unreliable
	mtimes := []time.Time{base, base.Add(2 * time.Minute), base.Add(5 * time.Minute)}
	dists := []int{90, 40, 70}
	r := choosePlan(mtimes, dists)
	if r.ageReliable {
		t.Fatal("clustered timestamps should be flagged unreliable")
	}
	if r.seed != 1 {
		t.Fatalf("expected centrality pick (index 1), got %d", r.seed)
	}
}

func TestPlanIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "a", "f.ts")
	p2 := filepath.Join(dir, "b", "f.ts")
	write(t, p1, "common\nA\n")
	write(t, p2, "common\nB\nextra\n")
	// give them distinct mtimes so plan doesn't hit the clustered branch
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(p1, old, old); err != nil {
		t.Fatal(err)
	}
	before1, before2 := read(t, p1), read(t, p2)
	if err := cmdPlan([]string{"f.ts", p1, p2}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	if string(read(t, p1)) != string(before1) || string(read(t, p2)) != string(before2) {
		t.Fatal("plan must not modify any copy")
	}
}

// --- stage 2: repos (base, project config, promotion) -------------------

// bareRemote creates a bare git repo seeded with one commit, usable as a remote
// that clones cleanly (no empty-repo edge cases).
func bareRemote(t *testing.T) string {
	t.Helper()
	bare := t.TempDir()
	if _, err := git("", "init", "--bare", "-q", bare); err != nil {
		t.Fatal(err)
	}
	seed := t.TempDir()
	if _, err := git("", "clone", "-q", bare, seed); err != nil {
		t.Fatal(err)
	}
	if _, err := git(seed, "-c", "user.name=x", "-c", "user.email=x@x", "commit", "--allow-empty", "-q", "-m", "init"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(seed, "push", "-q", "origin", "HEAD"); err != nil {
		t.Fatal(err)
	}
	return bare
}

// stage2Env isolates caches/config under temp dirs and clears FILESYNC_REPO so
// real resolution (project config / base) is exercised.
func stage2Env(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("FILESYNC_REPO", "")
	cfg = defaultConfig()
}

func TestNoBaseNoResolution(t *testing.T) {
	stage2Env(t) // clears FILESYNC_REPO, no base set, no project config
	dir := t.TempDir()
	f := filepath.Join(dir, "x.ts")
	write(t, f, "export const X = 1\n")
	if err := cmdPush([]string{f}); err == nil {
		t.Fatal("push with no base and no project config should fail, not use a local folder")
	}
	// init with no remote and no FILESYNC_REPO is also an error.
	if err := cmdInit(nil); err == nil {
		t.Fatal("bare init without a remote should fail")
	}
}

func TestRemoteSlugAndCacheAreInjective(t *testing.T) {
	// Two remotes that slug identically must still get distinct cache dirs.
	a := cacheDir("https://github.com/a/b-c.git")
	b := cacheDir("https://github.com/a-b/c.git")
	if a == b {
		t.Fatalf("distinct remotes collided to one cache dir: %q", a)
	}
	if !strings.Contains(filepath.Base(a), "-") {
		t.Fatalf("cache dir should carry a hash suffix: %q", a)
	}
}

func TestResolveBaseVsProjectConfig(t *testing.T) {
	stage2Env(t)
	baseRem := bareRemote(t)
	projRem := bareRemote(t)
	if err := cmdInit([]string{"-g", baseRem}); err != nil {
		t.Fatalf("init -g: %v", err)
	}

	// A project with no config pushes to base.
	p1 := t.TempDir()
	f1 := filepath.Join(p1, "shared.ts")
	write(t, f1, "base-file\n")
	if err := cmdPush([]string{f1}); err != nil {
		t.Fatalf("push to base: %v", err)
	}
	if got := string(read(t, filepath.Join(cacheDir(baseRem), "shared.ts"))); got != "base-file\n" {
		t.Fatalf("file did not land in base cache: %q", got)
	}

	// A project whose config names projRem pushes there, not to base.
	p2 := t.TempDir()
	write(t, filepath.Join(p2, "filesync.config.toml"), "remote = "+strconv.Quote(projRem)+"\n")
	f2 := filepath.Join(p2, "shared.ts")
	write(t, f2, "project-file\n")
	if err := cmdPush([]string{f2}); err != nil {
		t.Fatalf("push to project: %v", err)
	}
	if got := string(read(t, filepath.Join(cacheDir(projRem), "shared.ts"))); got != "project-file\n" {
		t.Fatalf("file did not land in project cache: %q", got)
	}
	// base cache must NOT have the project's file content.
	if _, err := os.Stat(filepath.Join(cacheDir(baseRem), "shared.ts")); err == nil {
		if got := string(read(t, filepath.Join(cacheDir(baseRem), "shared.ts"))); got == "project-file\n" {
			t.Fatal("project file leaked into base cache")
		}
	}
}

func TestPromotionPromptCancelsByDefault(t *testing.T) {
	stage2Env(t)
	baseRem := bareRemote(t)
	projRem := bareRemote(t)
	if err := cmdInit([]string{"-g", baseRem}); err != nil {
		t.Fatal(err)
	}

	// Push a file to base from a no-config project.
	bp := t.TempDir()
	bf := filepath.Join(bp, "tool.sh")
	write(t, bf, "echo base\n")
	if err := cmdPush([]string{bf}); err != nil {
		t.Fatal(err)
	}

	// Bring that tracked file into a project whose config points at projRem.
	pp := t.TempDir()
	write(t, filepath.Join(pp, "filesync.config.toml"), "remote = "+strconv.Quote(projRem)+"\n")
	pf := filepath.Join(pp, "tool.sh")
	write(t, pf, string(read(t, bf))) // same content incl. base header

	// Pull with no --yes: prompt defaults to N (no stdin -> EOF), so it cancels.
	before := string(read(t, pf))
	if err := cmdPull([]string{pf}); err == nil {
		t.Fatal("promotion should be cancelled by default")
	}
	if string(read(t, pf)) != before {
		t.Fatal("cancelled promotion modified the local file")
	}
	if _, err := os.Stat(filepath.Join(cacheDir(projRem), "tool.sh")); err == nil {
		t.Fatal("cancelled promotion still wrote into the project repo")
	}
}

func TestPromotionPromptYesRehomes(t *testing.T) {
	stage2Env(t)
	baseRem := bareRemote(t)
	projRem := bareRemote(t)
	if err := cmdInit([]string{"-g", baseRem}); err != nil {
		t.Fatal(err)
	}
	bp := t.TempDir()
	bf := filepath.Join(bp, "tool.sh")
	write(t, bf, "echo base\n")
	if err := cmdPush([]string{bf}); err != nil {
		t.Fatal(err)
	}
	pp := t.TempDir()
	write(t, filepath.Join(pp, "filesync.config.toml"), "remote = "+strconv.Quote(projRem)+"\n")
	pf := filepath.Join(pp, "tool.sh")
	write(t, pf, string(read(t, bf)))

	if err := cmdPull([]string{pf, "--yes"}); err != nil {
		t.Fatalf("promotion with --yes failed: %v", err)
	}
	// File is now in the project repo, and its header sha grounds there.
	if got := string(read(t, filepath.Join(cacheDir(projRem), "tool.sh"))); got != "echo base\n" {
		t.Fatalf("promoted content wrong in project cache: %q", got)
	}
	h, ok := parseHeader(read(t, pf), commentSpec{Prefix: "#"})
	if !ok {
		t.Fatal("promoted file lost its header")
	}
	if _, err := gitRaw(cacheDir(projRem), "cat-file", "-e", h.sha+":tool.sh"); err != nil {
		t.Fatalf("promoted header sha does not ground in project repo: %v", err)
	}
}

func TestInitGlobalPreservesCommentConfig(t *testing.T) {
	stage2Env(t)
	// Pre-write a global config with a custom comment style.
	cfgFile := configPath()
	os.MkdirAll(filepath.Dir(cfgFile), 0o755)
	write(t, cfgFile, "[comments]\nfoo = { prefix = \"REM\" }\n")
	cfg = loadConfig()

	rem := bareRemote(t)
	if err := cmdInit([]string{"-g", rem}); err != nil {
		t.Fatal(err)
	}
	// Reload from disk: base set AND the custom comment style survived.
	reloaded := loadConfig()
	if reloaded.Base.Remote != rem {
		t.Fatalf("base not persisted: %+v", reloaded.Base)
	}
	if reloaded.specFor("x.foo").Prefix != "REM" {
		t.Fatalf("custom comment style dropped by init -g: %+v", reloaded.specFor("x.foo"))
	}
}

// pull on an untracked local file that matches a canonical slot offers to adopt
// it (default no), and binds it on yes.
func TestPullAdoptsUntrackedCopy(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()

	a := filepath.Join(dir, "a", "utils.ts")
	write(t, a, "export const X = 1\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}

	// B is an untracked copy at the same basename.
	b := filepath.Join(dir, "b", "utils.ts")
	write(t, b, "export const X = 1\nexport const Y = 2\n")

	// Default (no stdin) -> declines; file stays untracked.
	if err := cmdPull([]string{b}); err == nil {
		t.Fatal("pull on an untracked copy should decline by default")
	}
	if _, ok := parseHeader(read(t, b), commentSpec{Prefix: "//"}); ok {
		t.Fatal("declined adopt should not have stamped a header")
	}

	// With --yes it adopts: header stamped, content preserved.
	if err := cmdPull([]string{b, "--yes"}); err != nil {
		t.Fatalf("pull --yes should adopt: %v", err)
	}
	h, ok := parseHeader(read(t, b), commentSpec{Prefix: "//"})
	if !ok || h.canonical() != "utils.ts" {
		t.Fatalf("adopt did not bind to the slot: ok=%v %+v", ok, h)
	}
	if !strings.Contains(string(read(t, b)), "Y = 2") {
		t.Fatal("adopt should preserve local content")
	}
}

// pull with no local file falls back to fetch (former get).
func TestPullFetchesWhenAbsent(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()
	a := filepath.Join(dir, "a", "thing.ts")
	write(t, a, "export const Z = 9\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "b", "thing.ts")
	if err := cmdPull([]string{"thing.ts", dest}); err != nil {
		t.Fatalf("pull should fetch an absent file: %v", err)
	}
	if got := body(t, dest); got != "export const Z = 9\n" {
		t.Fatalf("fetched content wrong: %q", got)
	}
}

// plan --yes drives convergence end to end: a seed plus several drifted copies
// all become tracked at canonical HEAD, and re-running is a no-op.
func TestPlanDriveConverges(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()
	mk := func(name, body string) string {
		p := filepath.Join(dir, name, "conf.sh")
		write(t, p, body)
		return p
	}
	a := mk("a", "shared\nkey=a\ncommon\n")
	b := mk("b", "shared\nkey=b\ncommon\nextra_b\n")
	c := mk("c", "shared\nkey=c\ncommon\n")

	// Auto-drive: seeds from the recommended copy, merges the rest.
	if err := cmdPlan([]string{"--yes", "conf.sh", a, b, c}); err != nil {
		t.Fatalf("plan --yes drive: %v", err)
	}
	// All three now tracked at canonical HEAD.
	repo := os.Getenv("FILESYNC_REPO")
	head, _ := headSha(repo)
	for _, p := range []string{a, b, c} {
		h, ok := parseHeader(read(t, p), commentSpec{Prefix: "#"})
		if !ok {
			t.Fatalf("%s did not get tracked", p)
		}
		if h.canonical() != "conf.sh" {
			t.Fatalf("%s bound to wrong slot: %q", p, h.canonical())
		}
		if h.sha != head {
			t.Fatalf("%s not converged to HEAD (%s vs %s)", p, short(h.sha), short(head))
		}
	}
	// b's unique line survived into canonical.
	if !strings.Contains(string(read(t, filepath.Join(repo, "conf.sh"))), "extra_b") {
		t.Fatal("b's content did not converge into canonical")
	}
	// Re-running is a clean no-op (idempotent).
	if err := cmdPlan([]string{"--yes", "conf.sh", a, b, c}); err != nil {
		t.Fatalf("re-run should be a no-op: %v", err)
	}
}

// plan with no repo and no drive flags is read-only advice.
func TestPlanAdviseReadOnlyWithoutRepo(t *testing.T) {
	t.Setenv("FILESYNC_REPO", "")
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg = defaultConfig()
	dir := t.TempDir()
	p1 := filepath.Join(dir, "a.ts")
	p2 := filepath.Join(dir, "b.ts")
	write(t, p1, "x\n")
	write(t, p2, "y\n")
	b1, b2 := string(read(t, p1)), string(read(t, p2))
	// No --run/--yes and no repo: advice only, writes nothing.
	if err := cmdPlan([]string{"slot.ts", p1, p2}); err != nil {
		t.Fatalf("advise: %v", err)
	}
	if string(read(t, p1)) != b1 || string(read(t, p2)) != b2 {
		t.Fatal("advise path modified files")
	}
}

// push -c on an already-tracked file re-slots it to the new context, leaving
// the old slot in place for other projects.
func TestPushReslotsTrackedFile(t *testing.T) {
	setupRepo(t)
	repo := os.Getenv("FILESYNC_REPO")
	dir := t.TempDir()
	f := filepath.Join(dir, "Makefile")
	write(t, f, "all:\n\techo hi\n")

	if err := cmdPush([]string{f}); err != nil { // -> Makefile
		t.Fatal(err)
	}
	if err := cmdPush([]string{"-c", "deno", f}); err != nil { // re-slot -> deno/Makefile
		t.Fatalf("re-slot push: %v", err)
	}
	h, _ := parseHeader(read(t, f), commentSpec{Prefix: "#"})
	if h.canonical() != "deno/Makefile" {
		t.Fatalf("file not re-slotted: %q", h.canonical())
	}
	// New slot exists; old root slot is left untouched for other projects.
	if !existsInHead(repo, "deno/Makefile") {
		t.Fatal("new slot missing in canonical")
	}
	if !existsInHead(repo, "Makefile") {
		t.Fatal("old slot should remain for other projects")
	}
}

// unsync refuses by default (it affects every project), and on --yes removes the
// slot from canonical and untracks the local copy while keeping its content.
func TestUnsync(t *testing.T) {
	setupRepo(t)
	repo := os.Getenv("FILESYNC_REPO")
	dir := t.TempDir()
	f := filepath.Join(dir, "drop.ts")
	write(t, f, "export const A = 1\n")
	if err := cmdPush([]string{f}); err != nil {
		t.Fatal(err)
	}

	// Default: declines (no stdin -> EOF -> no), slot stays.
	if err := cmdUnsync([]string{f}); err == nil {
		t.Fatal("unsync should refuse by default")
	}
	if !existsInHead(repo, "drop.ts") {
		t.Fatal("declined unsync still removed the slot")
	}

	// --yes: removes slot, strips local header, keeps content + file.
	if err := cmdUnsync([]string{f, "--yes"}); err != nil {
		t.Fatalf("unsync --yes: %v", err)
	}
	if existsInHead(repo, "drop.ts") {
		t.Fatal("slot still present after unsync")
	}
	got := read(t, f)
	if _, ok := parseHeader(got, commentSpec{Prefix: "//"}); ok {
		t.Fatal("local file should be untracked after unsync")
	}
	if !strings.Contains(string(got), "export const A = 1") {
		t.Fatal("unsync should keep local content")
	}
}

func TestLsListsCanonical(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()
	a := filepath.Join(dir, "a.ts")
	b := filepath.Join(dir, "b.ts")
	write(t, a, "a\n")
	write(t, b, "b\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}
	if err := cmdPush([]string{"-c", "sub", b}); err != nil {
		t.Fatal(err)
	}
	// Just assert it runs without error (output goes to stdout).
	if err := cmdLs(nil); err != nil {
		t.Fatalf("ls: %v", err)
	}
}

func TestContextHeaderRoundTrip(t *testing.T) {
	spec := commentSpec{Prefix: "#"}
	h := header{context: "deno", path: "Makefile", sha: "abc1234"}
	stamped := addHeader([]byte("all:\n\techo hi\n"), h, spec)
	if !strings.Contains(string(stamped), "# @sync context=deno Makefile sha=abc1234") {
		t.Fatalf("context not emitted: %q", stamped)
	}
	got, ok := parseHeader(stamped, spec)
	if !ok || got != h {
		t.Fatalf("context round trip failed: ok=%v got=%+v", ok, got)
	}
	if got.canonical() != "deno/Makefile" {
		t.Fatalf("canonical path wrong: %q", got.canonical())
	}
	// A header with no context still parses and stays at the repo root.
	plain, _ := parseHeader([]byte("# @sync Makefile sha=abc1234\n"), spec)
	if plain.context != "" || plain.canonical() != "Makefile" {
		t.Fatalf("plain header should have no context: %+v", plain)
	}
}

// Two files sharing a basename live in separate slots under different contexts
// and never sync to each other.
func TestContextSeparatesSameBasename(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()

	deno := filepath.Join(dir, "deno", "Makefile")
	solid := filepath.Join(dir, "solid", "Makefile")
	write(t, deno, "deno-build\n")
	write(t, solid, "solid-build\n")

	if err := cmdPush([]string{"-c", "deno", deno}); err != nil {
		t.Fatal(err)
	}
	if err := cmdPush([]string{"-c", "solid", solid}); err != nil {
		t.Fatalf("second basename should not collide under a different context: %v", err)
	}
	repo := os.Getenv("FILESYNC_REPO")
	if got := string(read(t, filepath.Join(repo, "deno", "Makefile"))); got != "deno-build\n" {
		t.Fatalf("deno slot wrong: %q", got)
	}
	if got := string(read(t, filepath.Join(repo, "solid", "Makefile"))); got != "solid-build\n" {
		t.Fatalf("solid slot wrong: %q", got)
	}
	// Headers carry the context so pull targets the right slot.
	if h, _ := parseHeader(read(t, deno), commentSpec{Prefix: "#"}); h.canonical() != "deno/Makefile" {
		t.Fatalf("deno header canonical wrong: %q", h.canonical())
	}
}

// An untracked push into an already-occupied slot is refused by default, and
// proceeds only with an explicit yes (--yes here for non-interactive testing).
func TestOccupiedSlotGuard(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()
	repo := os.Getenv("FILESYNC_REPO")

	a := filepath.Join(dir, "a", "utils.ts")
	write(t, a, "export const A = 1\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}

	// B is a different, untracked file that happens to share the basename.
	b := filepath.Join(dir, "b", "utils.ts")
	write(t, b, "export const TOTALLY_DIFFERENT = 2\n")
	if err := cmdPush([]string{b}); err == nil {
		t.Fatal("untracked push into an occupied slot should be refused by default")
	}
	// canonical must be untouched by the refused push.
	if got := string(read(t, filepath.Join(repo, "utils.ts"))); got != "export const A = 1\n" {
		t.Fatalf("refused push still modified canonical: %q", got)
	}
	// With --yes it proceeds (user asserts same file).
	if err := cmdPush([]string{b, "--yes"}); err != nil {
		t.Fatalf("push with --yes should proceed: %v", err)
	}
	// A separate context avoids the collision entirely.
	c := filepath.Join(dir, "c", "utils.ts")
	write(t, c, "export const C = 3\n")
	if err := cmdPush([]string{"-c", "web", c}); err != nil {
		t.Fatalf("push under a fresh context should not be guarded: %v", err)
	}
}

func TestMaskUnmaskBlockRoundTrip(t *testing.T) {
	orig := "shared1\n# @filesync disable\nlocal = 1\nsecret = abc\n# @filesync enable\nshared2\n"
	masked, regions, _ := transformForCanonical([]byte(orig))
	if strings.Contains(string(masked), "local = 1") || strings.Contains(string(masked), "secret") {
		t.Fatalf("masked content still has local lines: %q", masked)
	}
	if !strings.Contains(string(masked), "@filesync disable") || !strings.Contains(string(masked), "@filesync enable") {
		t.Fatal("masked content dropped the marker lines")
	}
	if len(regions) != 1 || regions[0] != "local = 1\nsecret = abc" {
		t.Fatalf("region capture wrong: %q", regions)
	}
	back, ok := transformToLocal(masked, regions, nil)
	if !ok {
		t.Fatal("unmaskFull reported a mismatch on a clean round trip")
	}
	if string(back) != orig {
		t.Fatalf("round trip mismatch:\n got %q\nwant %q", back, orig)
	}
}

func TestMaskIgnoreSingleLine(t *testing.T) {
	orig := "a\n// @filesync ignore\nconst KEY = local\nb\n"
	masked, regions, _ := transformForCanonical([]byte(orig))
	if strings.Contains(string(masked), "const KEY = local") {
		t.Fatalf("ignore did not mask the next line: %q", masked)
	}
	if len(regions) != 1 || regions[0] != "const KEY = local" {
		t.Fatalf("ignore region wrong: %q", regions)
	}
	back, _ := transformToLocal(masked, regions, nil)
	if string(back) != orig {
		t.Fatalf("ignore round trip mismatch: %q", back)
	}
}

func TestMaskMultipleRegions(t *testing.T) {
	orig := "# @filesync ignore\nx=1\nshared\n# @filesync disable\ny=2\n# @filesync enable\nend\n"
	masked, regions, _ := transformForCanonical([]byte(orig))
	if len(regions) != 2 {
		t.Fatalf("expected 2 regions, got %d: %q", len(regions), regions)
	}
	back, ok := transformToLocal(masked, regions, nil)
	if !ok || string(back) != orig {
		t.Fatalf("multi-region round trip failed: ok=%v got=%q", ok, back)
	}
}

func TestUnmaskMismatchReportsNotOK(t *testing.T) {
	_, ok := transformToLocal([]byte("# @filesync ignore\nX\n"), []string{"a", "b"}, nil)
	if ok {
		t.Fatal("expected ok=false on marker/region count mismatch")
	}
}

func TestResolveLocalWinsInsideBlockOnly(t *testing.T) {
	// A conflict inside a local-start/local-end block resolves to local; an
	// identical conflict outside it stays as markers.
	merged := "before\n" +
		"<<<<<<< local\nshared_local\n=======\nshared_canon\n>>>>>>> canonical\n" +
		"# @filesync local-start\n" +
		"<<<<<<< local\nval = mine\n=======\nval = theirs\n>>>>>>> canonical\n" +
		"# @filesync local-end\n"
	out := string(resolveLocalWins([]byte(merged), false))
	if !strings.Contains(out, "val = mine") || strings.Contains(out, "val = theirs") {
		t.Fatalf("local-wins block did not keep local value: %q", out)
	}
	if !strings.Contains(out, "<<<<<<< local\nshared_local") {
		t.Fatalf("conflict outside the block should remain: %q", out)
	}
}

func TestResolveLocalLineAffectsNextConflict(t *testing.T) {
	merged := "# @filesync local-line\n<<<<<<< local\nKEY=mine\n=======\nKEY=theirs\n>>>>>>> canonical\nafter\n"
	out := string(resolveLocalWins([]byte(merged), false))
	if !strings.Contains(out, "KEY=mine") || strings.Contains(out, "KEY=theirs") {
		t.Fatalf("local-line did not resolve next conflict to local: %q", out)
	}
}

// End-to-end: a project's local config block survives a pull that brings in
// shared changes, and never reaches canonical.
func TestLocalRegionSurvivesSyncAndStaysOutOfCanonical(t *testing.T) {
	setupRepo(t)
	hash := commentSpec{Prefix: "#"}
	dir := t.TempDir()

	a := filepath.Join(dir, "a", "config.sh")
	write(t, a, "shared_top\n# @filesync disable\nA_LOCAL=1\n# @filesync enable\nshared_bottom\n")
	if err := cmdPush([]string{a, "config.sh"}); err != nil {
		t.Fatal(err)
	}
	canon := read(t, filepath.Join(os.Getenv("FILESYNC_REPO"), "config.sh"))
	if strings.Contains(string(canon), "A_LOCAL") {
		t.Fatalf("local region leaked into canonical: %q", canon)
	}
	if !strings.Contains(string(canon), "@filesync disable") {
		t.Fatal("markers should be shared in canonical")
	}

	b := filepath.Join(dir, "b", "config.sh")
	if err := cmdPull([]string{"config.sh", b}); err != nil {
		t.Fatal(err)
	}
	hb, _ := parseHeader(read(t, b), hash)
	write(t, b, "# @sync config.sh sha="+hb.sha+"\nshared_top\n# @filesync disable\nB_LOCAL=99\n# @filesync enable\nshared_bottom\n")

	ha, _ := parseHeader(read(t, a), hash)
	write(t, a, "# @sync config.sh sha="+ha.sha+"\nshared_top_v2\n# @filesync disable\nA_LOCAL=1\n# @filesync enable\nshared_bottom\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}

	if err := cmdPull([]string{b}); err != nil {
		t.Fatalf("pull b: %v", err)
	}
	got := string(read(t, b))
	if !strings.Contains(got, "shared_top_v2") {
		t.Fatalf("B did not receive shared change: %q", got)
	}
	if !strings.Contains(got, "B_LOCAL=99") {
		t.Fatalf("B lost its local config: %q", got)
	}
	if strings.Contains(got, "A_LOCAL") {
		t.Fatalf("A's local config leaked to B: %q", got)
	}
}

// Regression: even when the file's detected comment style does not match the
// marker's comment style, the region must still be masked (never leak upstream).
// Core local-wins: both sides change the same line; the local value is kept
// silently (no conflict markers).
func TestLocalWinsKeepsLocalValueOnConflict(t *testing.T) {
	setupRepo(t)
	hash := commentSpec{Prefix: "#"}
	dir := t.TempDir()

	a := filepath.Join(dir, "a", "vars.sh")
	write(t, a, "top\n# @filesync local-start\naccount=sparkstone\n# @filesync local-end\nbottom\n")
	if err := cmdPush([]string{a, "vars.sh"}); err != nil {
		t.Fatal(err)
	}
	if c := string(read(t, filepath.Join(os.Getenv("FILESYNC_REPO"), "vars.sh"))); !strings.Contains(c, "account=sparkstone") {
		t.Fatalf("local-wins content should live in canonical (unlike disable): %q", c)
	}

	b := filepath.Join(dir, "b", "vars.sh")
	if err := cmdPull([]string{"vars.sh", b}); err != nil {
		t.Fatal(err)
	}
	hb, _ := parseHeader(read(t, b), hash)
	write(t, b, "# @sync vars.sh sha="+hb.sha+"\ntop\n# @filesync local-start\naccount=bob\n# @filesync local-end\nbottom\n")

	// A also changes account, differently, and pushes.
	ha, _ := parseHeader(read(t, a), hash)
	write(t, a, "# @sync vars.sh sha="+ha.sha+"\ntop\n# @filesync local-start\naccount=acme\n# @filesync local-end\nbottom\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}

	if err := cmdPull([]string{b}); err != nil {
		t.Fatalf("pull b: %v", err)
	}
	got := string(read(t, b))
	if !strings.Contains(got, "account=bob") || strings.Contains(got, "account=acme") {
		t.Fatalf("local value not kept on conflict: %q", got)
	}
	if hasConflict([]byte(got)) {
		t.Fatalf("local-wins region should not leave conflict markers: %q", got)
	}
}

// Name propagation: a new variable added on the canonical side, not tangled
// into a line the local project overrode, flows in on pull while the local
// override is preserved.
func TestLocalWinsPropagatesNonAdjacentAddition(t *testing.T) {
	setupRepo(t)
	hash := commentSpec{Prefix: "#"}
	dir := t.TempDir()

	a := filepath.Join(dir, "a", "vars.sh")
	write(t, a, "top\n# @filesync local-start\naccount=sparkstone\nkeepme=1\n# @filesync local-end\nbottom\n")
	if err := cmdPush([]string{a, "vars.sh"}); err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(dir, "b", "vars.sh")
	if err := cmdPull([]string{"vars.sh", b}); err != nil {
		t.Fatal(err)
	}
	hb, _ := parseHeader(read(t, b), hash)
	write(t, b, "# @sync vars.sh sha="+hb.sha+"\ntop\n# @filesync local-start\naccount=bob\nkeepme=1\n# @filesync local-end\nbottom\n")

	// A adds a new variable at the end (account unchanged by A), separated from
	// B's overridden account line by the unchanged keepme line.
	ha, _ := parseHeader(read(t, a), hash)
	write(t, a, "# @sync vars.sh sha="+ha.sha+"\ntop\n# @filesync local-start\naccount=sparkstone\nkeepme=1\nregion=us\n# @filesync local-end\nbottom\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}

	if err := cmdPull([]string{b}); err != nil {
		t.Fatalf("pull b: %v", err)
	}
	got := string(read(t, b))
	if !strings.Contains(got, "account=bob") {
		t.Fatalf("local override lost: %q", got)
	}
	if !strings.Contains(got, "region=us") {
		t.Fatalf("non-adjacent new name did not propagate: %q", got)
	}
}

func TestRedactLiteralDelimiterRoundTrip(t *testing.T) {
	orig := "# @filesync local-start =\naccount = secret_val\nrepo = qr-spot\n# @filesync local-end\n"
	canon, _, localVals := transformForCanonical([]byte(orig))
	if strings.Contains(string(canon), "secret_val") || strings.Contains(string(canon), "qr-spot") {
		t.Fatalf("values not redacted in canonical form: %q", canon)
	}
	if !strings.Contains(string(canon), "account ="+redactPlaceholder) {
		t.Fatalf("expected placeholder in canonical form: %q", canon)
	}
	back, ok := transformToLocal(canon, nil, localVals)
	if !ok || string(back) != orig {
		t.Fatalf("redaction round trip failed: ok=%v\n got %q\nwant %q", ok, back, orig)
	}
}

func TestRedactRegexDelimiter(t *testing.T) {
	orig := "# @filesync local-start r/\\s=\\s/\nkey = topsecret\n# @filesync local-end\n"
	canon, _, localVals := transformForCanonical([]byte(orig))
	if strings.Contains(string(canon), "topsecret") {
		t.Fatalf("regex-delimited value not redacted: %q", canon)
	}
	back, ok := transformToLocal(canon, nil, localVals)
	if !ok || string(back) != orig {
		t.Fatalf("regex redaction round trip failed: %q", back)
	}
}

// Redaction makes a newly-added name propagate even when it sits right next to
// a key the local project overrode (the adjacency case plain local-wins can't
// handle), while real values never reach canonical.
func TestRedactionPropagatesAdjacentNameAndHidesValues(t *testing.T) {
	setupRepo(t)
	hash := commentSpec{Prefix: "#"}
	dir := t.TempDir()

	a := filepath.Join(dir, "a", "vars.sh")
	write(t, a, "# @filesync local-start =\naccount = sparkstonepdx\nrepo = qr-spot\n# @filesync local-end\n")
	if err := cmdPush([]string{a, "vars.sh"}); err != nil {
		t.Fatal(err)
	}
	canon := string(read(t, filepath.Join(os.Getenv("FILESYNC_REPO"), "vars.sh")))
	if strings.Contains(canon, "sparkstonepdx") || strings.Contains(canon, "qr-spot") {
		t.Fatalf("real values leaked into canonical: %q", canon)
	}

	b := filepath.Join(dir, "b", "vars.sh")
	if err := cmdPull([]string{"vars.sh", b}); err != nil {
		t.Fatal(err)
	}
	hb, _ := parseHeader(read(t, b), hash)
	write(t, b, "# @sync vars.sh sha="+hb.sha+"\n# @filesync local-start =\naccount = bob\nrepo = liveframe\n# @filesync local-end\n")

	// A adds `namespace` immediately after `repo` (adjacent to B's overridden
	// repo line) and pushes.
	ha, _ := parseHeader(read(t, a), hash)
	write(t, a, "# @sync vars.sh sha="+ha.sha+"\n# @filesync local-start =\naccount = sparkstonepdx\nrepo = qr-spot\nnamespace = qr_spot\n# @filesync local-end\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}

	if err := cmdPull([]string{b}); err != nil {
		t.Fatalf("pull b: %v", err)
	}
	got := string(read(t, b))
	if !strings.Contains(got, "account = bob") || !strings.Contains(got, "repo = liveframe") {
		t.Fatalf("local values not kept: %q", got)
	}
	if !strings.Contains(got, "namespace") {
		t.Fatalf("adjacent new name did not propagate under redaction: %q", got)
	}
	if strings.Contains(got, "qr-spot") || strings.Contains(got, "sparkstonepdx") {
		t.Fatalf("canonical values overrode local: %q", got)
	}
}

func TestMarkersMaskRegardlessOfDetectedCommentStyle(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()
	// .xyz is unknown -> defaults to "//", but the markers use "#".
	f := filepath.Join(dir, "thing.xyz")
	write(t, f, "shared\n# @filesync disable\nSECRET=hunter2\n# @filesync enable\nmore\n")
	if err := cmdPush([]string{f, "thing.xyz"}); err != nil {
		t.Fatal(err)
	}
	canon := string(read(t, filepath.Join(os.Getenv("FILESYNC_REPO"), "thing.xyz")))
	if strings.Contains(canon, "SECRET") {
		t.Fatalf("region leaked despite comment-style mismatch: %q", canon)
	}
}

func TestPushConflictAborts(t *testing.T) {
	setupRepo(t)
	dir := t.TempDir()

	a := filepath.Join(dir, "a", "f.ts")
	write(t, a, "line\n")
	if err := cmdPush([]string{a, "f.ts"}); err != nil {
		t.Fatal(err)
	}
	b := filepath.Join(dir, "b", "f.ts")
	if err := cmdPull([]string{"f.ts", b}); err != nil {
		t.Fatal(err)
	}

	// A and B change the same line from the same base.
	ha, _ := parseHeader(read(t, a), lineTS)
	write(t, a, "// @sync f.ts sha="+ha.sha+"\nline-A\n")
	if err := cmdPush([]string{a}); err != nil {
		t.Fatal(err)
	}
	hb, _ := parseHeader(read(t, b), lineTS)
	write(t, b, "// @sync f.ts sha="+hb.sha+"\nline-B\n")

	// B's push must refuse (canonical moved + conflicting edit).
	if err := cmdPush([]string{b}); err == nil {
		t.Fatal("push should have aborted on conflict")
	}
	if !strings.Contains(body(t, b), "<<<<<<<") {
		t.Fatalf("expected conflict markers written locally: %q", body(t, b))
	}
}
