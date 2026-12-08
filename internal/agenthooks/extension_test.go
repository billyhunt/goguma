package agenthooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// withHarnessHome points HOME at a sandbox holding only h's config directory,
// so nothing here touches the machine's real agents.
func withHarnessHome(t *testing.T, h Harness) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(ExpandHome(h.dir), 0o755); err != nil {
		t.Fatal(err)
	}
	return home
}

func ompHarness(t *testing.T) Harness {
	t.Helper()
	for _, h := range Harnesses {
		if h.ID == "omp" {
			return h
		}
	}
	t.Fatal("omp Harness is gone")
	return Harness{}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestOmpInstallWritesTheExtensionWithAnAbsolutePath. Oh My Pi spawns the
// command with whatever PATH it has, so a bare `goguma` would fail silently.
func TestOmpInstallWritesTheExtensionWithAnAbsolutePath(t *testing.T) {
	h := ompHarness(t)
	home := withHarnessHome(t, h)

	if _, err := Configure(h, "/opt/bin", false); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".omp", "agent", "extensions", "goguma-agent-hook.ts")
	if h.Path() != want {
		t.Fatalf("path = %s, want %s", h.Path(), want)
	}
	src := readFile(t, want)
	if !strings.Contains(src, `"/opt/bin/goguma"`) {
		t.Error("the extension does not name goguma by its absolute path")
	}
	if !strings.Contains(src, Marker) {
		t.Error("the extension does not carry the marker that identifies it as goguma's")
	}
	if st := Inspect(h, "/opt/bin"); !st.Installed || st.Stale || st.Err != nil {
		t.Errorf("state after install = %+v", st)
	}
}

// TestOmpMovedGogumaIsStaleUntilReinstalled. The file names the goguma that
// wrote it; once goguma moves, that path runs nothing until it is rewritten.
func TestOmpMovedGogumaIsStaleUntilReinstalled(t *testing.T) {
	h := ompHarness(t)
	withHarnessHome(t, h)

	if _, err := Configure(h, "/usr/local/bin", false); err != nil {
		t.Fatal(err)
	}
	if st := Inspect(h, "/opt/bin"); !st.Installed || !st.Stale {
		t.Fatalf("an extension for another goguma was not reported stale: %+v", st)
	}
	if _, err := Configure(h, "/opt/bin", false); err != nil {
		t.Fatal(err)
	}
	if st := Inspect(h, "/opt/bin"); !st.Installed || st.Stale || st.Err != nil {
		t.Errorf("reinstalling did not fix it: %+v", st)
	}
	if src := readFile(t, h.Path()); strings.Contains(src, "/usr/local/bin") {
		t.Error("the old location survived the reinstall")
	}
}

// TestOmpForeignFileIsRefusedAndUntouched. A file of that name without
// goguma's marker is somebody's own extension, and neither install nor remove
// may replace or delete it.
func TestOmpForeignFileIsRefusedAndUntouched(t *testing.T) {
	h := ompHarness(t)
	withHarnessHome(t, h)
	if err := os.MkdirAll(filepath.Dir(h.Path()), 0o755); err != nil {
		t.Fatal(err)
	}
	mine := "export default function () {}\n"
	if err := os.WriteFile(h.Path(), []byte(mine), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := Configure(h, "/opt/bin", false); err == nil {
		t.Error("installing over somebody else's file succeeded")
	}
	if _, err := Configure(h, "/opt/bin", true); err != nil {
		t.Errorf("removing found nothing of goguma's and still failed: %v", err)
	}
	if got := readFile(t, h.Path()); got != mine {
		t.Errorf("somebody else's file was changed:\n%s", got)
	}
	if st := Inspect(h, "/opt/bin"); st.Installed || st.Err == nil {
		t.Errorf("a foreign file should read as not installed, with a reason: %+v", st)
	}
}

// TestOmpRemoveDeletesOursAndIsSafeToRepeat.
func TestOmpRemoveDeletesOursAndIsSafeToRepeat(t *testing.T) {
	h := ompHarness(t)
	withHarnessHome(t, h)

	if _, err := Configure(h, "/opt/bin", false); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if _, err := Configure(h, "/opt/bin", true); err != nil {
			t.Fatalf("remove #%d: %v", i+1, err)
		}
		if _, err := os.Stat(h.Path()); !os.IsNotExist(err) {
			t.Fatalf("goguma's file is still there after remove #%d: %v", i+1, err)
		}
	}
}

// TestOmpExtensionParses runs the rendered extension through Bun's transpiler,
// the same one Oh My Pi loads it with. A syntax error there is an extension
// that silently never loads, and nothing on goguma's side would notice.
func TestOmpExtensionParses(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		t.Skip("bun is not installed")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "goguma-agent-hook.ts")
	if err := os.WriteFile(src, []byte(extensionSource(`/opt/my "odd" bin`)), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bun, "build", "--target=bun", src,
		"--external", "@oh-my-pi/pi-coding-agent",
		"--outfile", filepath.Join(dir, "out.js")).CombinedOutput()
	if err != nil {
		t.Fatalf("bun could not build the extension: %v\n%s", err, out)
	}
}
