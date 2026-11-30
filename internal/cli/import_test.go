package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/junnam586/goguma/internal/paths"
	"github.com/junnam586/goguma/internal/render"
	"github.com/junnam586/goguma/internal/scan"
)

func systemWideCandidate(file, command string) scan.Candidate {
	return scan.Candidate{Entry: scan.Entry{
		Name:       "nightly-report",
		Source:     scan.SourceLaunchd,
		Schedule:   "0 3 * * *",
		Command:    command,
		File:       file,
		Label:      "com.example.nightly-report",
		SystemWide: true,
	}}
}

func bufferedContext(t *testing.T) (*Context, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	return &Context{
		Layout: paths.Layout{StateDir: t.TempDir(), BinDir: t.TempDir()},
		Out:    render.NewPlain(&out),
	}, &out
}

// --yes takes the recommended option for every job, and for a system-wide job
// that must never be the wrapper: it would make a root daemon, or every user's
// session, run a file in this user's home folder.
func TestImportNeverWrapsASystemWideJobUnasked(t *testing.T) {
	for _, file := range []string{
		"/Library/LaunchDaemons/com.example.nightly-report.plist",
		"/Library/LaunchAgents/com.example.nightly-report.plist",
	} {
		for _, command := range []string{"/usr/local/bin/nightly-report --full", "sh"} {
			ctx, _ := bufferedContext(t)
			c := systemWideCandidate(file, command)
			got := chooseAction(ctx, c, []scan.Candidate{c}, nil, true)
			if got != actionPattern && got != actionWakeOnly {
				t.Errorf("%s running %q: chose %v, want pattern or wake-only", file, command, got)
			}
		}
	}
}

// Asked by hand, the wrapper isn't on the menu, and typing "w" anyway is
// answered with why, not obeyed.
func TestImportRefusesToWrapASystemWideJobWhenAsked(t *testing.T) {
	ctx, out := bufferedContext(t)
	c := systemWideCandidate("/Library/LaunchDaemons/com.example.nightly-report.plist",
		"/usr/local/bin/nightly-report --full")

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString("w\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	stdin := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = stdin; r.Close() })

	if got := chooseAction(ctx, c, []scan.Candidate{c}, nil, false); got == actionWrap {
		t.Fatal("a system-wide job was wrapped because someone typed w")
	}
	if strings.Contains(out.String(), "[w] wrap") {
		t.Errorf("the wrapper was offered for a system-wide job:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "runs as root, so goguma won't wrap it") {
		t.Errorf("the refusal didn't say why:\n%s", out.String())
	}
}

// Registration refuses too, before anything is registered, so nothing that
// reaches it by another route can make the wrap happen or leave behind a job
// waiting for a wrapper that will never report.
func TestRegisteringAWrapForASystemWideJobIsRefused(t *testing.T) {
	ctx, _ := bufferedContext(t)
	c := systemWideCandidate("/Library/LaunchDaemons/com.example.nightly-report.plist",
		"/usr/local/bin/nightly-report --full")

	err := registerCandidate(ctx, c, actionWrap)
	if err == nil || !strings.Contains(err.Error(), "won't wrap") {
		t.Fatalf("registering a wrap for a system-wide job returned %v", err)
	}
}
