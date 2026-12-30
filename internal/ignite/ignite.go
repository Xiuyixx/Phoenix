// Package ignite decides when to start the next 5-hour quota window and keeps
// the failure protection state.
//
// A 5-hour window starts with the first request after a reset. In reset
// mode Phoenix sends a minimal request at reset plus a grace period, inside
// a daily time window, so that the next window starts right away. In
// timetable mode it sends one at fixed times of day, every 5 hours from
// start_hour to end_hour, whether the window runs then or not: a request
// into a running window leaves its reset as it is, and one after the reset
// starts a new window, so that the windows of all accounts start at the
// same times of day. A target whose 5-hour quota is used up is the
// exception: it skips the slots before its reset, whose requests would be
// rejected.
package ignite

import (
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/failure"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// Some providers report an unstarted 5-hour window as a rolling placeholder:
// the reset time stays about 5 hours ahead and moves forward with every
// observation. A started window has a fixed reset time. Two observations tell
// them apart.
const (
	rollingWindow            = 5 * time.Hour
	rollingOffsetTolerance   = 120 * time.Second
	rollingMinObservation    = 2 * time.Second
	rollingDriftTolerance    = 3 * time.Second
	rollingMaxDriftTolerance = 10 * time.Second
)

// Schedule computes due times from the ignition settings.
type Schedule struct {
	Cfg config.Ignition
	Loc *time.Location
}

// Timetable reports whether the schedule runs on fixed times of day.
func (s Schedule) Timetable() bool { return s.Cfg.Timetable() }

// The ignition slots of a day are SlotInterval apart from start_hour, the
// last one not after end_hour. A target is ignited within SlotTolerance of
// a slot or waits for the next one: the tolerance covers a reset that
// falls a little after the slot, such as the grace seconds an earlier
// ignition added, and a retry after a failure. A slot missed by more than
// the tolerance is not made up for.
const (
	SlotInterval  = 5 * time.Hour
	SlotTolerance = 10 * time.Minute
)

// SendMargin is the last part of a slot's tolerance that the schedule
// leaves to the model list and the request itself: a request is planned
// SendMargin before the end of the tolerance at the latest (sendBy), so a
// timer that wakes a little late or a slow model list still gets it out
// within the tolerance.
const SendMargin = time.Minute

// windowLength is the length of the 5-hour window a successful ignition
// started.
const windowLength = 5 * time.Hour

// successResetSlack is how far the reset of the window a success started
// may lie before 5 hours after that success was recorded (when its
// confirmation finished) and still count as that window's reset.
const successResetSlack = 2 * time.Minute

// endHour is end_hour counted from the start of the day of start_hour:
// end_hour, or end_hour plus 24 when it is not after start_hour, so that
// the hours run on into the next day. The hours, not the times they fall
// at, decide: on a day when a daylight saving change skips end_hour, the
// hours still end on that day.
func (s Schedule) endHour() int {
	if s.Cfg.EndHour <= s.Cfg.StartHour {
		return s.Cfg.EndHour + 24
	}
	return s.Cfg.EndHour
}

// slot is one ignition slot: at is its time, close the end of its
// tolerance and sendBy the latest time a request is planned at
// (SendMargin before close).
type slot struct {
	at, close, sendBy time.Time
}

// SlotHours returns the hours of the slots of a day, counted from the
// start of the day of start_hour: start_hour and every SlotInterval after
// it, not after end_hour (endHour, plus 24 when the hours run into the
// next day) and before the next day's start_hour, which starts the next
// day's slots. An hour of 24 or more is on the next day. The settings
// page lists the same hours (ignitionSlots in internal/web/page.js).
func (s Schedule) SlotHours() []int {
	var out []int
	step := int(SlotInterval / time.Hour)
	for hour := s.Cfg.StartHour; hour <= s.endHour() && hour < s.Cfg.StartHour+24; hour += step {
		out = append(out, hour)
	}
	return out
}

// daySlots returns the slots of the ignition hours that start on the
// local date of day, in order: the local wall-clock hours of SlotHours, so
// a daylight saving change keeps the slots at the same local times. An
// hour the change skips on that date has no slot, also when the change
// skips only half an hour of it (Australia/Lord_Howe goes from 02:00 to
// 02:30): time.Date moves the skipped time later, so a slot is one whose
// time reads its hour and minute 0 on the clock. An hour the change
// repeats has one slot, at the time time.Date gives it.
func (s Schedule) daySlots(day time.Time) []slot {
	var out []slot
	for _, hour := range s.SlotHours() {
		at := time.Date(day.Year(), day.Month(), day.Day(), hour, 0, 0, 0, s.Loc)
		if at.Hour() != hour%24 || at.Minute() != 0 || at.Second() != 0 {
			continue
		}
		if len(out) > 0 && !at.After(out[len(out)-1].at) {
			continue
		}
		out = append(out, slot{at: at, close: at.Add(SlotTolerance), sendBy: at.Add(SlotTolerance - SendMargin)})
	}
	return out
}

// Slots returns the ignition slots of the hours that start on the local
// date of day, in UTC.
func (s Schedule) Slots(day time.Time) []time.Time {
	var out []time.Time
	for _, sl := range s.daySlots(day.In(s.Loc)) {
		out = append(out, sl.at.UTC())
	}
	return out
}

// slotsAround returns the slots from the day before from to the third day
// after until, in order, each once: a slot at end_hour equal to
// start_hour ends one day's hours and starts the next.
func (s Schedule) slotsAround(from, until time.Time) []slot {
	local := from.In(s.Loc)
	days := 3
	if until.After(from) {
		days += int(until.Sub(from) / (24 * time.Hour))
	}
	var out []slot
	var prev time.Time
	for offset := -1; offset <= days; offset++ {
		day := time.Date(local.Year(), local.Month(), local.Day()+offset, 12, 0, 0, 0, s.Loc)
		for _, sl := range s.daySlots(day) {
			if !sl.at.After(prev) {
				continue
			}
			prev = sl.at
			out = append(out, sl)
		}
	}
	return out
}

// nextSlot returns the first slot after t, or the zero time when none is
// found (never for a valid setting).
func (s Schedule) nextSlot(t time.Time) time.Time {
	for _, sl := range s.slotsAround(t, t) {
		if sl.at.After(t) {
			return sl.at.UTC()
		}
	}
	return time.Time{}
}

// InSlot reports whether now lies within the tolerance of a slot: from the
// slot to SlotTolerance after it, both included. An automatic timetable
// ignition sends a request only then, checked right before each request
// goes out, after the model list and a refused candidate too.
func (s Schedule) InSlot(now time.Time) bool {
	local := now.In(s.Loc)
	// A slot of the hours that started yesterday can fall today.
	for offset := -1; offset <= 0; offset++ {
		day := time.Date(local.Year(), local.Month(), local.Day()+offset, 12, 0, 0, 0, s.Loc)
		for _, sl := range s.daySlots(day) {
			if !now.Before(sl.at) && !now.After(sl.close) {
				return true
			}
		}
	}
	return false
}

func (s Schedule) bounds(now time.Time) (localNow, start, end time.Time) {
	localNow = now.In(s.Loc)
	start = time.Date(localNow.Year(), localNow.Month(), localNow.Day(), s.Cfg.StartHour, 0, 0, 0, s.Loc)
	end = time.Date(localNow.Year(), localNow.Month(), localNow.Day(), s.Cfg.EndHour, 0, 0, 0, s.Loc).
		Add(time.Duration(s.Cfg.EndGraceMinutes) * time.Minute)
	if !end.After(start) {
		end = end.AddDate(0, 0, 1)
	}
	return localNow, start, end
}

// NextDailyStart returns the next start_hour after now.
func (s Schedule) NextDailyStart(now time.Time) time.Time {
	localNow := now.In(s.Loc)
	start := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), s.Cfg.StartHour, 0, 0, 0, s.Loc)
	if !localNow.Before(start) {
		start = start.AddDate(0, 0, 1)
	}
	return start.UTC()
}

func epochTime(epoch float64) time.Time {
	if epoch <= 0 {
		return time.Time{}
	}
	sec, frac := math.Modf(epoch)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC()
}

func epoch(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// maxIgnitionWait caps the post-success hold and the retry delay at a day.
// Ignition fires at most once per quota window, so a longer wait means
// nothing, and a very long one would overflow time.Duration.
const maxIgnitionWait = 24 * time.Hour

// waitDuration is seconds as a duration, capped at maxIgnitionWait; a
// negative or absurd value from the configuration cannot overflow.
func waitDuration(seconds int) time.Duration {
	if seconds <= 0 {
		return 0
	}
	if seconds > int(maxIgnitionWait/time.Second) {
		return maxIgnitionWait
	}
	return time.Duration(seconds) * time.Second
}

// HeldUntil returns the later end of the post-success hold and of the retry
// delay that is still ahead of now, or the zero time when the target is not
// held. In timetable mode the retry delay ends at the next slot after the
// failure at the latest (RetryEnd). A stored retry time further than
// maxIgnitionWait ahead counts as that far, so a wait recorded under a
// longer setting cannot park the target for longer than a day.
func (s Schedule) HeldUntil(ts *store.TargetState, now time.Time) time.Time {
	var held time.Time
	if ts.LastSuccessEpoch > 0 {
		hold := epochTime(ts.LastSuccessEpoch).Add(waitDuration(s.Cfg.PostSuccessHoldSeconds))
		if now.Before(hold) {
			held = hold
		}
	}
	if retry := s.RetryEnd(ts); retry.After(now) && retry.After(held) {
		held = retry
	}
	if cap := now.Add(maxIgnitionWait); held.After(cap) {
		held = cap
	}
	return held
}

// UsedUntil returns when a target whose used-up 5-hour window resets at
// usedUp can be ignited again, grace_seconds after the reset, or the zero
// time when that has passed or usedUp is zero.
func (s Schedule) UsedUntil(usedUp, now time.Time) time.Time {
	if usedUp.IsZero() {
		return time.Time{}
	}
	if until := usedUp.Add(time.Duration(s.Cfg.GraceSeconds) * time.Second); until.After(now) {
		return until
	}
	return time.Time{}
}

// RetryEnd returns when the retry delay or the open circuit of ts ends. In
// timetable mode it is not after the first slot after the failure
// (LastFailureEpoch): no failure holds a target past the next slot, which
// tries it again, so a pause written in reset mode (until the next daily
// start) also ends there. In reset mode it is RetryAtEpoch as recorded.
func (s Schedule) RetryEnd(ts *store.TargetState) time.Time {
	return s.capped(ts, epochTime(ts.RetryAtEpoch))
}

// CircuitEnd returns when the open circuit of ts ends, capped as RetryEnd
// is, or the zero time when it was never opened.
func (s Schedule) CircuitEnd(ts *store.TargetState) time.Time {
	return s.capped(ts, epochTime(ts.CircuitOpenUntilEpoch))
}

func (s Schedule) capped(ts *store.TargetState, end time.Time) time.Time {
	if !s.Timetable() || end.IsZero() || ts.LastFailureEpoch <= 0 {
		return end
	}
	if next := s.nextSlot(epochTime(ts.LastFailureEpoch)); !next.IsZero() && end.After(next) {
		return next
	}
	return end
}

// retryAt returns the pending retry time, if any. It leaves out the
// post-success hold, which must not pull an ignition forward.
func retryAt(ts *store.TargetState, now time.Time) time.Time {
	if retry := epochTime(ts.RetryAtEpoch); retry.After(now) {
		return retry
	}
	return time.Time{}
}

// DueAt returns when the target should be ignited next, with quota left in
// its 5-hour window (Plan takes a used-up one). reset is the current
// 5-hour reset time, or zero when unknown. In timetable mode it is the
// first slot that has not ended, has no success of the target yet and is
// not closed to it, however its window stands; a slot that passed without
// an ignition, as while Phoenix was stopped, is not made up for. Within
// the slot the request waits for the latest of the slot and reset, and
// for 5 hours after the last success when no reset after the slot is
// known or the known reset clearly predates the window that success
// started, each only when it plus grace_seconds falls by sendBy
// (SendMargin before the end of the tolerance), plus
// grace_seconds: so the window an ignition at the previous slot started,
// which resets a few seconds after this slot, is ignited after its reset.
// A later one is left out, not clamped to the end: a reset that is wrong,
// old, a placeholder or far ahead never delays the request past the slot
// plus grace_seconds, nor skips the slot. A hold (HeldUntil) that ends
// after sendBy skips the slot. The zero time means no slot was found,
// which the search (up to three days after the end of a hold) rules out
// for any valid setting.
func (s Schedule) DueAt(ts *store.TargetState, reset, now time.Time) time.Time {
	if s.Timetable() {
		due, _ := s.dueTimetable(ts, reset, s.HeldUntil(ts, now), now)
		return due
	}
	localNow, start, end := s.bounds(now)
	if localNow.Before(start) {
		return start.UTC()
	}
	if localNow.After(end) {
		return s.NextDailyStart(now)
	}
	hold := s.HeldUntil(ts, now)
	if ts.RollingReset {
		if !hold.IsZero() {
			return hold
		}
		return now
	}
	if !reset.IsZero() && reset.After(now) {
		target := reset.Add(time.Duration(s.Cfg.GraceSeconds) * time.Second)
		targetLocal := target.In(s.Loc)
		sameDay := targetLocal.Year() == localNow.Year() && targetLocal.YearDay() == localNow.YearDay()
		var due time.Time
		if sameDay && !targetLocal.Before(start) && !targetLocal.After(end) {
			due = target.UTC()
		} else {
			due = s.NextDailyStart(now)
		}
		// A retry pending from the previous window fires before the new
		// window's ignition, so the window is not lost when it rolls over
		// before the retry runs.
		if retry := retryAt(ts, now); !retry.IsZero() && retry.Before(due) {
			return retry
		}
		return due
	}
	if !hold.IsZero() {
		return hold
	}
	return now
}

// Plan is DueAt that records, in timetable mode, the time planned within
// its slot in ts when it is still to come, and closes a slot a hold or a
// recorded failure gave up. It reports whether ts changed. The engine's
// loop, which owns state.json, calls it. A time once planned within a
// slot (PlanSlotEpoch, PlanDueEpoch) is kept or moved later, never
// earlier: a reading that drops the reset the plan waited for does not
// pull the request before that reset plus grace_seconds. In reset mode
// Plan is DueAt and changes nothing.
//
// usedUp is the reset of a used-up 5-hour window, zero while quota is
// left: in timetable mode it holds the target until UsedUntil as a retry
// does (HeldUntil), so a slot whose sendBy it passes is skipped. A slot
// skipped so whose tolerance the reset falls in is closed from
// SlotTolerance before the reset: the reading after the reset shows the
// quota back before grace_seconds are over. A quota that comes back
// earlier leaves the slot open.
func (s Schedule) Plan(ts *store.TargetState, reset, usedUp, now time.Time) (time.Time, bool) {
	if !s.Timetable() {
		return s.DueAt(ts, reset, now), false
	}
	hold := s.HeldUntil(ts, now)
	closed := s.closeHeldSlot(ts, hold, hold, now)
	if s.closeFailedSlot(ts, now) {
		closed = true
	}
	if used := s.UsedUntil(usedUp, now); used.After(hold) {
		hold = used
		if usedUp.Sub(now) <= SlotTolerance && s.closeHeldSlot(ts, used, usedUp, now) {
			closed = true
		}
	}
	due, at := s.dueTimetable(ts, reset, hold, now)
	if due.IsZero() || !due.After(now) {
		return due, closed
	}
	slotEpoch, dueEpoch := float64(at.Unix()), epoch(due)
	if ts.PlanSlotEpoch == slotEpoch && math.Abs(ts.PlanDueEpoch-dueEpoch) < 1e-3 {
		return due, closed
	}
	ts.PlanSlotEpoch, ts.PlanDueEpoch = slotEpoch, dueEpoch
	return due, true
}

// closeRetrySlot is closeHeldSlot for HeldUntil.
func (s Schedule) closeRetrySlot(ts *store.TargetState, now time.Time) bool {
	hold := s.HeldUntil(ts, now)
	return s.closeHeldSlot(ts, hold, hold, now)
}

// closeHeldSlot records in ClosedSlotEpoch the slot a hold (HeldUntil or
// UsedUntil, zero for none) skips, as it ends after sendBy, although it
// can be gone within the slot's tolerance, from gone on: the end of a
// retry, or the reset of a used-up window, whose next reading shows quota
// again. Once the hold is gone, nothing else would tell that the slot was
// given up, and a wake at, say, 12:09:31 after a retry planned for
// 12:09:30 would send within the 12:00 slot after all. It reports whether
// ts changed.
func (s Schedule) closeHeldSlot(ts *store.TargetState, hold, gone, now time.Time) bool {
	if hold.IsZero() {
		return false
	}
	last := epochTime(ts.LastSuccessEpoch)
	for _, sl := range s.slotsAround(now, hold) {
		if sl.close.Before(now) || !last.Before(sl.at) || !hold.After(sl.sendBy) || gone.After(sl.close) {
			continue
		}
		if value := float64(sl.at.Unix()); ts.ClosedSlotEpoch != value {
			ts.ClosedSlotEpoch = value
			return true
		}
		return false
	}
	return false
}

// closeFailedSlot closes to the target the slot that a retry gave up when
// the failure was recorded without a ClosedSlotEpoch, as in a state.json
// written in reset mode: a failure within the slot's tolerance whose
// retry (RetryEnd) ends after the slot's sendBy skipped the slot, and
// once that retry is over, as after a restart at 12:09:31 for a failure
// at 12:04:30 retried at 12:09:30, nothing else tells. Only the slot in
// whose tolerance now falls is closed, when the target has no success
// since it began. It reports whether ts changed.
func (s Schedule) closeFailedSlot(ts *store.TargetState, now time.Time) bool {
	if ts.LastFailureEpoch <= 0 || ts.RetryAtEpoch <= 0 {
		return false
	}
	failed, retry := epochTime(ts.LastFailureEpoch), s.RetryEnd(ts)
	last := epochTime(ts.LastSuccessEpoch)
	for _, sl := range s.slotsAround(now, now) {
		if now.Before(sl.at) || now.After(sl.close) || failed.Before(sl.at) || failed.After(sl.close) {
			continue
		}
		if !last.Before(sl.at) || !retry.After(sl.sendBy) {
			return false
		}
		if value := float64(sl.at.Unix()); ts.ClosedSlotEpoch != value {
			ts.ClosedSlotEpoch = value
			return true
		}
		return false
	}
	return false
}

// dueTimetable is DueAt in timetable mode, with the slot it falls in, for
// a target held until hold, zero for none.
func (s Schedule) dueTimetable(ts *store.TargetState, reset, hold, now time.Time) (time.Time, time.Time) {
	last := epochTime(ts.LastSuccessEpoch)
	grace := time.Duration(s.Cfg.GraceSeconds) * time.Second
	var lastEnd time.Time
	if !last.IsZero() {
		lastEnd = last.Add(windowLength)
	}
	// The hours that started yesterday can still run at now; three days
	// after the end of the hold always hold a slot that fits, as every day
	// has one at start_hour but for a daylight saving change that skips it.
	for _, sl := range s.slotsAround(now, hold) {
		if sl.close.Before(now) || !last.Before(sl.at) || ts.ClosedSlotEpoch == float64(sl.at.Unix()) {
			continue
		}
		due := sl.at
		if !reset.Before(due) && !reset.Add(grace).After(sl.sendBy) {
			due = reset
		}
		// The last success is recorded when its confirmation finished,
		// a little after the request that started the window, so its
		// 5 hours end a little after the window's reset. A known reset
		// near it is the window's end and wins, or every slot would
		// drift later by the confirmation time; a reset well before it
		// is a reading from before that success and does not.
		if lastEnd.After(due) && !lastEnd.Add(grace).After(sl.sendBy) &&
			(reset.Before(sl.at) || lastEnd.Sub(reset) > successResetSlack) {
			due = lastEnd
		}
		due = due.Add(grace)
		if due.After(sl.sendBy) {
			// A grace_seconds longer than the tolerance allows still
			// sends within the slot, at sendBy.
			due = sl.sendBy
		}
		if ts.PlanSlotEpoch == float64(sl.at.Unix()) {
			if plan := epochTime(ts.PlanDueEpoch); plan.After(due) && !plan.After(sl.sendBy) {
				due = plan
			}
		}
		if hold.After(due) {
			if hold.After(sl.sendBy) {
				continue
			}
			due = hold
		}
		if due.Before(now) {
			due = now
		}
		return due.UTC(), sl.at
	}
	return time.Time{}, time.Time{}
}

// Observe records one 5-hour reset observation and returns whether the
// window is a rolling placeholder. A fixed future reset clears the failure
// state, because it shows that the window is running.
func Observe(ts *store.TargetState, reset, now time.Time, passive bool) bool {
	return Schedule{}.observe(ts, reset, now, passive)
}

// Observe is Observe under this schedule. In timetable mode a reading
// changes no failure state: a retry or an open circuit ends when its time
// is up (at the next slot at the latest) or with a success, whatever the
// readings show, so a window that is running anyway does not end a pause
// early. The rolling placeholder is still judged, for the display and the
// confirmation of an ignition.
func (s Schedule) Observe(ts *store.TargetState, reset, now time.Time, passive bool) bool {
	return s.observe(ts, reset, now, passive)
}

func (s Schedule) observe(ts *store.TargetState, reset, now time.Time, passive bool) bool {
	rolling := false
	var resetEpoch *float64
	if !reset.IsZero() {
		value := epoch(reset)
		resetEpoch = &value
		prev := ts.ResetObservation
		offset := reset.Sub(now)
		// Passive observations come from a real request, which always starts
		// the window, so they are never rolling.
		if !passive && prev != nil && prev.ResetEpoch != nil && absDuration(offset-rollingWindow) <= rollingOffsetTolerance {
			elapsed := time.Duration((epoch(now) - prev.SeenEpoch) * float64(time.Second))
			shift := time.Duration((value - *prev.ResetEpoch) * float64(time.Second))
			if elapsed >= rollingMinObservation {
				tolerance := time.Duration(float64(elapsed) * 0.02)
				if tolerance < rollingDriftTolerance {
					tolerance = rollingDriftTolerance
				}
				if tolerance > rollingMaxDriftTolerance {
					tolerance = rollingMaxDriftTolerance
				}
				rolling = absDuration(shift-elapsed) <= tolerance
			}
		}
	}
	ts.RollingReset = rolling
	if !s.Timetable() && !rolling && !reset.IsZero() && reset.After(now) {
		// A retry pending when the window rolls over survives into the
		// new window, so a failure just before the reset is retried once
		// instead of being dropped with the old cycle. A circuit pause
		// is a deliberate backoff and still clears.
		retry := float64(0)
		if retryAt := epochTime(ts.RetryAtEpoch); retryAt.After(now) && !epochTime(ts.CircuitOpenUntilEpoch).After(now) {
			retry = ts.RetryAtEpoch
		}
		ClearFailures(ts)
		ts.RetryAtEpoch = retry
	}
	ts.ResetObservation = &store.Observation{SeenEpoch: epoch(now), ResetEpoch: resetEpoch}
	return rolling
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// ClearFailures resets the failure counter and closes the circuit.
func ClearFailures(ts *store.TargetState) {
	ts.ConsecutiveFailures = 0
	ts.RetryAtEpoch = 0
	ts.CircuitOpenUntilEpoch = 0
	ts.CircuitReason = ""
	ts.CircuitNotifiedUntilEpoch = 0
}

// RecordSuccess stores a confirmed ignition whose request was sent at sent,
// when the window it started began, so the post-success hold does not drift
// later by the stream and confirmation time of every ignition.
func RecordSuccess(ts *store.TargetState, model string, sent time.Time) {
	ts.LastSuccessEpoch = epoch(sent)
	ts.LastModel = model
	ts.LastError = ""
	ClearFailures(ts)
}

// FailureOutcome describes what RecordFailure decided.
type FailureOutcome struct {
	CircuitOpened bool
	// NotifyCircuit is true the first time the circuit opens for a given
	// pause, so that only one notification is sent.
	NotifyCircuit bool
	Until         time.Time
	RetryIn       time.Duration
	// Cooldown is true when the retry waits for a CPA cooldown and the
	// failure was not counted.
	Cooldown bool
	// NextSlot is true in timetable mode when the retry runs at the next
	// slot, cut to it or past this slot's sendBy, not within this slot.
	NextSlot bool
}

// maxCooldownWait bounds the CPA cooldown that defers a retry. A longer
// cooldown means the quota is still exhausted, which the normal retry and
// failure protection handle.
const maxCooldownWait = 10 * time.Minute

var resetSecondsPattern = regexp.MustCompile(`"reset_seconds"\s*:\s*(\d+)`)

// CooldownWait returns how long CPA keeps the credential in its local
// cooldown, from the reset_seconds of a model_cooldown error. CPA cools a
// credential down after a 429 until the provider's reset plus a margin, so
// an ignition at reset plus grace can arrive a few seconds too early.
func CooldownWait(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}
	text := err.Error()
	if !strings.Contains(text, "model_cooldown") && !strings.Contains(text, "are cooling down") {
		return 0, false
	}
	match := resetSecondsPattern.FindStringSubmatch(text)
	if match == nil {
		return 0, false
	}
	seconds, convErr := strconv.Atoi(match[1])
	if convErr != nil || seconds <= 0 {
		return 0, false
	}
	wait := time.Duration(seconds) * time.Second
	return wait, wait <= maxCooldownWait
}

// maxTransientCircuitPause caps how long the circuit stays open after
// consecutive transient failures. A transient failure (overload, cooldown,
// an auth that comes back) may clear soon, so pausing until the next daily
// start would skip whole quota windows for nothing. Hard errors still
// pause until the next daily start.
const maxTransientCircuitPause = time.Hour

// IsOverload reports whether err is an upstream overload: the provider
// answered with server_is_overloaded, or CPA has the credential in local
// cooldown because the upstream is overloaded (auth_unavailable with
// server_is_overloaded as the last upstream error). An overload is not a
// credential problem, so it is waited out instead of counted as a failure.
func IsOverload(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "server_is_overloaded") ||
		strings.Contains(text, "overloaded_error")
}

// RecordFailure updates the failure state. Hard errors pause the target
// until the next daily start; the last allowed transient error pauses it
// until the next daily start or one hour from now, whichever comes first.
//
// A short CPA cooldown is waited out instead: the retry runs when the
// cooldown ends plus the grace period, and the failure is not counted. Only
// the first of consecutive cooldowns gets this, so a cooldown that keeps
// renewing still reaches the failure protection.
//
// An upstream overload is waited out the same way, but without the
// first-only limit: the provider is busy, not the credential broken, so
// every overload retries after the normal retry interval instead of
// counting toward the circuit breaker. This keeps a long overload from
// spamming pause notifications and lets the ignition succeed as soon as
// the provider comes back, instead of sitting out an hour-long pause.
//
// In timetable mode hard errors and the last allowed transient error open
// the circuit until the next slot, and no retry runs past it: a retry
// that would end after the slot's sendBy closes the slot to the target
// and runs at the next slot. The failures in a row are counted until a
// success, so after max_transient_failures every failure opens the
// circuit until the next slot, and only the first circuit of a run is
// notified (NotifyCircuit, CircuitNotifiedUntilEpoch until a success).
// A CPA cooldown and an upstream overload are waited out as in reset
// mode, cut to the next slot the same way.
func (s Schedule) RecordFailure(ts *store.TargetState, now time.Time, err error) FailureOutcome {
	if s.Timetable() {
		return s.recordFailureTimetable(ts, now, err)
	}
	if wait, ok := CooldownWait(err); ok && !s.recentCooldown(ts, now) {
		delay := min(wait+waitDuration(s.Cfg.GraceSeconds), maxIgnitionWait)
		ts.LastError = truncate(errorText(err), 500)
		ts.LastFailureEpoch = epoch(now)
		ts.RetryAtEpoch = epoch(now.Add(delay))
		return FailureOutcome{RetryIn: delay, Cooldown: true}
	}
	if IsOverload(err) {
		delay := waitDuration(s.Cfg.FailureRetrySeconds)
		ts.LastError = truncate(errorText(err), 500)
		ts.LastFailureEpoch = epoch(now)
		ts.RetryAtEpoch = epoch(now.Add(delay))
		return FailureOutcome{RetryIn: delay}
	}
	ts.ConsecutiveFailures++
	ts.LastError = truncate(errorText(err), 500)
	ts.LastFailureEpoch = epoch(now)
	if kind := Classify(err); kind == Hard || ts.ConsecutiveFailures >= s.Cfg.MaxTransientFailures {
		until := s.NextDailyStart(now)
		if kind != Hard {
			if cap := now.Add(maxTransientCircuitPause); until.After(cap) {
				until = cap
			}
		}
		untilEpoch := float64(until.Unix())
		ts.CircuitOpenUntilEpoch = untilEpoch
		ts.RetryAtEpoch = untilEpoch
		ts.CircuitReason = truncate(errorText(err), 500)
		notify := ts.CircuitNotifiedUntilEpoch != untilEpoch
		ts.CircuitNotifiedUntilEpoch = untilEpoch
		return FailureOutcome{CircuitOpened: true, NotifyCircuit: notify, Until: until}
	}
	delay := waitDuration(s.Cfg.FailureRetrySeconds)
	for i := 1; i < ts.ConsecutiveFailures && delay < maxIgnitionWait; i++ {
		delay *= time.Duration(min(max(1, s.Cfg.FailureBackoffMultiplier), 100))
	}
	delay = min(delay, maxIgnitionWait)
	ts.RetryAtEpoch = epoch(now.Add(delay))
	return FailureOutcome{RetryIn: delay}
}

// retryRunsNextSlot reports whether a retry at retry, recorded at now,
// runs at the next slot rather than within the slot now falls in: it was
// cut to the next slot, or it ends after this slot's sendBy, or now is
// already past this slot's tolerance.
func (s Schedule) retryRunsNextSlot(now, retry time.Time, capped bool) bool {
	if capped {
		return true
	}
	for _, sl := range s.slotsAround(now, now) {
		if !now.Before(sl.at) && !now.After(sl.close) {
			return retry.After(sl.sendBy)
		}
	}
	return true
}

// recordFailureTimetable is RecordFailure in timetable mode.
func (s Schedule) recordFailureTimetable(ts *store.TargetState, now time.Time, err error) FailureOutcome {
	next := s.nextSlot(now)
	if next.IsZero() {
		next = s.NextDailyStart(now)
	}
	// capRetry is now plus delay, not after the next slot.
	capped := false
	capRetry := func(delay time.Duration) (time.Duration, float64) {
		if at := now.Add(delay); at.After(next) {
			delay, capped = next.Sub(now), true
		}
		return delay, epoch(now.Add(delay))
	}
	if wait, ok := CooldownWait(err); ok && !s.recentCooldown(ts, now) {
		delay := wait + time.Duration(s.Cfg.GraceSeconds)*time.Second
		ts.LastError = truncate(errorText(err), 500)
		ts.LastFailureEpoch = epoch(now)
		delay, ts.RetryAtEpoch = capRetry(delay)
		s.closeRetrySlot(ts, now)
		return FailureOutcome{RetryIn: delay, Cooldown: true, NextSlot: s.retryRunsNextSlot(now, epochTime(ts.RetryAtEpoch), capped)}
	}
	if IsOverload(err) {
		delay := time.Duration(s.Cfg.FailureRetrySeconds) * time.Second
		ts.LastError = truncate(errorText(err), 500)
		ts.LastFailureEpoch = epoch(now)
		delay, ts.RetryAtEpoch = capRetry(delay)
		s.closeRetrySlot(ts, now)
		return FailureOutcome{RetryIn: delay, NextSlot: s.retryRunsNextSlot(now, epochTime(ts.RetryAtEpoch), capped)}
	}
	ts.ConsecutiveFailures++
	ts.LastError = truncate(errorText(err), 500)
	ts.LastFailureEpoch = epoch(now)
	if Classify(err) == Hard || ts.ConsecutiveFailures >= s.Cfg.MaxTransientFailures {
		untilEpoch := epoch(next)
		ts.CircuitOpenUntilEpoch = untilEpoch
		ts.RetryAtEpoch = untilEpoch
		ts.CircuitReason = truncate(errorText(err), 500)
		notify := ts.CircuitNotifiedUntilEpoch == 0
		if notify {
			ts.CircuitNotifiedUntilEpoch = untilEpoch
		}
		return FailureOutcome{CircuitOpened: true, NotifyCircuit: notify, Until: next}
	}
	delay := time.Duration(s.Cfg.FailureRetrySeconds) * time.Second
	for i := 1; i < ts.ConsecutiveFailures && delay < 24*time.Hour; i++ {
		delay *= time.Duration(s.Cfg.FailureBackoffMultiplier)
	}
	delay, ts.RetryAtEpoch = capRetry(delay)
	s.closeRetrySlot(ts, now)
	return FailureOutcome{RetryIn: delay, NextSlot: s.retryRunsNextSlot(now, epochTime(ts.RetryAtEpoch), capped)}
}

// RecordCredentialFailure records a failure caused by the credential: the
// provider rejected it or disabled the account. Retrying cannot help, so no
// retry time is set; the engine skips the target until the credential
// changes or a manual ignition succeeds. summary is the error in one
// sentence, shown as the pause reason.
func RecordCredentialFailure(ts *store.TargetState, now time.Time, err error, summary string) {
	ts.ConsecutiveFailures++
	ts.LastError = truncate(errorText(err), 500)
	ts.LastFailureEpoch = epoch(now)
	ts.RetryAtEpoch = 0
	ts.CircuitOpenUntilEpoch = 0
	ts.CircuitReason = truncate(summary, 500)
}

// recentCooldown reports whether the previous failure, shortly before now,
// was already a CPA cooldown.
func (s Schedule) recentCooldown(ts *store.TargetState, now time.Time) bool {
	if ts.LastFailureEpoch == 0 || now.Sub(epochTime(ts.LastFailureEpoch)) > 2*maxCooldownWait {
		return false
	}
	_, ok := CooldownWait(errors.New(ts.LastError))
	return ok
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func truncate(text string, n int) string {
	runes := []rune(text)
	if len(runes) <= n {
		return text
	}
	return string(runes[:n])
}

// Kind classifies an ignition error.
type Kind int

const (
	// Transient errors are retried with backoff.
	Transient Kind = iota
	// Hard errors pause the target until the next daily start.
	Hard
	// Unsupported means CPA rejected the model for the pinned credential
	// before contacting the provider; the caller tries the next model.
	Unsupported
)

// ErrNotConfirmed means the request returned but no fixed 5-hour reset was
// observed afterwards.
var ErrNotConfirmed = errors.New("点火请求已返回，但未确认到新的固定 5h reset")

// ErrNoModel means CPA rejected every candidate model for the credential.
var ErrNoModel = errors.New("候选点火模型都不能用于该凭证")

// ErrModelList wraps the error of a model list that could not be read when
// no model was left to try: a problem between Phoenix and CPA, which says
// nothing of the account's credential or limits.
var ErrModelList = errors.New("读取模型列表失败")

var hardStatuses = map[int]bool{400: true, 401: true, 403: true, 404: true, 409: true, 422: true, 429: true}

// Classify sorts an ignition error into Transient, Hard or Unsupported.
func Classify(err error) Kind {
	if err == nil {
		return Transient
	}
	if errors.Is(err, ErrNotConfirmed) || errors.Is(err, ErrNoModel) {
		return Hard
	}
	if errors.Is(err, ErrModelList) {
		return Transient
	}
	text := strings.ToLower(err.Error())
	// CPA's scheduler answers "auth_not_found" when the pinned credential
	// does not serve the model, and the handler answers "unknown provider for
	// model" when no credential does. Neither reaches the provider.
	if strings.Contains(text, "auth_not_found") || strings.Contains(text, "unknown provider for model") {
		return Unsupported
	}
	// A local cooldown in CPA is not a provider response; retry later.
	if strings.Contains(text, "are cooling down") || strings.Contains(text, "auth_unavailable") {
		return Transient
	}
	// A status decides alone: a server error is temporary whatever its body
	// says. The wording counts only for an error without a status. The CPA
	// markers above are no provider response, so they are read first.
	if status := host.StatusOf(err); status != 0 {
		if hardStatuses[status] {
			return Hard
		}
		return Transient
	}
	for _, marker := range []string{
		"http 400", "http 401", "http 403", "http 404", "http 409", "http 422", "http 429",
		"status 400", "status 401", "status 403", "status 404", "status 409", "status 422", "status 429",
		"not_found", "not found", "unsupported", "invalid model", "credential is unavailable",
	} {
		if strings.Contains(text, marker) {
			return Hard
		}
	}
	return Transient
}

// ModelRejected reports whether the provider refused the model itself, with
// HTTP 400 or 404, or with a 403 that says it is disabled in the account
// (failure.ModelDisabled). CPA lists a model for every credential of a
// provider, so a listed model can still be refused by one account.
// Authentication errors and rate limits concern the account and are not
// model rejections.
func ModelRejected(err error) bool {
	if Classify(err) != Hard || errors.Is(err, ErrNotConfirmed) || errors.Is(err, ErrNoModel) {
		return false
	}
	// A disabled account refuses every model, sometimes with HTTP 400.
	if failure.Diagnose(err).Reason == failure.ReasonSuspended {
		return false
	}
	if failure.ModelDisabled(err) {
		return true
	}
	if status := host.StatusOf(err); status != 0 {
		return status == 400 || status == 404
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{"http 400", "http 404", "status 400", "status 404", "not_found", "not found", "invalid model"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}
