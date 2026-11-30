package cli

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/junnam586/goguma/internal/model"
	"github.com/junnam586/goguma/internal/scan"
)

// applyCrontabWrap puts the wrapper into the user's crontab.
//
// `import` used to end by printing the new line and telling the user to run
// `crontab -e` and paste it. That is a setup command finishing with homework,
// and the cost of skipping the homework is invisible: the job is already
// registered as exactly-timed, so it just records "never detected" on every
// run afterwards and produces a warning about a configuration the user was
// never told was incomplete.
//
// The old code declined to do this on the grounds that editing a file the user
// owns is a bigger promise than the command should make. The promise is fine;
// what was missing was the care that earns it:
//
//   - the original is copied to `crontab.backup` before anything is written,
//     so there is always something to put back
//   - the rewrite is a single line, checked against the command the scan saw,
//     so a crontab edited in the meantime is refused rather than clobbered
//   - the result is read back and re-parsed, and the old crontab is restored
//     if the wrapped job is not in it
func applyCrontabWrap(ctx *Context, entryLine int, oldCommand, wrapped string) error {
	before, err := readCrontab()
	if err != nil {
		return err
	}

	after, err := scan.ReplaceCrontabCommand(before, entryLine, oldCommand, wrapped)
	if err != nil {
		return err
	}

	backup := ctx.Layout.CrontabBackup()
	if err := os.WriteFile(backup, []byte(before), 0o600); err != nil {
		return fmt.Errorf("couldn't save a backup to %s, so nothing was changed: %w", backup, err)
	}

	if err := installCrontab(after); err != nil {
		return fmt.Errorf("couldn't write the crontab (the original is untouched): %w", err)
	}

	// Read back rather than trust the exit status. `crontab` accepts input and
	// reports success in cases where what lands is not what was sent.
	live, err := readCrontab()
	if err != nil || !wrappedIsLive(live, entryLine, wrapped) {
		if restoreErr := installCrontab(before); restoreErr != nil {
			return fmt.Errorf(
				"the crontab was changed and couldn't be verified or restored; "+
					"your original is saved at %s: %w", backup, restoreErr)
		}
		return fmt.Errorf("the change didn't take, so the crontab was put back as it was")
	}
	return nil
}

// wrappedIsLive re-parses the installed crontab and confirms the job on that
// line really is the wrapped one.
func wrappedIsLive(text string, line int, wrapped string) bool {
	for _, e := range scan.ParseCrontab(text) {
		if e.Line == line && e.Command == wrapped {
			return true
		}
	}
	return false
}

// isSlug reports whether s is a job name exactly as model.Slug writes it,
// which is the only kind of name goguma ever puts after the wrapper.
func isSlug(s string) bool { return s != "" && model.Slug(s) == s }

// crontabUnwrap is one crontab line goguma wrapped, and what it said before.
type crontabUnwrap struct {
	line              int
	wrapped, original string
}

// crontabWraps finds every crontab line that runs markPath, sorted into the
// ones uninstall can put back and the ones it can't.
//
// A line goguma wrote is exactly `<markPath> <job> -- <original>`, with the
// path quoted the way wrapCommand quotes it, so taking the prefix off gives
// back the original byte for byte. A line that mentions the wrapper in any
// other shape has been edited since, and is reported rather than guessed at.
func crontabWraps(text, markPath string) ([]crontabUnwrap, []stuckWrap) {
	var restorable []crontabUnwrap
	var stuck []stuckWrap
	prefix := shellQuote(markPath) + " "
	for _, e := range scan.ParseCrontab(text) {
		if !strings.Contains(e.Command, markPath) {
			continue
		}
		slug, original, found := strings.Cut(strings.TrimPrefix(e.Command, prefix), " -- ")
		if !strings.HasPrefix(e.Command, prefix) || !found || !isSlug(slug) || original == "" {
			stuck = append(stuck, stuckWrap{
				where: fmt.Sprintf("crontab line %d", e.Line),
				why:   "it has been changed since goguma wrapped it",
				fix: fmt.Sprintf("run 'crontab -e', take %s, the job name and the -- after it "+
					"off line %d, then run goguma uninstall again", shellQuote(markPath), e.Line),
			})
			continue
		}
		restorable = append(restorable, crontabUnwrap{line: e.Line, wrapped: e.Command, original: original})
	}
	return restorable, stuck
}

// restoreCrontabWraps puts the original commands back, with the same care
// applyCrontabWrap takes on the way in: a backup first, every line checked
// against what was planned, the result read back, and the old crontab
// reinstalled if it doesn't match.
//
// The backup has its own name so the copy of the original that the wrap made,
// crontab.backup, is never overwritten with the wrapped version.
func restoreCrontabWraps(ctx *Context, before string, wraps []crontabUnwrap) error {
	after := before
	for _, w := range wraps {
		var err error
		if after, err = scan.ReplaceCrontabCommand(after, w.line, w.wrapped, w.original); err != nil {
			return err
		}
	}

	backup := filepath.Join(ctx.Layout.StateDir, "crontab.before-uninstall")
	if err := os.MkdirAll(ctx.Layout.StateDir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(backup, []byte(before), 0o600); err != nil {
		return fmt.Errorf("couldn't save a backup to %s, so nothing was changed: %w", backup, err)
	}
	if err := installCrontab(after); err != nil {
		return fmt.Errorf("couldn't write the crontab (the original is untouched): %w", err)
	}

	live, err := readCrontab()
	for _, w := range wraps {
		if err == nil && wrappedIsLive(live, w.line, w.original) {
			continue
		}
		if restoreErr := installCrontab(before); restoreErr != nil {
			return fmt.Errorf(
				"the crontab was changed and couldn't be verified or restored; "+
					"the wrapped version is saved at %s: %w", backup, restoreErr)
		}
		return fmt.Errorf("the change didn't take, so the crontab was put back as it was")
	}
	return nil
}

// readCrontabIfAny is readCrontab for a caller that has to tell "there is no
// crontab" apart from "the crontab couldn't be read". Uninstall does: the
// first means nothing there was wrapped, and the second means it can't know.
func readCrontabIfAny() (string, error) {
	out, err := exec.Command("crontab", "-l").Output()
	if err == nil {
		return string(out), nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		// No crontab command at all, so nothing can have been written there.
		return "", nil
	}
	if len(out) == 0 && bytes.Contains(exitErr.Stderr, []byte("no crontab")) {
		return "", nil
	}
	if msg := bytes.TrimSpace(exitErr.Stderr); len(msg) > 0 {
		return "", fmt.Errorf("couldn't read your crontab: %s", msg)
	}
	return "", fmt.Errorf("couldn't read your crontab: %w", err)
}

func readCrontab() (string, error) {
	out, err := exec.Command("crontab", "-l").Output()
	if err != nil {
		// An empty crontab exits non-zero on most platforms, which is not a
		// failure to read one.
		if len(out) == 0 {
			return "", fmt.Errorf("couldn't read your crontab: %w", err)
		}
	}
	return string(out), nil
}

func installCrontab(text string) error {
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = bytes.NewReader([]byte(text))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if stderr.Len() > 0 {
			return fmt.Errorf("%s", bytes.TrimSpace(stderr.Bytes()))
		}
		return err
	}
	return nil
}
