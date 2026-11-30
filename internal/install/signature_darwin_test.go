package install

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The installer's most dangerous moment is copying a binary to a root-owned
// path and loading it as a LaunchDaemon. Everything else it prints about that
// binary is a claim; this is the one check made against the bytes, so it is
// worth proving it actually fails when the bytes change.
func TestTamperedBinaryFailsVerification(t *testing.T) {
	if _, err := exec.LookPath("codesign"); err != nil {
		t.Skip("codesign unavailable")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "victim")

	// Any Mach-O will do; /bin/echo is signed by Apple and always present.
	src, err := os.ReadFile("/bin/echo")
	if err != nil {
		t.Skip("no /bin/echo to copy")
	}
	if err := os.WriteFile(bin, src, 0o755); err != nil {
		t.Fatal(err)
	}

	if sig, err := checkSignature(bin); err != nil || !sig.Valid {
		t.Skipf("copy did not verify cleanly (%v); nothing to tamper with", err)
	}

	// One byte, in the middle, exactly what a modified download looks like.
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xFF
	if err := os.WriteFile(bin, b, 0o755); err != nil {
		t.Fatal(err)
	}

	sig, err := checkSignature(bin)
	if err == nil {
		t.Error("a modified binary passed verification")
	}
	if sig.Valid {
		t.Error("a modified binary reported a valid signature")
	}
}

// "Could not check" and "checked, and it is fine" must never look the same, so
// an unsigned binary reports nothing rather than reporting success.
func TestUnsignedBinarySaysNothingRatherThanClaimingSafety(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "plain")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sig, _ := checkSignature(bin)
	if sig.Describe() != "" && !sig.AdHoc {
		t.Errorf("unsigned binary described itself as %q", sig.Describe())
	}
}

// adHocCopy makes an ad-hoc signed binary, which is what a build from source
// has, and also what anyone can make from any binary in one command.
func adHocCopy(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("codesign"); err != nil {
		t.Skip("codesign unavailable")
	}
	src, err := os.ReadFile("/bin/echo")
	if err != nil {
		t.Skip("no /bin/echo to copy")
	}
	bin := filepath.Join(t.TempDir(), "goguma-helper")
	if err := os.WriteFile(bin, src, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("codesign", "--force", "--sign", "-", bin).CombinedOutput(); err != nil {
		t.Skipf("couldn't ad-hoc sign a copy: %s", out)
	}
	return bin
}

// An ad-hoc signature verifies, which is exactly why accepting it checked
// nothing: a swapped-in binary signs ad-hoc as easily as a source build does.
// It is refused unless the user says it is their own build.
func TestAdHocHelperIsRefusedUnlessOptedIn(t *testing.T) {
	bin := adHocCopy(t)

	sig, err := VerifyHelper(bin, false)
	if err == nil {
		t.Fatal("an ad-hoc helper was accepted without the opt-in")
	}
	if !sig.AdHoc {
		t.Errorf("the copy wasn't recognised as ad-hoc: %+v", sig)
	}
	if !strings.Contains(err.Error(), "--allow-adhoc-helper") {
		t.Errorf("the refusal doesn't say how to opt in: %v", err)
	}
	if _, err := VerifyHelper(bin, true); err != nil {
		t.Errorf("an ad-hoc helper was refused despite the opt-in: %v", err)
	}
}

// A real identity that isn't a Developer ID is not enough either. /bin/echo is
// signed by Apple's own platform identity, which is valid and is not a
// Developer ID, so it stands in for "signed, by someone else".
func TestOnlyADeveloperIDIsAcceptedWithoutTheOptIn(t *testing.T) {
	if _, err := exec.LookPath("codesign"); err != nil {
		t.Skip("codesign unavailable")
	}
	sig, err := checkSignature("/bin/echo")
	if err != nil || !sig.Valid || sig.AdHoc {
		t.Skipf("/bin/echo didn't verify as Apple-signed here (%+v, %v)", sig, err)
	}
	if sig.DeveloperID {
		t.Fatal("Apple's platform signature was taken for a Developer ID")
	}
	if _, err := VerifyHelper("/bin/echo", false); err == nil {
		t.Error("a helper without a Developer ID was accepted")
	}
}

func TestHelperPolicy(t *testing.T) {
	tampered := errors.New("does not match its signature")
	cases := []struct {
		name      string
		sig       Signature
		verifyErr error
		allow     bool
		ok        bool
	}{
		{"developer id", Signature{Valid: true, DeveloperID: true, Authority: "Developer ID Application: X (T)"}, nil, false, true},
		{"ad-hoc", Signature{Valid: true, AdHoc: true}, nil, false, false},
		{"ad-hoc, opted in", Signature{Valid: true, AdHoc: true}, nil, true, true},
		{"named like a developer id, isn't one", Signature{Valid: true, Authority: "Developer ID Application: X (T)"}, nil, false, false},
		{"couldn't check", Signature{}, nil, false, false},
		// The opt-in is for a build the user made, not for one that has been
		// changed since it was signed.
		{"tampered, opted in", Signature{}, tampered, true, false},
	}
	for _, c := range cases {
		err := helperPolicy(c.sig, c.verifyErr, "/x/goguma-helper", c.allow)
		if (err == nil) != c.ok {
			t.Errorf("%s: helperPolicy = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}
