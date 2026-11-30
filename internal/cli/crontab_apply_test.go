package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/junnam586/goguma/internal/paths"
	"github.com/junnam586/goguma/internal/render"
)

// fakeCrontab puts a stand-in `crontab` on PATH backed by a file, so the write
// path can be exercised for real without touching the developer's own crontab.
func fakeCrontab(t *testing.T, initial string) string {
	t.Helper()
	dir := t.TempDir()
	store := filepath.Join(dir, "crontab.txt")
	if err := os.WriteFile(store, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-l\" ]; then cat \"$FAKE_CRONTAB\"; exit 0; fi\n" +
		"if [ \"$1\" = \"-\" ]; then cat > \"$FAKE_CRONTAB\"; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(filepath.Join(bin, "crontab"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CRONTAB", store)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return store
}

func testContext(t *testing.T) *Context {
	t.Helper()
	return &Context{
		Layout: paths.Layout{StateDir: t.TempDir()},
		Out:    render.NewPlain(os.Stdout),
	}
}

const liveCrontab = `# my jobs
PATH=/usr/bin

0 9 * * * /usr/local/bin/calendar-sync
30 2 * * * /opt/backup.sh --full
`

// `import` finishing with "now go and paste this yourself" is a setup command
// that ends in homework, and skipping the homework is punished silently: the
// job is already registered as exactly-timed, so it records never-detected on
// every run afterwards. This is the write that removes the step.
func TestImportInstallsTheWrapperItself(t *testing.T) {
	fakeCrontab(t, liveCrontab)
	ctx := testContext(t)

	if err := applyCrontabWrap(ctx, 4, "/usr/local/bin/calendar-sync",
		"goguma-mark calendar-sync -- /usr/local/bin/calendar-sync"); err != nil {
		t.Fatalf("apply: %v", err)
	}

	live, err := readCrontab()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(live, "0 9 * * * goguma-mark calendar-sync -- /usr/local/bin/calendar-sync") {
		t.Errorf("the wrapper was not installed:\n%s", live)
	}
	// Everything else is someone's working automation.
	for _, keep := range []string{"# my jobs", "PATH=/usr/bin", "30 2 * * * /opt/backup.sh --full"} {
		if !strings.Contains(live, keep) {
			t.Errorf("%q was lost from the crontab:\n%s", keep, live)
		}
	}
}

// There must always be something to put back.
func TestImportBacksUpBeforeWriting(t *testing.T) {
	fakeCrontab(t, liveCrontab)
	ctx := testContext(t)

	if err := applyCrontabWrap(ctx, 4, "/usr/local/bin/calendar-sync",
		"goguma-mark calendar-sync -- /usr/local/bin/calendar-sync"); err != nil {
		t.Fatalf("apply: %v", err)
	}

	b, err := os.ReadFile(ctx.Layout.CrontabBackup())
	if err != nil {
		t.Fatalf("no backup was written: %v", err)
	}
	if string(b) != liveCrontab {
		t.Errorf("the backup is not the crontab as it was:\n%s", b)
	}
}

// A crontab edited between the scan and the write must be refused, not
// clobbered: the line number now points at a job the user just added.
func TestImportRefusesAChangedCrontab(t *testing.T) {
	fakeCrontab(t, liveCrontab)
	ctx := testContext(t)

	err := applyCrontabWrap(ctx, 4, "/usr/local/bin/something-the-scan-saw",
		"goguma-mark x -- /usr/local/bin/something-the-scan-saw")
	if err == nil {
		t.Fatal("a crontab that had changed underneath was rewritten anyway")
	}

	live, _ := readCrontab()
	if live != liveCrontab {
		t.Errorf("the crontab was modified despite the refusal:\n%s", live)
	}
	if _, err := os.Stat(ctx.Layout.CrontabBackup()); err == nil {
		t.Error("a backup was written for a change that never happened")
	}
}

// wrappedCrontab is liveCrontab after `import` wrapped both jobs with a
// wrapper whose path has a space in it, so the quoting has to come back out
// exactly too.
func wrappedCrontab(mark string) string {
	q := shellQuote(mark)
	return `# my jobs
PATH=/usr/bin

0 9 * * * ` + q + ` calendar-sync -- /usr/local/bin/calendar-sync
30 2 * * * ` + q + ` backup -- /opt/backup.sh --full
`
}

// Uninstall deletes goguma-mark, so every line still running it would fail
// with "command not found" from then on. Each one goes back to exactly what
// it said before it was wrapped, and the wrapped version is kept.
func TestUninstallPutsBackWrappedCrontabLines(t *testing.T) {
	mark := "/Users/Jun Nam/.local/bin/goguma-mark"
	fakeCrontab(t, wrappedCrontab(mark))
	ctx := testContext(t)

	before, err := readCrontabIfAny()
	if err != nil {
		t.Fatal(err)
	}
	wraps, stuck := crontabWraps(before, mark)
	if len(stuck) != 0 || len(wraps) != 2 {
		t.Fatalf("plan = %d to put back, %v stuck; want both lines put back", len(wraps), stuck)
	}
	if err := restoreCrontabWraps(ctx, before, wraps); err != nil {
		t.Fatalf("restore: %v", err)
	}

	if live, _ := readCrontab(); live != liveCrontab {
		t.Errorf("the crontab didn't come back as it was:\n%s", live)
	}
	saved, err := os.ReadFile(filepath.Join(ctx.Layout.StateDir, "crontab.before-uninstall"))
	if err != nil || string(saved) != before {
		t.Errorf("the wrapped crontab wasn't kept before it was changed (%v)", err)
	}
}

// A line that mentions the wrapper in any shape but the one goguma wrote has
// been edited since, and guessing which part is goguma's is how a job gets
// broken. It is reported, with a fix, and not planned for restoring.
func TestUninstallWontGuessAtAnEditedCrontabLine(t *testing.T) {
	mark := "/home/u/.local/bin/goguma-mark"
	text := "0 9 * * * " + mark + " calendar-sync /usr/local/bin/calendar-sync\n" +
		"0 3 * * * cd /tmp && " + mark + " nightly -- ./run\n" +
		"0 4 * * * " + mark + " Not-A-Slug -- ./run\n" +
		"0 5 * * * /usr/local/bin/untouched\n"

	wraps, stuck := crontabWraps(text, mark)
	if len(wraps) != 0 {
		t.Errorf("planned to rewrite %d edited line(s)", len(wraps))
	}
	if len(stuck) != 3 {
		t.Fatalf("reported %d line(s), want the 3 that mention the wrapper", len(stuck))
	}
	for _, s := range stuck {
		if s.fix == "" {
			t.Errorf("%s was reported with no way to fix it", s.where)
		}
	}
}

// installedMark lays down a goguma-mark where uninstall would delete it, and
// points HOME somewhere empty so no real LaunchAgents are read.
func installedMark(t *testing.T) (*Context, *bytes.Buffer, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	mark := filepath.Join(bin, "goguma-mark")
	if err := os.WriteFile(mark, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	ctx := &Context{
		Layout: paths.Layout{BinDir: bin, StateDir: t.TempDir()},
		Out:    render.NewPlain(&out),
	}
	return ctx, &out, mark
}

// One wrap that can't be put back stops the whole uninstall, before anything
// is asked or removed: goguma-mark stays, so the job keeps running, and the
// command fails so nobody reads it as a clean uninstall.
func TestUninstallStopsAndKeepsGogumaMarkWhenAWrapCantBePutBack(t *testing.T) {
	ctx, out, mark := installedMark(t)
	edited := "0 9 * * * " + mark + " calendar-sync /usr/local/bin/calendar-sync\n"
	store := fakeCrontab(t, edited)

	if err := runUninstall(ctx, []string{"--yes"}); err == nil {
		t.Fatal("uninstall succeeded with a wrapped job it couldn't put back")
	}
	if _, err := os.Stat(mark); err != nil {
		t.Errorf("goguma-mark was removed, so the wrapped job now fails on every run: %v", err)
	}
	if b, _ := os.ReadFile(store); string(b) != edited {
		t.Errorf("the crontab was changed:\n%s", b)
	}
	if !strings.Contains(out.String(), "crontab line 1") || !strings.Contains(out.String(), "fix:") {
		t.Errorf("the job and how to fix it weren't reported:\n%s", out.String())
	}
}

// A restore that fails part way stops the uninstall the same way.
func TestUninstallStopsAndKeepsGogumaMarkWhenARestoreFails(t *testing.T) {
	ctx, _, mark := installedMark(t)
	wrapped := "0 9 * * * " + mark + " calendar-sync -- /usr/local/bin/calendar-sync\n"
	store := fakeCrontab(t, wrapped)
	// A crontab that reads but refuses every write.
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"-l\" ]; then cat \"$FAKE_CRONTAB\"; exit 0; fi\n" +
		"echo 'crontab: permission denied' >&2; exit 1\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(store), "bin", "crontab"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := runUninstall(ctx, []string{"--yes"}); err == nil {
		t.Fatal("uninstall succeeded although the wrapped job couldn't be put back")
	}
	if _, err := os.Stat(mark); err != nil {
		t.Errorf("goguma-mark was removed, so the wrapped job now fails on every run: %v", err)
	}
	if b, _ := os.ReadFile(store); string(b) != wrapped {
		t.Errorf("the crontab was changed:\n%s", b)
	}
}
