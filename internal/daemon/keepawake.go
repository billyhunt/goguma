package daemon

import (
	"errors"
	"fmt"
	"time"

	"github.com/junnam586/goguma/internal/config"
	"github.com/junnam586/goguma/internal/ipc"
	"github.com/junnam586/goguma/internal/model"
	"github.com/junnam586/goguma/internal/power"
	"github.com/junnam586/goguma/internal/store"
)

// Bounds on a manual keep-awake window.
//
// The floor exists because a request measured in seconds is almost always a
// mistyped unit, and a window shorter than a tick would be released before the
// user saw it take effect.
//
// The ceiling is the safeguard for a timed window: a hold nobody remembers is
// exactly the failure the safety chapter exists to prevent (a laptop held
// awake in a bag overnight), and a bounded window ends by itself. Twelve hours
// is longer than any deliberate timed use and still cannot run past a working
// day.
//
// The one unbounded form is KeepAwakeUntilCutout, and it is bounded by the
// battery instead: on battery power it ends at low_battery_cutout_pct whether
// the lid is open or closed. On AC power it holds until it is released, which
// is what it was asked for; the thermal cutout still applies to it.
const (
	MinKeepAwake = time.Minute
	MaxKeepAwake = 12 * time.Hour
)

// keepAwakeJob is the synthetic job the manual hold hangs off.
//
// Built as an ordinary hold rather than a second sleep-blocking mechanism on
// purpose. A parallel path would have to re-derive cutout release, shutdown
// release, and helper syncing, and would drift away from the job path the
// first time any of the three changed. As a hold it gets all of them for free.
//
// DetectNone is exactly the right mode: hold.deadline gives a wake-only hold a
// fixed window running from fireAt for its ceiling, with nothing to observe and
// no reason to extend, which is the whole of what "keep this machine awake for
// 30 minutes" means.
//
// It is never handed to the store, so it reaches neither jobs.json, the job
// list, Groups(), the warning sweep, nor the miss-risk model; all of those read
// registered jobs, not open holds.
func keepAwakeJob() *model.Job {
	return &model.Job{
		ID:        model.KeepAwakeJobID,
		Name:      "manual keep-awake",
		Detection: model.DetectNone,
	}
}

// KeepAwake opens, replaces, or releases the manual keep-awake window.
//
// A non-positive duration cancels, so one entry point covers both directions
// and a client cannot get into the state of having asked for a window it has
// no matching call to close.
func (d *Daemon) KeepAwake(want time.Duration, now time.Time) (ipc.KeepAwakeResp, error) {
	return d.keepAwake(want, false, false, now)
}

// KeepAwakeUntilCutout opens a manual keep-awake with no time limit, replacing
// any window that is open. It ends when the battery falls to
// low_battery_cutout_pct on battery power, when a safety cutout fires, or when
// it is released.
func (d *Daemon) KeepAwakeUntilCutout(now time.Time) (ipc.KeepAwakeResp, error) {
	return d.keepAwake(0, false, true, now)
}

// ExtendKeepAwake adds to the current window's deadline, or opens a window of
// that length from now if none is open. The total is clamped like any request.
func (d *Daemon) ExtendKeepAwake(add time.Duration, now time.Time) (ipc.KeepAwakeResp, error) {
	if add <= 0 {
		return ipc.KeepAwakeResp{}, fmt.Errorf("nothing to add: %s", model.HumanDuration(add))
	}
	// Capped so adding the time left cannot overflow into a negative, which
	// would read as a cancel. Above the ceiling, so it still reports Clamped.
	return d.keepAwake(min(add, 2*MaxKeepAwake), true, false, now)
}

func (d *Daemon) keepAwake(want time.Duration, extend, untilCutout bool, now time.Time) (ipc.KeepAwakeResp, error) {
	if want <= 0 && !untilCutout {
		d.releaseKeepAwake(now)
		return ipc.KeepAwakeResp{}, nil
	}

	// Refuse while a cutout is latched, exactly as openDueWindows does.
	//
	// This is not merely tidy. evaluateCutouts stops firing once the latch is
	// engaged, so a hold opened during a latched cutout is not released by the
	// next pass; it would sit out its full window on a machine already judged
	// too hot or too flat to be held awake. Refusing is the only point at which
	// that can be caught.
	d.mu.RLock()
	cut := d.latch.Active()
	st, cutoutPct := d.lastState, d.cfg.LowBatteryCutoutPct
	d.mu.RUnlock()
	if cut != nil {
		return ipc.KeepAwakeResp{}, fmt.Errorf(
			"a safety cutout is active (%s); holds stay suspended until conditions recover", cut.Detail)
	}
	// An until-cutout hold opened at or below its own end point would be
	// released on the next tick, which reads as the request being ignored.
	if untilCutout && atLowBattery(st, cutoutPct) {
		return ipc.KeepAwakeResp{}, fmt.Errorf(
			"the battery is at %d%%, at or below the %d%% low-battery cutout; plug in first",
			st.BatteryPct, cutoutPct)
	}

	job := keepAwakeJob()

	// Take the assertion before touching the map: HoldIdleSleep is the slow
	// part (on Linux it deliberately waits 300ms) and holding d.mu across it
	// would stall every tick and every status call for its duration.
	h := &hold{job: job, fireAt: now, openedAt: now,
		batteryStart: batteryLevel(d.lastState), untilCutout: untilCutout}
	if a, err := d.plat.HoldIdleSleep("goguma: " + job.Name); err != nil {
		d.log.Error("couldn't hold idle sleep for a manual keep-awake", "err", err)
	} else {
		h.assertion = a
	}

	d.mu.Lock()
	prev, open := d.holds[model.KeepAwakeJobID]
	// Adding time to a hold with no deadline has nothing to add to, and
	// opening a timed window in its place would quietly shorten it.
	if extend && open && prev.untilCutout {
		d.mu.Unlock()
		if h.assertion != nil {
			if err := h.assertion.Release(); err != nil {
				d.log.Warn("releasing an unused idle assertion failed", "err", err)
			}
		}
		return ipc.KeepAwakeResp{}, fmt.Errorf(
			"keep-awake already runs until the battery cutout; end it with 'goguma awake off' or ask for a fixed time instead")
	}
	// The time left is read under the same lock as the replace, so a cancel
	// or a second extend cannot land in between and be undone or lost.
	if until := d.keepAwakeUntilLocked(); extend && until != nil {
		want += max(until.Sub(now), 0)
	}
	var clamped bool
	if !untilCutout {
		h.ceiling, clamped = clampKeepAwake(want)
	}
	// Replace rather than stack, unless extending. A plain request is a new
	// period starting now, not the sum of it and the last one. The old
	// hold is finished properly instead of being overwritten, because dropping
	// the map entry would strand its idle assertion with nothing left able to
	// release it; the machine would then refuse to idle-sleep until the daemon
	// restarted.
	if open {
		d.finishHoldLocked(prev, now, model.OutcomeOK)
	}
	d.holds[job.ID] = h
	d.syncKeepAwakeDisplayLocked()
	until := h.deadline()
	d.mu.Unlock()

	d.syncSleepBlock()
	if untilCutout {
		d.log.Info("keep-awake opened until the battery cutout", "cutout_pct", cutoutPct)
		d.event(store.Event{
			Kind: store.EventWindowOpened, JobID: job.ID, JobName: job.Name,
			Message: fmt.Sprintf("manual keep-awake until the battery reaches %d%%", cutoutPct),
		})
		return ipc.KeepAwakeResp{Active: true, UntilBatteryPct: cutoutPct}, nil
	}
	d.log.Info("keep-awake window opened",
		"for", h.ceiling, "until", until.Format(time.RFC3339), "clamped", clamped)
	d.event(store.Event{
		Kind: store.EventWindowOpened, JobID: job.ID, JobName: job.Name,
		Message: fmt.Sprintf("manual keep-awake for %s", model.HumanDuration(h.ceiling)),
	})
	return ipc.KeepAwakeResp{Active: true, Until: &until, Clamped: clamped}, nil
}

// atLowBattery reports whether the machine is on battery at or below pct.
// An unread battery (-1) is never low, matching EvaluateCutout.
func atLowBattery(st power.State, pct int) bool {
	return !st.OnAC && st.BatteryPct >= 0 && st.BatteryPct <= pct
}

// endKeepAwakeAtLowBattery releases an until-cutout keep-awake once the
// battery reaches the cutout on battery power.
//
// The safety cutout only fires with the lid closed, and it releases every
// hold and latches. This is the hold's own end point instead: it applies with
// the lid open too, because "until the battery is low" means the same thing
// either way, and it leaves job holds alone.
func (d *Daemon) endKeepAwakeAtLowBattery(st power.State, cfg config.Config, now time.Time) {
	if !atLowBattery(st, cfg.LowBatteryCutoutPct) {
		return
	}
	d.mu.Lock()
	h, ok := d.holds[model.KeepAwakeJobID]
	ended := ok && h.untilCutout
	if ended {
		d.finishHoldLocked(h, now, model.OutcomeOK)
	}
	d.mu.Unlock()
	if !ended {
		return
	}
	d.log.Info("keep-awake ended at the battery cutout",
		"battery_pct", st.BatteryPct, "cutout_pct", cfg.LowBatteryCutoutPct)
	d.syncSleepBlock()
}

// releaseKeepAwake closes the manual window if one is open, reporting whether
// there was one to close.
func (d *Daemon) releaseKeepAwake(now time.Time) bool {
	d.mu.Lock()
	h, ok := d.holds[model.KeepAwakeJobID]
	if ok {
		d.finishHoldLocked(h, now, model.OutcomeOK)
	}
	d.mu.Unlock()
	if !ok {
		return false
	}
	d.syncSleepBlock()
	return true
}

// syncKeepAwakeDisplay applies keep_display_awake to whatever manual window is
// open now, so flipping the setting takes effect without restarting the window.
func (d *Daemon) syncKeepAwakeDisplay() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.syncKeepAwakeDisplayLocked()
}

// syncKeepAwakeDisplayLocked makes the display assertion match the setting:
// held exactly while the setting is on and a manual keep-awake is open. Caller
// holds d.mu.
//
// Hung off the manual hold rather than kept by the daemon, so every path that
// ends the window (cancel, expiry, replacement, cutout, Sleep Now, shutdown)
// releases it through finishHoldLocked without having to know it exists.
//
// Taken under the lock, unlike the idle assertion. On macOS it is one
// in-process IOKit call, and elsewhere it is refused without doing anything,
// so there is no slow part to keep outside; and taking it outside would let a
// cancel land in between and leave a released window holding the screen on.
func (d *Daemon) syncKeepAwakeDisplayLocked() {
	h, open := d.holds[model.KeepAwakeJobID]
	want := open && d.cfg.KeepDisplayAwake
	switch {
	case want && h.displayAssertion == nil:
		a, err := d.plat.HoldDisplaySleep("goguma: manual keep-awake (display)")
		if errors.Is(err, power.ErrUnsupported) {
			return
		}
		if err != nil {
			d.log.Error("couldn't keep the display awake for a manual keep-awake", "err", err)
			return
		}
		h.displayAssertion = a
		d.log.Info("keeping the display awake too")
	case !want && open && h.displayAssertion != nil:
		d.releaseDisplayLocked(h)
		d.log.Info("letting the display sleep again")
	}
}

// releaseDisplayLocked drops a hold's display assertion, if it has one.
func (d *Daemon) releaseDisplayLocked(h *hold) {
	if h.displayAssertion == nil {
		return
	}
	if err := h.displayAssertion.Release(); err != nil {
		d.log.Warn("releasing display assertion failed", "job", h.job.ID, "err", err)
	}
	h.displayAssertion = nil
}

// keepAwakeUntilLocked reports the end of the manual window, nil when none is
// open or the open one has no time limit. Caller holds d.mu.
func (d *Daemon) keepAwakeUntilLocked() *time.Time {
	h, ok := d.holds[model.KeepAwakeJobID]
	if !ok || h.untilCutout {
		return nil
	}
	until := h.deadline()
	return &until
}

// keepAwakeUntilBatteryPctLocked reports the charge an until-cutout
// keep-awake ends at, 0 when none is open. Caller holds d.mu.
func (d *Daemon) keepAwakeUntilBatteryPctLocked() int {
	if h, ok := d.holds[model.KeepAwakeJobID]; ok && h.untilCutout {
		return d.cfg.LowBatteryCutoutPct
	}
	return 0
}

// clampKeepAwake bounds a requested window, reporting whether it had to move.
// The caller passes that back to the user: silently substituting a different
// duration for the one they typed reads as the command having been ignored.
func clampKeepAwake(want time.Duration) (time.Duration, bool) {
	switch {
	case want < MinKeepAwake:
		return MinKeepAwake, true
	case want > MaxKeepAwake:
		return MaxKeepAwake, true
	default:
		return want, false
	}
}
