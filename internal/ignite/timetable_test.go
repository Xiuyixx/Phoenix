package ignite

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

func timetable() Schedule {
	cfg := config.Default().Ignition
	cfg.Mode = config.IgnitionModeTimetable
	return Schedule{Cfg: cfg, Loc: shanghai}
}

func timetableHours(start, end int) Schedule {
	s := timetable()
	s.Cfg.StartHour, s.Cfg.EndHour = start, end
	return s
}

func TestSlotHours(t *testing.T) {
	cases := []struct {
		start, end int
		want       []int
	}{
		{7, 22, []int{7, 12, 17, 22}},
		{7, 21, []int{7, 12, 17}},
		{0, 23, []int{0, 5, 10, 15, 20}},
		// An end not after the start is on the next day.
		{22, 7, []int{22, 27}},
		{7, 7, []int{7, 12, 17, 22, 27}},
		{23, 22, []int{23, 28, 33, 38, 43}},
	}
	for _, c := range cases {
		if got := timetableHours(c.start, c.end).SlotHours(); !slices.Equal(got, c.want) {
			t.Errorf("%d-%d: slot hours %v, want %v", c.start, c.end, got, c.want)
		}
	}
	slots := timetable().Slots(local(10, 0))
	want := []time.Time{local(7, 0), local(12, 0), local(17, 0), local(22, 0)}
	if len(slots) != len(want) {
		t.Fatalf("slots %v", slots)
	}
	for i := range want {
		if !slots[i].Equal(want[i]) {
			t.Fatalf("slot %d %v, want %v", i, slots[i].In(shanghai), want[i])
		}
	}
	// Across midnight the last slot falls on the next day.
	slots = timetableHours(22, 7).Slots(local(10, 0))
	if len(slots) != 2 || !slots[0].Equal(local(22, 0)) || !slots[1].Equal(local(3, 0).AddDate(0, 0, 1)) {
		t.Fatalf("overnight slots %v", slots)
	}
}

func TestTimetableDueAtSlotPlusGraceWhateverTheWindow(t *testing.T) {
	s := timetable()
	// Before the slot the due time is the slot plus grace, even when the
	// window is running until long after it.
	if due := s.DueAt(&store.TargetState{}, local(15, 0), local(11, 0)); !due.Equal(local(12, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
	// At the slot, a running window does not hold the ignition back.
	now := local(12, 0).Add(3 * time.Second)
	if due := s.DueAt(&store.TargetState{}, local(15, 0), now); !due.Equal(now) {
		t.Fatalf("due %v, want now", due.In(shanghai))
	}
	// An unknown or passed reset ignites at the slot too.
	if due := s.DueAt(&store.TargetState{}, time.Time{}, local(11, 0)); !due.Equal(local(12, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestTimetableWaitsForResetWithinNineMinutes(t *testing.T) {
	s := timetable()
	// The window resets 5 minutes after the slot: wait for it plus grace.
	if due := s.DueAt(&store.TargetState{}, local(12, 5), local(11, 0)); !due.Equal(local(12, 5).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
	// 5 hours after the last success is waited for the same way, with no
	// reset reading.
	ts := &store.TargetState{LastSuccessEpoch: epoch(local(7, 4))}
	if due := s.DueAt(ts, time.Time{}, local(11, 0)); !due.Equal(local(12, 4).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
	// A reset whose grace would end after sendBy (slot + 9 minutes) is
	// not waited for.
	if due := s.DueAt(&store.TargetState{}, local(12, 9), local(11, 0)); !due.Equal(local(12, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestTimetableMissedSlotIsNotMadeUp(t *testing.T) {
	s := timetable()
	// 11 minutes after the 12:00 slot the next due time is 17:00.
	if due := s.DueAt(&store.TargetState{}, time.Time{}, local(12, 11)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
	// After the last slot of the day it is the next day's first slot.
	if due := s.DueAt(&store.TargetState{}, time.Time{}, local(22, 11)); !due.Equal(local(7, 0).AddDate(0, 0, 1).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestTimetableSuccessEndsTheSlot(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	RecordSuccess(ts, "model", local(12, 0).Add(10*time.Second))
	if due := s.DueAt(ts, local(17, 0), local(12, 5)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot", due.In(shanghai))
	}
	// A manual success inside the slot ends it too; with no reset
	// reading, the next slot waits for 5 hours after it.
	ts = &store.TargetState{}
	RecordSuccess(ts, "model", local(12, 3))
	if due := s.DueAt(ts, time.Time{}, local(12, 4)); !due.Equal(local(17, 3).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot after that window", due.In(shanghai))
	}
}

func TestTimetablePlanIsNotPulledEarlier(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	// Planned for the reset at 12:05 plus grace.
	due, changed := s.Plan(ts, local(12, 5), time.Time{}, local(11, 0))
	if !changed || !due.Equal(local(12, 5).Add(3*time.Second)) {
		t.Fatalf("due %v changed %v", due.In(shanghai), changed)
	}
	// A later reading without that reset keeps the planned time.
	if due := s.DueAt(ts, time.Time{}, local(11, 30)); !due.Equal(local(12, 5).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the planned time", due.In(shanghai))
	}
	// A later reset within sendBy moves it later.
	if due, _ := s.Plan(ts, local(12, 7), time.Time{}, local(11, 30)); !due.Equal(local(12, 7).Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestTimetableHardFailurePausesToNextSlotAndNotifiesOnce(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	err := &host.Error{Code: "host_call_failed", Message: "upstream rejected", Status: 429}
	outcome := s.RecordFailure(ts, local(12, 0).Add(3*time.Second), err)
	if !outcome.CircuitOpened || !outcome.NotifyCircuit || !outcome.Until.Equal(local(17, 0)) {
		t.Fatalf("outcome %+v", outcome)
	}
	if due := s.DueAt(ts, time.Time{}, local(12, 30)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot", due.In(shanghai))
	}
	// The next slot fails the same way: paused again, not notified again.
	outcome = s.RecordFailure(ts, local(17, 0).Add(3*time.Second), err)
	if !outcome.CircuitOpened || outcome.NotifyCircuit || !outcome.Until.Equal(local(22, 0)) {
		t.Fatalf("outcome %+v", outcome)
	}
	// A success re-arms the notification.
	RecordSuccess(ts, "model", local(22, 0).Add(3*time.Second))
	outcome = s.RecordFailure(ts, local(7, 0).AddDate(0, 0, 1), err)
	if !outcome.NotifyCircuit {
		t.Fatalf("outcome %+v, want a notification after the success", outcome)
	}
}

func TestTimetableTransientRetryWithinSlotThenNextSlot(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	err := errors.New("connection reset")
	// First failure at the slot retries 5 minutes later, inside the slot.
	if o := s.RecordFailure(ts, local(12, 0).Add(3*time.Second), err); o.CircuitOpened || o.NextSlot || o.RetryIn != 5*time.Minute {
		t.Fatalf("outcome %+v", o)
	}
	if due := s.DueAt(ts, time.Time{}, local(12, 1)); !due.Equal(local(12, 5).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the retry", due.In(shanghai))
	}
	// The retry fails; the backoff would end after sendBy, so this slot
	// is closed and the next attempt is the next slot.
	o := s.RecordFailure(ts, local(12, 5).Add(3*time.Second), err)
	if o.CircuitOpened || !o.NextSlot {
		t.Fatalf("outcome %+v, want a retry at the next slot", o)
	}
	if due := s.DueAt(ts, time.Time{}, local(12, 9).Add(30*time.Second)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot even after the retry time", due.In(shanghai))
	}
	// The third failure in a row opens the circuit to the next slot.
	o = s.RecordFailure(ts, local(17, 0).Add(3*time.Second), err)
	if !o.CircuitOpened || !o.Until.Equal(local(22, 0)) {
		t.Fatalf("outcome %+v", o)
	}
}

func TestTimetableRetryPastSendByClosesTheSlot(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	// A failure at 12:04:30 retries at 12:09:30, after sendBy: the slot
	// is given up, and a wake after the retry still waits for 17:00.
	s.RecordFailure(ts, local(12, 4).Add(30*time.Second), errors.New("connection reset"))
	if ts.ClosedSlotEpoch != float64(local(12, 0).Unix()) {
		t.Fatalf("closed slot %v", ts.ClosedSlotEpoch)
	}
	if due := s.DueAt(ts, time.Time{}, local(12, 9).Add(31*time.Second)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot", due.In(shanghai))
	}
	// The same state without the closed slot, as written before it
	// existed, is closed by Plan.
	ts.ClosedSlotEpoch = 0
	due, changed := s.Plan(ts, time.Time{}, time.Time{}, local(12, 9).Add(31*time.Second))
	if !changed || !due.Equal(local(17, 0).Add(3*time.Second)) {
		t.Fatalf("due %v changed %v", due.In(shanghai), changed)
	}
}

func TestTimetableCooldownAndOverloadWaitWithinSlot(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	o := s.RecordFailure(ts, local(12, 0).Add(3*time.Second), cooldownError())
	if o.CircuitOpened || !o.Cooldown || o.RetryIn != 20*time.Second || ts.ConsecutiveFailures != 0 {
		t.Fatalf("outcome %+v, failures %d", o, ts.ConsecutiveFailures)
	}
	ts = &store.TargetState{}
	o = s.RecordFailure(ts, local(12, 6), overloadError())
	if o.CircuitOpened || !o.NextSlot || ts.ConsecutiveFailures != 0 {
		t.Fatalf("outcome %+v, failures %d, want the next slot uncounted", o, ts.ConsecutiveFailures)
	}
	if due := s.DueAt(ts, time.Time{}, local(12, 9).Add(30*time.Second)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot", due.In(shanghai))
	}
}

func TestTimetableReadingDoesNotClearFailureState(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	err := &host.Error{Code: "host_call_failed", Message: "upstream rejected", Status: 429}
	s.RecordFailure(ts, local(12, 0).Add(3*time.Second), err)
	// A fixed future reset, as a running window reports, keeps the pause.
	if s.Observe(ts, local(15, 0), local(12, 30), false) {
		t.Fatal("a fixed reset is not rolling")
	}
	if ts.CircuitOpenUntilEpoch == 0 || ts.ConsecutiveFailures != 1 {
		t.Fatalf("failure state cleared by a reading: %+v", ts)
	}
	if due := s.DueAt(ts, local(15, 0), local(12, 30)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot", due.In(shanghai))
	}
}

func TestTimetableCapsPauseWrittenInResetMode(t *testing.T) {
	// A circuit pause until the next daily start, recorded in reset
	// mode, ends at the next slot after the failure in timetable mode.
	ts := &store.TargetState{
		LastFailureEpoch:      epoch(local(12, 0)),
		RetryAtEpoch:          epoch(local(7, 0).AddDate(0, 0, 1)),
		CircuitOpenUntilEpoch: epoch(local(7, 0).AddDate(0, 0, 1)),
	}
	s := timetable()
	if end := s.CircuitEnd(ts); !end.Equal(local(17, 0)) {
		t.Fatalf("circuit end %v", end.In(shanghai))
	}
	if due := s.DueAt(ts, time.Time{}, local(12, 30)); !due.Equal(local(17, 0).Add(3 * time.Second)) {
		t.Fatalf("due %v, want the next slot", due.In(shanghai))
	}
	// In reset mode the recorded pause stands.
	if end := schedule().CircuitEnd(ts); !end.Equal(local(7, 0).AddDate(0, 0, 1)) {
		t.Fatalf("circuit end %v", end.In(shanghai))
	}
}

func TestTimetableInSlot(t *testing.T) {
	s := timetable()
	for _, c := range []struct {
		now  time.Time
		want bool
	}{
		{local(11, 59), false},
		{local(12, 0), true},
		{local(12, 10), true},
		{local(12, 10).Add(time.Second), false},
		{local(22, 5), true},
		{local(3, 0), false},
	} {
		if got := s.InSlot(c.now); got != c.want {
			t.Errorf("InSlot(%v) = %v, want %v", c.now.In(shanghai), got, c.want)
		}
	}
	// A slot of yesterday's hours that falls today counts.
	overnight := timetableHours(22, 7)
	if !overnight.InSlot(local(3, 5)) || overnight.InSlot(local(3, 11)) {
		t.Fatal("the 03:00 slot of the hours that started yesterday must count")
	}
}

func TestTimetableDSTSkippedHourHasNoSlot(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	s := timetableHours(2, 22)
	s.Loc = ny
	// 2026-03-08 springs forward: 02:00 does not exist in New York.
	day := time.Date(2026, 3, 8, 12, 0, 0, 0, ny)
	slots := s.Slots(day)
	for _, slot := range slots {
		if slot.In(ny).Hour() == 2 || slot.In(ny).Hour() == 3 {
			t.Fatalf("the skipped 02:00 must have no slot, got %v", slots)
		}
	}
	if len(slots) != 4 { // 07:00, 12:00, 17:00, 22:00
		t.Fatalf("slots %v", slots)
	}
}

// at is local with seconds.
func at(hour, minute, second int) time.Time {
	return local(hour, minute).Add(time.Duration(second) * time.Second)
}

// A used-up 5-hour window skips the slots before its reset: their requests
// would be rejected. The first slot whose sendBy the reset plus
// grace_seconds does not pass is planned, after the reset when it falls
// within that slot.
func TestTimetableUsedUpWindowSkipsSlots(t *testing.T) {
	s := timetable() // 07, 12, 17, 22; grace 3 s
	for _, c := range []struct {
		name        string
		usedUp, now time.Time
		want        time.Time
	}{
		{"reset long after the slot", at(13, 30, 0), at(11, 0, 0), at(17, 0, 3)},
		{"checked within the slot", at(13, 30, 0), at(12, 2, 0), at(17, 0, 3)},
		{"reset before the slot", at(11, 30, 0), at(9, 0, 0), at(12, 0, 3)},
		{"reset within the slot", at(12, 6, 0), at(9, 0, 0), at(12, 6, 3)},
		{"reset plus grace on sendBy", at(12, 8, 57), at(9, 0, 0), at(12, 9, 0)},
		{"reset plus grace past sendBy", at(12, 8, 58), at(9, 0, 0), at(17, 0, 3)},
		{"last slot skipped", at(1, 0, 0).AddDate(0, 0, 1), at(21, 0, 0), at(7, 0, 3).AddDate(0, 0, 1)},
		// The reading is older than its reset: the window has ended.
		{"reset passed", at(11, 30, 0), at(12, 1, 0), at(12, 1, 0)},
		{"grace after the reset", at(12, 1, 0), at(12, 1, 1), at(12, 1, 3)},
	} {
		if due, _ := s.Plan(&store.TargetState{}, c.usedUp, c.usedUp, c.now); !due.Equal(c.want) {
			t.Errorf("%s: due %v, want %v", c.name, due.In(shanghai), c.want.In(shanghai))
		}
	}

	// A quota that comes back within the slot is ignited in it.
	ts := &store.TargetState{}
	if due, _ := s.Plan(ts, at(13, 30, 0), at(13, 30, 0), at(12, 0, 0)); !due.Equal(at(17, 0, 3)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
	if due, _ := s.Plan(ts, time.Time{}, time.Time{}, at(12, 4, 0)); !due.Equal(at(12, 4, 0)) {
		t.Fatalf("due %v after the quota came back", due.In(shanghai))
	}

	// A longer retry decides.
	ts = &store.TargetState{RetryAtEpoch: epoch(at(12, 8, 0))}
	if due, _ := s.Plan(ts, at(12, 6, 0), at(12, 6, 0), at(12, 5, 0)); !due.Equal(at(12, 8, 0)) {
		t.Fatalf("due %v with a retry", due.In(shanghai))
	}
}

// A slot skipped for a reset after its sendBy stays closed once the reset
// has passed within the tolerance, as after a retry. Hours before, the
// slot is not closed: the quota may come back earlier.
func TestTimetableUsedUpWindowClosesTheSlotItEndsIn(t *testing.T) {
	s := timetable()
	ts := &store.TargetState{}
	reset := at(12, 9, 30)
	if due, _ := s.Plan(ts, reset, reset, at(9, 0, 0)); !due.Equal(at(17, 0, 3)) || ts.ClosedSlotEpoch != 0 {
		t.Fatalf("at 09:00: due %v, closed %v", due.In(shanghai), ts.ClosedSlotEpoch)
	}
	if due := s.DueAt(ts, time.Time{}, at(10, 0, 0)); !due.Equal(at(12, 0, 3)) {
		t.Fatalf("due %v after the quota came back early", due.In(shanghai))
	}
	if due, changed := s.Plan(ts, reset, reset, at(12, 1, 0)); !due.Equal(at(17, 0, 3)) || !changed || ts.ClosedSlotEpoch != float64(at(12, 0, 0).Unix()) {
		t.Fatalf("at 12:01: due %v, changed %v, closed %v", due.In(shanghai), changed, ts.ClosedSlotEpoch)
	}
	if due, _ := s.Plan(ts, reset, reset, at(12, 9, 40)); !due.Equal(at(17, 0, 3)) {
		t.Fatalf("due %v after the reset", due.In(shanghai))
	}
}

// The reading after the reset shows quota again before grace_seconds are
// over: a slot skipped for them stays closed also when they end after its
// tolerance, and the request does not go out right after the reset.
func TestTimetableSkippedSlotStaysClosedAfterTheReset(t *testing.T) {
	for _, c := range []struct {
		grace      int
		reset, now time.Time
	}{
		{3, at(12, 9, 58), at(12, 9, 59)},
		{3, at(12, 10, 0), at(12, 10, 0)},
		{120, at(12, 8, 30), at(12, 8, 35)},
		{300, at(12, 5, 1), at(12, 5, 2)},
	} {
		s := timetable()
		s.Cfg.GraceSeconds = c.grace
		want := at(17, 0, 0).Add(time.Duration(c.grace) * time.Second)
		ts := &store.TargetState{}
		if due, _ := s.Plan(ts, c.reset, c.reset, at(12, 1, 0)); !due.Equal(want) {
			t.Errorf("grace %d, reset %v: due %v", c.grace, c.reset.In(shanghai), due.In(shanghai))
		}
		if due, _ := s.Plan(ts, time.Time{}, time.Time{}, c.now); !due.Equal(want) {
			t.Errorf("grace %d, reset %v: due %v after the reset", c.grace, c.reset.In(shanghai), due.In(shanghai))
		}
	}
}

// In reset mode a used-up window changes nothing: Plan is DueAt, which
// already waits for the reset plus grace_seconds.
func TestResetModePlanIgnoresUsedUpWindow(t *testing.T) {
	s := schedule()
	ts := &store.TargetState{}
	due, changed := s.Plan(ts, at(13, 30, 0), at(13, 30, 0), at(11, 0, 0))
	if changed || !due.Equal(at(13, 30, 3)) || ts.ClosedSlotEpoch != 0 {
		t.Fatalf("due %v, changed %v, closed %v", due.In(shanghai), changed, ts.ClosedSlotEpoch)
	}
}
