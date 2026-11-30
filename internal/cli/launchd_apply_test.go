//go:build darwin

package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/junnam586/goguma/internal/paths"
	"github.com/junnam586/goguma/internal/render"
)

const testPlist = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key><string>glass.goguma.unittest</string>
    <key>ProgramArguments</key>
    <array>
        <string>/bin/echo</string>
        <string>hello</string>
    </array>
    <key>StartCalendarInterval</key>
    <dict><key>Hour</key><integer>4</integer></dict>
    <key>AKeyGogumaHasNeverHeardOf</key><string>keep-me</string>
</dict>
</plist>
`

func writePlist(t *testing.T) (ctx *Context, path string) {
	t.Helper()
	if _, err := os.Stat("/usr/libexec/PlistBuddy"); err != nil {
		t.Skip("PlistBuddy is not present")
	}
	dir := t.TempDir()
	path = filepath.Join(dir, "glass.goguma.unittest.plist")
	if err := os.WriteFile(path, []byte(testPlist), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Context{Layout: paths.Layout{StateDir: dir}, Out: render.NewPlain(os.Stdout)}, path
}

func readArgs(t *testing.T, path string) []string {
	t.Helper()
	out, err := exec.Command("plutil", "-extract", "ProgramArguments", "json", "-o", "-", path).Output()
	if err != nil {
		t.Fatalf("reading ProgramArguments: %v", err)
	}
	var a []string
	if err := json.Unmarshal(out, &a); err != nil {
		t.Fatal(err)
	}
	return a
}

// The two entries go at the front, and everything the plist already said
// survives. A naive marshal-and-write would drop every key goguma does not
// model, which for a launchd job is most of them.
func TestInsertWrapperKeepsTheRestOfThePlist(t *testing.T) {
	_, path := writePlist(t)

	if err := insertWrapper(path, "/Users/x/.local/bin/goguma-mark", "my-job"); err != nil {
		t.Fatalf("insert: %v", err)
	}

	got := readArgs(t, path)
	want := []string{"/Users/x/.local/bin/goguma-mark", "my-job", "/bin/echo", "hello"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("ProgramArguments = %v, want %v", got, want)
	}

	raw, _ := os.ReadFile(path)
	for _, keep := range []string{"keep-me", "StartCalendarInterval", "glass.goguma.unittest"} {
		if !strings.Contains(string(raw), keep) {
			t.Errorf("%q was lost from the plist:\n%s", keep, raw)
		}
	}
}

// The wrapper is named by absolute path because cron runs with
// PATH=/usr/bin:/bin and launchd with /usr/bin:/bin:/usr/sbin:/sbin, neither of
// which contains ~/.local/bin. A bare name works in the user's shell and fails
// under the scheduler, which does not degrade timing, it stops the job running.
func TestWrapperIsNamedByAbsolutePath(t *testing.T) {
	dir := t.TempDir()
	mark := filepath.Join(dir, "goguma-mark")
	if err := os.WriteFile(mark, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx := &Context{Layout: paths.Layout{BinDir: dir}, Out: render.NewPlain(os.Stdout)}

	if got := markBinary(ctx); got != mark {
		t.Errorf("markBinary = %q, want the installed absolute path %q", got, mark)
	}
	if !filepath.IsAbs(markBinary(ctx)) {
		t.Error("the wrapper is not an absolute path, so cron and launchd will not find it")
	}
}

// A path in no launchd directory at all is refused. /System/Library is Apple's
// and immutable under SIP; anywhere else is not a launchd job.
func TestLaunchdWrapRefusesNonLaunchdPaths(t *testing.T) {
	ctx, _ := writePlist(t)
	for _, path := range []string{
		"/System/Library/LaunchDaemons/com.apple.something.plist",
		"/tmp/not-a-launchd-job.plist",
	} {
		err := applyLaunchdWrap(ctx, path, "x", "cmd", "/bin/mark", "slug")
		if err == nil {
			t.Errorf("%s was accepted, and it must not be", path)
		}
	}
}

// A system-wide plist is refused by the writer itself, not only by the prompt
// in front of it. Wrapping one makes a root daemon, or every user's session,
// run ~/.local/bin/goguma-mark, which any program running as the user can
// replace. The refusal has to come before anything is read or backed up, and
// say why.
func TestSystemWidePlistsAreNeverWrapped(t *testing.T) {
	ctx, _ := writePlist(t)
	for _, path := range []string{
		"/Library/LaunchDaemons/com.example.nightly.plist",
		"/Library/LaunchAgents/com.example.nightly.plist",
	} {
		err := applyLaunchdWrap(ctx, path, "com.example.nightly", "/usr/local/bin/nightly",
			"/Users/x/.local/bin/goguma-mark", "nightly")
		if err == nil {
			t.Fatalf("%s was wrapped", path)
		}
		if !strings.Contains(err.Error(), "won't wrap") {
			t.Errorf("%s was refused for the wrong reason: %v", path, err)
		}
	}
	if entries, _ := os.ReadDir(filepath.Join(ctx.Layout.StateDir, "launchd-backup")); len(entries) > 0 {
		t.Error("a backup was written for a wrap that must never happen")
	}
}

// The plist can be edited between the scan and the write, and rewriting it
// then would clobber whatever the user just changed.
func TestLaunchdWrapRefusesAChangedPlist(t *testing.T) {
	ctx, path := writePlist(t)
	// Pretend it lives in the home directory, which is the only location the
	// writer accepts.
	home, _ := os.UserHomeDir()
	inHome := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(inHome, 0o755); err != nil {
		t.Skip("no LaunchAgents directory")
	}
	dest := filepath.Join(inHome, "glass.goguma.unittest.plist")
	b, _ := os.ReadFile(path)
	if err := os.WriteFile(dest, b, 0o644); err != nil {
		t.Skip("cannot write to LaunchAgents")
	}
	t.Cleanup(func() { _ = os.Remove(dest) })

	err := applyLaunchdWrap(ctx, dest, "glass.goguma.unittest",
		"/bin/echo something-the-scan-saw", "/bin/mark", "slug")
	if err == nil {
		t.Fatal("a plist that had changed underneath was rewritten anyway")
	}
	if got := readArgs(t, dest); strings.Join(got, " ") != "/bin/echo hello" {
		t.Errorf("the plist was modified despite the refusal: %v", got)
	}
}

// launchd execs `Program` when the key is present and treats ProgramArguments
// as argv only. A plist carrying both, wrapped by touching the array alone,
// would run the ORIGINAL binary with argv shifted to [goguma-mark, slug, ...]:
// the wrapper never runs, goguma records never-detected forever, and the job
// receives an argument list it never asked for. Whichever key launchd will
// read has to end up pointing at the wrapper.
func TestWrappingSurvivesTheProgramKey(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"Program only", `<key>Label</key><string>a</string>
			<key>Program</key><string>/usr/local/bin/thing</string>`},
		{"Program and ProgramArguments", `<key>Label</key><string>a</string>
			<key>Program</key><string>/usr/local/bin/thing</string>
			<key>ProgramArguments</key><array><string>/usr/local/bin/thing</string><string>-v</string></array>`},
		{"ProgramArguments only", `<key>Label</key><string>a</string>
			<key>ProgramArguments</key><array><string>/bin/echo</string><string>hi</string></array>`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "x.plist")
			full := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>` + c.body + `</dict></plist>`
			if err := os.WriteFile(path, []byte(full), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := insertWrapper(path, "/bin/mark", "slug"); err != nil {
				t.Fatalf("insert: %v", err)
			}

			// What launchd will actually execute.
			program, hasProgram := programKey(path)
			args := readArgs(t, path)
			exec := program
			if !hasProgram {
				exec = args[0]
			}
			if exec != "/bin/mark" {
				t.Errorf("launchd would exec %q, so the wrapper never runs", exec)
			}
			if len(args) < 2 || args[0] != "/bin/mark" || args[1] != "slug" {
				t.Errorf("argv is %v, want the wrapper and job name first", args)
			}
		})
	}
}

// A binary plist must survive as a binary plist and still be valid.
func TestWrappingWorksOnBinaryPlists(t *testing.T) {
	_, path := writePlist(t)
	if err := exec.Command("plutil", "-convert", "binary1", path).Run(); err != nil {
		t.Skip("cannot produce a binary plist")
	}
	if err := insertWrapper(path, "/bin/mark", "slug"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if out, err := exec.Command("plutil", "-lint", path).CombinedOutput(); err != nil {
		t.Fatalf("the edited binary plist does not validate: %s", out)
	}
	if got := readArgs(t, path); got[0] != "/bin/mark" {
		t.Errorf("argv is %v", got)
	}
}

// macOS home directories are routinely "/Users/Jun Nam", so the wrapper's
// absolute path routinely contains a space. A crontab command is handed to a
// shell, which splits on it and runs "/Users/Jun". launchd takes argv as
// literal array elements and must NOT be quoted, or the quotes become part of
// the filename.
func TestSpacesInTheWrapperPath(t *testing.T) {
	mark := "/Users/Jun Nam/.local/bin/goguma-mark"

	quoted := shellQuote(mark)
	if quoted == mark {
		t.Error("a path with a space was left unquoted for the shell")
	}
	out, err := exec.Command("/bin/sh", "-c", "printf '%s' "+quoted).Output()
	if err != nil || string(out) != mark {
		t.Errorf("the shell resolves %s to %q, want %q", quoted, out, mark)
	}

	_, path := writePlist(t)
	if err := insertWrapper(path, mark, "slug"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if got := readArgs(t, path)[0]; got != mark {
		t.Errorf("plist argv[0] = %q, want the unquoted path %q", got, mark)
	}
}

// Where a plist lives decides whether goguma edits it and which launchd
// domain owns the job. Only the user's own agents qualify; system-wide plists
// are refused rather than routed through sudo, because a root job running a
// wrapper from the user's home folder is a root shell for anything running as
// the user.
func TestScopeRoutesEveryLaunchdLocation(t *testing.T) {
	home, _ := os.UserHomeDir()
	gui := "gui/" + strconv.Itoa(os.Getuid())

	cases := []struct {
		path    string
		domain  string
		refused bool
	}{
		{path: filepath.Join(home, "Library/LaunchAgents/a.plist"), domain: gui},
		{path: "/Library/LaunchAgents/b.plist", refused: true},
		{path: "/Library/LaunchDaemons/c.plist", refused: true},
		// Apple's own, immutable under SIP, never the user's automation.
		{path: "/System/Library/LaunchDaemons/d.plist", refused: true},
		{path: "/tmp/e.plist", refused: true},
	}
	for _, c := range cases {
		s, err := scopeOf(c.path)
		if c.refused {
			if err == nil {
				t.Errorf("%s was accepted, and it must not be", c.path)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s was refused: %v", c.path, err)
			continue
		}
		if s.domain != c.domain {
			t.Errorf("%s -> domain %q, want %q", c.path, s.domain, c.domain)
		}
	}
}

// fakeLaunchctl puts a stand-in `launchctl` on PATH that records what it was
// asked and touches nothing, so the reload half of a restore can be exercised
// without a real job being booted out or bootstrapped. `print` answers as if
// the job is loaded when loaded is true.
func fakeLaunchctl(t *testing.T, loaded bool) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "calls.log")
	printExit := "113"
	if loaded {
		printExit = "0"
	}
	script := "#!/bin/sh\n" +
		"echo \"$@\" >> \"$FAKE_LAUNCHCTL_LOG\"\n" +
		"if [ \"$1\" = \"print\" ]; then exit " + printExit + "; fi\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "launchctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_LAUNCHCTL_LOG", log)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// plistJSON reads a whole plist the way launchd would, for comparing two
// plists by meaning rather than by bytes.
func plistJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	out, err := exec.Command("plutil", "-convert", "json", "-o", "-", path).Output()
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const wrapTestMark = "/Users/Jun Nam/.local/bin/goguma-mark"

// wrappedAgent writes a plist into a stand-in LaunchAgents folder and wraps it
// the way `import` does: backup first, then insertWrapper. It returns the
// plist's path and what it said before the wrap.
func wrappedAgent(t *testing.T, ctx *Context, agents, label, body string) (string, map[string]any) {
	t.Helper()
	path := filepath.Join(agents, label+".plist")
	full := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>` + label + `</string>
<key>StartCalendarInterval</key><dict><key>Hour</key><integer>4</integer></dict>
<key>AKeyGogumaHasNeverHeardOf</key><string>keep-me</string>
` + body + `</dict></plist>`
	if err := os.WriteFile(path, []byte(full), 0o644); err != nil {
		t.Fatal(err)
	}
	before := plistJSON(t, path)
	if _, err := backUpPlist(ctx, path, label); err != nil {
		t.Fatal(err)
	}
	if err := insertWrapper(path, wrapTestMark, "nightly"); err != nil {
		t.Fatal(err)
	}
	return path, before
}

// Uninstall deletes goguma-mark, and a job still wrapped then fails with
// "command not found" on every run. Every shape insertWrapper can leave has to
// come back out exactly, including the two where it overwrote Program and only
// the backup remembers what it said.
func TestUninstallPutsBackEveryShapeOfWrappedAgent(t *testing.T) {
	cases := []struct{ name, body string }{
		{"ProgramArguments only", `<key>ProgramArguments</key>
			<array><string>/bin/echo</string><string>hello world</string></array>`},
		{"Program only", `<key>Program</key><string>/usr/local/bin/thing</string>`},
		{"Program and ProgramArguments", `<key>Program</key><string>/usr/local/bin/thing</string>
			<key>ProgramArguments</key><array><string>thing</string><string>-v</string></array>`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, _ := writePlist(t)
			log := fakeLaunchctl(t, true)
			agents := t.TempDir()
			path, before := wrappedAgent(t, ctx, agents, "com.example.nightly", c.body)

			restorable, stuck := findLaunchdWraps(ctx, wrapTestMark, agents, nil)
			if len(stuck) != 0 || len(restorable) != 1 {
				t.Fatalf("plan = %d to put back, %v stuck; want the one wrap, put back", len(restorable), stuck)
			}
			if err := restoreLaunchdWrap(ctx, restorable[0]); err != nil {
				t.Fatalf("restore: %v", err)
			}

			if after := plistJSON(t, path); !reflect.DeepEqual(after, before) {
				t.Errorf("the plist didn't come back as it was:\n got %v\nwant %v", after, before)
			}
			saved := filepath.Join(ctx.Layout.StateDir, "launchd-backup", "com.example.nightly.before-uninstall.plist")
			if !mentions(saved, wrapTestMark) {
				t.Error("no backup of the wrapped plist was kept before it was changed")
			}
			calls, _ := os.ReadFile(log)
			if !strings.Contains(string(calls), "bootstrap "+guiDomain()+" "+path) {
				t.Errorf("a loaded job wasn't reloaded, so launchd would keep running the wrapper:\n%s", calls)
			}
		})
	}
}

// A job launchd doesn't have loaded is put back on disk and left unloaded.
// Bootstrapping it would start something the user had switched off.
func TestUninstallDoesNotLoadAnUnloadedAgent(t *testing.T) {
	ctx, _ := writePlist(t)
	log := fakeLaunchctl(t, false)
	agents := t.TempDir()
	wrappedAgent(t, ctx, agents, "com.example.nightly",
		`<key>ProgramArguments</key><array><string>/bin/echo</string></array>`)

	restorable, _ := findLaunchdWraps(ctx, wrapTestMark, agents, nil)
	if len(restorable) != 1 {
		t.Fatalf("found %d wraps, want 1", len(restorable))
	}
	if err := restoreLaunchdWrap(ctx, restorable[0]); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "bootstrap") {
		t.Errorf("an unloaded job was bootstrapped:\n%s", calls)
	}
}

// What can't be put back exactly is reported and left alone: a plist edited
// since the wrap, one whose original Program only a missing backup knew, and
// any system-wide plist, which needs root and only exists from before goguma
// stopped wrapping them.
func TestUninstallReportsWrapsItCannotPutBack(t *testing.T) {
	ctx, _ := writePlist(t)
	fakeLaunchctl(t, false)
	agents, system := t.TempDir(), t.TempDir()

	edited, _ := wrappedAgent(t, ctx, agents, "com.example.edited",
		`<key>ProgramArguments</key><array><string>/bin/echo</string></array>`)
	if err := plistBuddy(edited, "Set :ProgramArguments:1 Not A Job Name"); err != nil {
		t.Fatal(err)
	}

	noBackup, _ := wrappedAgent(t, ctx, agents, "com.example.nobackup",
		`<key>Program</key><string>/usr/local/bin/thing</string>`)
	if err := os.Remove(filepath.Join(ctx.Layout.StateDir, "launchd-backup", "com.example.nobackup.plist")); err != nil {
		t.Fatal(err)
	}

	legacy := filepath.Join(system, "com.example.root.plist")
	b, _ := os.ReadFile(edited)
	if err := os.WriteFile(legacy, b, 0o644); err != nil {
		t.Fatal(err)
	}

	before := map[string][]byte{}
	for _, p := range []string{edited, noBackup, legacy} {
		before[p], _ = os.ReadFile(p)
	}

	restorable, stuck := findLaunchdWraps(ctx, wrapTestMark, agents, []string{system})
	if len(restorable) != 0 {
		t.Errorf("%d wraps were planned for restoring, and none of these can be put back safely", len(restorable))
	}
	got := map[string]bool{}
	for _, s := range stuck {
		got[s.where] = true
		if s.why == "" || s.fix == "" {
			t.Errorf("%s was reported without a reason and a fix: %+v", s.where, s)
		}
	}
	for p, want := range before {
		if !got[p] {
			t.Errorf("%s wasn't reported", p)
		}
		if now, _ := os.ReadFile(p); string(now) != string(want) {
			t.Errorf("%s was changed by planning", p)
		}
	}
}
