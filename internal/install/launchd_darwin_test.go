package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/junnam586/goguma/internal/paths"
)

// parsePlist round-trips a plist through the system parser.
//
// The point is not to re-implement plist parsing but to fail the way launchd
// will. A malformed plist is not rejected loudly: launchctl declines to load it
// and the service simply never starts, which surfaces days later as "goguma
// isn't running" with nothing obviously wrong.
//
// plutil ships with macOS, so this needs nothing installed.
func parsePlist(t *testing.T, text string) map[string]string {
	t.Helper()

	cmd := exec.Command("plutil", "-lint", "-s", "-")
	cmd.Stdin = strings.NewReader(text)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("plutil rejects this plist (%v): %s\n%s", err, out, text)
	}

	// Read back the values that matter, each via plutil so the test agrees with
	// the parser launchd uses rather than with a regex over the source.
	out := map[string]string{}
	for _, key := range []string{
		"Label", "RunAtLoad", "KeepAlive", "ProcessType", "StandardErrorPath",
	} {
		c := exec.Command("plutil", "-extract", key, "raw", "-o", "-", "-")
		c.Stdin = strings.NewReader(text)
		if v, err := c.Output(); err == nil {
			out[key] = strings.TrimSpace(string(v))
		}
	}

	// ProgramArguments is an array, and `-extract ... raw` on an array yields
	// its element count rather than its contents, so each index is read out and
	// joined. Asserting against "3" is how this test first passed a lie.
	var args []string
	for i := 0; ; i++ {
		c := exec.Command("plutil", "-extract",
			fmt.Sprintf("ProgramArguments.%d", i), "raw", "-o", "-", "-")
		c.Stdin = strings.NewReader(text)
		v, err := c.Output()
		if err != nil {
			break
		}
		args = append(args, strings.TrimSpace(string(v)))
	}
	out["ProgramArguments"] = strings.Join(args, " ")
	return out
}

func TestDaemonPlistIsLoadable(t *testing.T) {
	got := parsePlist(t, daemonPlist(paths.DaemonLabel, "/Users/u/.local/bin/goguma-daemon", "/Users/u/Library/Logs/goguma"))

	if got["Label"] != paths.DaemonLabel {
		t.Errorf("Label = %q, want %q; launchctl addresses the job by this and "+
			"uninstall boots out that exact string", got["Label"], paths.DaemonLabel)
	}
	// RunAtLoad is what starts the daemon at login. Without it the install
	// succeeds, nothing runs, and the machine quietly stops waking.
	if got["RunAtLoad"] != "true" {
		t.Errorf("RunAtLoad = %q, want true", got["RunAtLoad"])
	}
	if got["ProcessType"] != "Background" {
		t.Errorf("ProcessType = %q, want Background", got["ProcessType"])
	}
	if !strings.Contains(got["ProgramArguments"], "goguma-daemon") {
		t.Errorf("ProgramArguments = %q, want the daemon binary", got["ProgramArguments"])
	}
}

// TestDaemonPlistKeepAliveOnlyRestartsFailures pins the shape of KeepAlive.
//
// A bare <true/> would restart the daemon whatever happened to it, including
// the deliberate stop uninstall performs, so uninstall would race a service
// that keeps coming back. The dictionary form restarts only on unsuccessful
// exit.
func TestDaemonPlistKeepAliveOnlyRestartsFailures(t *testing.T) {
	text := daemonPlist(paths.DaemonLabel, "/bin/true", "/tmp")
	parsePlist(t, text) // still has to be a valid plist

	if !strings.Contains(text, "SuccessfulExit") {
		t.Error("KeepAlive has no SuccessfulExit key, so a deliberate stop " +
			"during uninstall would be undone by launchd restarting it")
	}
}

func TestHelperPlistCarriesItsOwner(t *testing.T) {
	const uid = 501
	got := parsePlist(t, helperPlist(paths.HelperLabel, "/usr/local/libexec/goguma-helper", uid))

	if got["Label"] != paths.HelperLabel {
		t.Errorf("Label = %q, want %q", got["Label"], paths.HelperLabel)
	}
	// The helper only accepts requests from the uid it was installed for, so
	// losing this argument makes it refuse the daemon it exists to serve.
	if !strings.Contains(got["ProgramArguments"], "--owner-uid") ||
		!strings.Contains(got["ProgramArguments"], "501") {
		t.Errorf("ProgramArguments = %q, want --owner-uid %d", got["ProgramArguments"], uid)
	}
	// Unlike the daemon, the helper should come back from anything: it is what
	// clears a sleep block stranded by a crash, and a machine left blocked
	// never sleeps again until someone notices.
	if got["KeepAlive"] != "true" {
		t.Errorf("KeepAlive = %q, want true", got["KeepAlive"])
	}
}

// TestPlistsSurviveAwkwardPaths is the injection check.
//
// Both plists are built with Sprintf into XML. A home directory containing an
// ampersand or a quote is ordinary, and unescaped it produces a document that
// plutil rejects — which means an install that reports success and a service
// that never loads.
func TestPlistsSurviveAwkwardPaths(t *testing.T) {
	for _, path := range []string{
		"/Users/a b/bin/goguma-daemon",
		"/Users/tom&jerry/bin/goguma-daemon",
		`/Users/o'brien/bin/goguma-daemon`,
		"/Users/<script>/bin/goguma-daemon",
	} {
		t.Run(path, func(t *testing.T) {
			cmd := exec.Command("plutil", "-lint", "-s", "-")
			cmd.Stdin = strings.NewReader(daemonPlist(paths.DaemonLabel, path, "/tmp/logs"))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("a home directory of this shape produces a plist launchd "+
					"cannot load: %v: %s", err, out)
			}
		})
	}
}

// fakeStager is helperStager with root replaced by the test's own user, so
// the real install sequence runs end to end in a temporary folder. Ownership
// flags are dropped because only root can give files away; the rootOnly check
// is recorded rather than enforced, because nothing a test creates is root's.
type fakeStager struct {
	verified []string
	checked  []string
	commands [][]string
	// afterVerify is how many root commands had run when verify was called.
	afterVerify int
}

func (f *fakeStager) stager(t *testing.T, verify func(path string) error) helperStager {
	return helperStager{
		root: func(args ...string) error {
			f.commands = append(f.commands, args)
			var kept []string
			for i := 0; i < len(args); i++ {
				if args[i] == "-o" || args[i] == "-g" {
					i++
					continue
				}
				kept = append(kept, args[i])
			}
			out, err := exec.Command(kept[0], kept[1:]...).CombinedOutput()
			if err != nil {
				t.Logf("%v: %s", kept, out)
			}
			return err
		},
		verify: func(path string) error {
			f.verified = append(f.verified, path)
			f.afterVerify = len(f.commands)
			return verify(path)
		},
		rootOnly: func(path string) error {
			f.checked = append(f.checked, path)
			return nil
		},
	}
}

// The helper is verified as the root-owned staged copy and never as the
// source, and the source is never read again once that check has passed.
//
// This used to verify the source, in a folder the user can write to, and then
// copy it in with sudo. Anything running as the user could swap the file in
// between, and the user's own password installed the swap as root. Here the
// source is swapped at the worst possible moment, during verification, and
// what lands must still be the bytes that were verified.
func TestHelperIsVerifiedAsTheStagedCopyNeverTheSource(t *testing.T) {
	src := filepath.Join(t.TempDir(), "goguma-helper")
	if err := os.WriteFile(src, []byte("the real helper"), 0o755); err != nil {
		t.Fatal(err)
	}
	libexec := filepath.Join(t.TempDir(), "libexec")
	dst := filepath.Join(libexec, "goguma-helper")

	var f fakeStager
	err := f.stager(t, func(path string) error {
		if b, _ := os.ReadFile(path); string(b) != "the real helper" {
			t.Errorf("verified %q, not what was offered", b)
		}
		return os.WriteFile(src, []byte("swapped in after the check"), 0o755)
	}).install(src, dst)
	if err != nil {
		t.Fatalf("install: %v", err)
	}

	staged := filepath.Join(libexec, ".goguma-helper.staging", "goguma-helper")
	if len(f.verified) != 1 || f.verified[0] != staged {
		t.Errorf("verified %v, want only the staged copy %s", f.verified, staged)
	}
	if b, _ := os.ReadFile(dst); string(b) != "the real helper" {
		t.Errorf("installed %q, not the bytes that were verified", b)
	}
	for _, cmd := range f.commands[f.afterVerify:] {
		if slices.Contains(cmd, src) {
			t.Errorf("the source was used after verification: %v", cmd)
		}
	}
	// The folder is checked before root writes into it, and the staged copy
	// before it is verified.
	if len(f.checked) != 2 || f.checked[0] != libexec || f.checked[1] != staged {
		t.Errorf("ownership checked on %v, want %s then %s", f.checked, libexec, staged)
	}
	if _, err := os.Stat(filepath.Dir(staged)); !os.IsNotExist(err) {
		t.Error("the staging folder was left behind")
	}
}

// A helper that fails the policy never reaches its destination, and an
// existing helper there is left exactly as it was.
func TestARefusedHelperIsNeverPutInPlace(t *testing.T) {
	src := filepath.Join(t.TempDir(), "goguma-helper")
	if err := os.WriteFile(src, []byte("ad-hoc"), 0o755); err != nil {
		t.Fatal(err)
	}
	libexec := t.TempDir()
	dst := filepath.Join(libexec, "goguma-helper")
	if err := os.WriteFile(dst, []byte("the old helper"), 0o755); err != nil {
		t.Fatal(err)
	}

	var f fakeStager
	err := f.stager(t, func(string) error {
		return helperPolicy(Signature{Valid: true, AdHoc: true}, nil, src, false)
	}).install(src, dst)
	if err == nil {
		t.Fatal("a refused helper was installed")
	}
	if b, _ := os.ReadFile(dst); string(b) != "the old helper" {
		t.Errorf("the installed helper was replaced with %q", b)
	}
	if _, err := os.Stat(filepath.Join(libexec, ".goguma-helper.staging")); !os.IsNotExist(err) {
		t.Error("the refused copy was left in the staging folder")
	}
}

// rootOnly is what makes the staged copy a path the user can't change, so it
// has to refuse anything the user owns, anything another user could write,
// and a symbolic link it would otherwise follow somewhere unchecked.
func TestRootOnlyRefusesAnythingTheUserCouldChange(t *testing.T) {
	if err := rootOnly(t.TempDir()); err == nil {
		t.Error("a folder the user owns was accepted")
	}
	if err := rootOnly("/tmp"); err == nil {
		t.Error("/tmp, a symbolic link to a world-writable folder, was accepted")
	}
	if err := rootOnly("/usr/bin"); err != nil {
		t.Errorf("/usr/bin is root's all the way up and was refused: %v", err)
	}
}
