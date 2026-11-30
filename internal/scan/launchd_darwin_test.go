package scan

import (
	"encoding/json"
	"testing"
)

// A StartCalendarInterval array is several fire times. The common shape
// (same minute, different hours) is exactly expressible as a cron list, and
// dropping all but the first fire silently lost the overnight one, the only
// fire goguma matters for.
func TestCalendarArrayMergesIntoOneCron(t *testing.T) {
	raw := json.RawMessage(`[
		{"Hour": 14, "Minute": 0},
		{"Hour": 2, "Minute": 0}
	]`)
	if got := cronFromCalendar(raw); got != "0 2,14 * * *" {
		t.Errorf("cronFromCalendar = %q, want the union %q", got, "0 2,14 * * *")
	}
}

// Entries that differ in more than one field have no single cron form.
// Falling back to the first entry is the documented behavior; inventing an
// approximation would schedule wakes at the wrong times.
func TestCalendarArrayUnmergeableFallsBackToFirst(t *testing.T) {
	raw := json.RawMessage(`[
		{"Hour": 2, "Minute": 0},
		{"Hour": 14, "Minute": 30, "Weekday": 5}
	]`)
	if got := cronFromCalendar(raw); got != "0 2 * * *" {
		t.Errorf("cronFromCalendar = %q, want the first entry %q", got, "0 2 * * *")
	}
}

func TestCalendarArrayMergesWeekdays(t *testing.T) {
	raw := json.RawMessage(`[
		{"Hour": 9, "Minute": 30, "Weekday": 1},
		{"Hour": 9, "Minute": 30, "Weekday": 5}
	]`)
	if got := cronFromCalendar(raw); got != "30 9 * * 1,5" {
		t.Errorf("cronFromCalendar = %q, want %q", got, "30 9 * * 1,5")
	}
}

// A system-wide job is scanned like any other, so it can still be woken for,
// but it is never offered for wrapping. The wrapper lives in the user's home
// folder, and a root daemon or a global agent running it would run whatever
// any program the user runs last wrote there, as root or in someone else's
// session.
func TestSystemWidePlistsAreScannedButNeverWrappable(t *testing.T) {
	p := launchdPlist{
		Label:            "com.example.nightly",
		ProgramArguments: []string{"/usr/local/bin/nightly"},
		StartCalendar:    json.RawMessage(`{"Hour": 3, "Minute": 0}`),
	}
	cases := []struct {
		path       string
		systemWide bool
	}{
		{"/Users/someone/Library/LaunchAgents/com.example.nightly.plist", false},
		{"/Library/LaunchAgents/com.example.nightly.plist", true},
		{"/Library/LaunchDaemons/com.example.nightly.plist", true},
		{"/Library/LaunchDaemons/../LaunchDaemons/com.example.nightly.plist", true},
	}
	for _, c := range cases {
		e := entryFromPlist(p, p.Label, c.path)
		if e.Schedule != "0 3 * * *" {
			t.Errorf("%s: schedule = %q, so the job would no longer be woken for", c.path, e.Schedule)
		}
		if e.SystemWide != c.systemWide {
			t.Errorf("%s: SystemWide = %v, want %v", c.path, e.SystemWide, c.systemWide)
		}
		if e.Wrappable == c.systemWide {
			t.Errorf("%s: Wrappable = %v; a system-wide job must never be wrappable "+
				"and a personal one should be", c.path, e.Wrappable)
		}
	}
}
