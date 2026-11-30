package install

import (
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// Signature is what macOS says about a binary this installer is about to place
// as root.
type Signature struct {
	// Valid is whether the signature checks out. A binary that has been
	// modified since it was signed fails here.
	Valid bool
	// Authority is the leaf signing identity, e.g.
	// "Developer ID Application: Some Name (TEAMID)". Empty for an ad-hoc
	// signature, which is what a local build gets.
	Authority string
	// AdHoc is a signature with no identity behind it. Normal when someone has
	// built from source; not what a downloaded copy should ever have.
	AdHoc bool
	// DeveloperID is whether the signature chains to Apple's Developer ID
	// authority, as checked by codesign against developerIDRequirement. This,
	// not the Authority text, is what the install policy trusts: the text is
	// whatever name the signing certificate carries, and anyone can make a
	// certificate with any name.
	DeveloperID bool
}

// Describe returns a line for a human, or "" when there is nothing to say.
func (s Signature) Describe() string {
	switch {
	case !s.Valid:
		return ""
	case s.AdHoc:
		return "locally built (ad-hoc signature, no identity)"
	case s.Authority != "":
		return "signed by " + s.Authority
	default:
		return "signed"
	}
}

// authorityLine pulls the leaf authority out of `codesign -dvvv` output. The
// first Authority line is the leaf; the ones after it are the CA chain.
var authorityLine = regexp.MustCompile(`(?m)^Authority=(.+)$`)

// developerIDRequirement is the code requirement Gatekeeper uses for a
// Developer ID program: Apple's root at the top, Apple's Developer ID
// intermediate below it (the 6.2.6 extension), and a Developer ID Application
// leaf (the 6.1.13 extension). A self-made certificate named "Developer ID
// Application: ..." fails it, because Apple did not issue it.
//
// It does not pin a team. The release workflow signs with whatever identity
// its MACOS_SIGN_IDENTITY secret names, so the team is not knowable from the
// repository, and a fork signing its own releases has a different one.
const developerIDRequirement = "=anchor apple generic" +
	" and certificate 1[field.1.2.840.113635.100.6.2.6] exists" +
	" and certificate leaf[field.1.2.840.113635.100.6.1.13] exists"

// checkSignature asks macOS whether a binary is intact and who signed it.
//
// This exists because the installer's most dangerous moment is copying a
// binary to a root-owned path and loading it as a LaunchDaemon. Everything
// else the tool says about that helper is a claim; this is the one check that
// can be run against the bytes actually being installed, and macOS does it,
// not goguma.
//
// A failure to *run* codesign is not a failure of the binary, so it returns
// no error and an invalid Signature. helperPolicy decides what that means.
func checkSignature(path string) (Signature, error) {
	if err := exec.Command("codesign", "--verify", "--strict", path).Run(); err != nil {
		var ee *exec.ExitError
		if ok := asExitError(err, &ee); ok {
			// codesign ran and said no. That is the case worth stopping for:
			// the binary does not match what was signed.
			return Signature{Valid: false}, fmt.Errorf(
				"%s does not match its signature; it may have been modified since it was built", path)
		}
		// codesign missing or unrunnable. Nothing learned, nothing claimed.
		return Signature{Valid: false}, nil
	}

	out, err := exec.Command("codesign", "-dvvv", path).CombinedOutput()
	if err != nil {
		return Signature{Valid: true}, nil
	}
	text := string(out)
	if strings.Contains(text, "Signature=adhoc") {
		return Signature{Valid: true, AdHoc: true}, nil
	}
	sig := Signature{Valid: true}
	if m := authorityLine.FindStringSubmatch(text); m != nil {
		sig.Authority = strings.TrimSpace(m[1])
	}
	sig.DeveloperID = exec.Command("codesign", "--verify", "--strict",
		"-R", developerIDRequirement, path).Run() == nil
	return sig, nil
}

// helperPolicy decides whether a helper with this signature may be installed
// as root.
//
// A signature that does not match the bytes is refused whatever else is said.
// A Developer ID is accepted. Everything else (ad-hoc, another identity, or a
// codesign that could not run) is refused unless allowAdHoc says the user built
// this helper themselves. Ad-hoc used to be accepted on the grounds that it is
// what a source build has, but it is also what any replacement binary has:
// signing one ad-hoc takes a single command and no identity, so accepting it
// checked nothing about who made the file.
func helperPolicy(sig Signature, verifyErr error, path string, allowAdHoc bool) error {
	if verifyErr != nil {
		return fmt.Errorf("%w\n  refusing to install it as root; download goguma again from the releases page",
			verifyErr)
	}
	if sig.DeveloperID || allowAdHoc {
		return nil
	}
	var what string
	switch {
	case !sig.Valid:
		what = "couldn't be checked, because codesign didn't run"
	case sig.AdHoc:
		what = "has an ad-hoc signature, with no identity behind it"
	case sig.Authority != "":
		what = fmt.Sprintf("is signed by %q, which isn't a Developer ID", sig.Authority)
	default:
		what = "isn't signed with a Developer ID"
	}
	return fmt.Errorf("the helper at %s %s, so it won't be installed as root.\n"+
		"  A released goguma is signed with a Developer ID; download it again from the releases page.\n"+
		"  If you built this helper yourself, say so: goguma install --allow-adhoc-helper", path, what)
}

func asExitError(err error, target **exec.ExitError) bool {
	ee, ok := err.(*exec.ExitError)
	if ok {
		*target = ee
	}
	return ok
}
