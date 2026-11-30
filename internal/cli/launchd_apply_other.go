//go:build !darwin

package cli

import "fmt"

func applyLaunchdWrap(_ *Context, _, _, _, _, _ string) error {
	return fmt.Errorf("launchd only exists on macOS")
}

// launchdUnwrap has nothing in it here: without launchd there is nothing
// goguma could have wrapped.
type launchdUnwrap struct{ path string }

func planLaunchdRestore(_ *Context, _ string) ([]launchdUnwrap, []stuckWrap) { return nil, nil }

func restoreLaunchdWrap(_ *Context, _ launchdUnwrap) error {
	return fmt.Errorf("launchd only exists on macOS")
}
