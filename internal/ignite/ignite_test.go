package ignite

import (
	"errors"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

var shanghai = time.FixedZone("UTC+8", 8*3600)

func schedule() Schedule {
	return Schedule{Cfg: config.Default().Ignition, Loc: shanghai}
}

func local(hour, minute int) time.Time {
	return time.Date(2026, 10, 4, hour, minute, 0, 0, shanghai)
}

func TestWaitsForDailyStart(t *testing.T) {
	due := schedule().DueAt(&store.TargetState{}, time.Time{}, local(5, 0))
	if !due.Equal(local(7, 0)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestUsesResetPlusGrace(t *testing.T) {
	reset := local(10, 0)
	due := schedule().DueAt(&store.TargetState{}, reset, local(9, 0))
	if !due.Equal(reset.Add(3 * time.Second)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestResetAfterCutoffWaitsForNextDay(t *testing.T) {
	due := schedule().DueAt(&store.TargetState{}, local(23, 0), local(20, 0))
	if !due.Equal(local(7, 0).AddDate(0, 0, 1)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestAfterCutoffWaitsForNextDay(t *testing.T) {
	due := schedule().DueAt(&store.TargetState{}, time.Time{}, local(22, 31))
	if !due.Equal(local(7, 0).AddDate(0, 0, 1)) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestExpiredResetIsDueNow(t *testing.T) {
	now := local(12, 0)
	due := schedule().DueAt(&store.TargetState{}, local(11, 59), now)
	if !due.Equal(now) {
		t.Fatalf("due %v", due.In(shanghai))
	}
}

func TestRollingResetIsDetectedFromTwoObservations(t *testing.T) {
	ts := &store.TargetState{}
	first := local(9, 0)
	if Observe(ts, first.Add(5*time.Hour), first, false) {
		t.Fatal("one observation cannot be rolling")
	}
	second := first.Add(5 * time.Minute)
	if !Observe(ts, second.Add(5*time.Hour), second, false) {
		t.Fatal("reset moving with time must be rolling")
	}
	if due := schedule().DueAt(ts, second.Add(5*time.Hour), second); !due.Equal(second) {
		t.Fatalf("rolling window should be due now, got %v", due.In(shanghai))
	}
}

func TestFixedResetIsNotRolling(t *testing.T) {
	ts := &store.TargetState{}
	first := local(9, 0)
	reset := first.Add(5 * time.Hour)
	Observe(ts, reset, first, false)
	if Observe(ts, reset, first.Add(5*time.Minute), false) {
		t.Fatal("a fixed reset is a started window")
	}
}

func TestPassiveObservationIsNeverRolling(t *testing.T) {
	ts := &store.TargetState{}
	first := local(9, 0)
	Observe(ts, first.Add(5*time.Hour), first, false)
	second := first.Add(5 * time.Minute)
	if Observe(ts, second.Add(5*time.Hour), second, true) {
		t.Fatal("passive data comes from a real request, which starts the window")
	}
}

// TestRolloverKeepsOneRetry covers the i@ outage: an ignition failed on
// upstream overload just before the 5-hour window reset, and the retry was
// lost when the window rolled over. A pending retry survives the rollover
// and fires once in the new window instead of waiting for its reset.
func TestRolloverKeepsOneRetry(t *testing.T) {
	ts := &store.TargetState{}
	// The old window resets at 10:20.
	Observe(ts, local(10, 20), local(10, 19), false)
	// The ignition at the reset fails; the retry is due in 5 minutes.
	failAt := local(10, 20)
	if o := schedule().RecordFailure(ts, failAt, errors.New("connection reset")); o.CircuitOpened || o.RetryIn != 5*time.Minute {
		t.Fatalf("first failure %+v", o)
	}
	want := epochTime(epoch(failAt.Add(5 * time.Minute)))
	// The window rolls over a minute later; the poll observes the new reset.
	if Observe(ts, local(15, 20), local(10, 21), false) {
		t.Fatal("a new fixed reset is not rolling")
	}
	if got := epochTime(ts.RetryAtEpoch); !got.Equal(want) {
		t.Fatalf("retry must survive the rollover, got %v want %v", got.In(shanghai), want.In(shanghai))
	}
	if due := schedule().DueAt(ts, local(15, 20), local(10, 21)); !due.Equal(want) {
		t.Fatalf("due must be the retry, got %v want %v", due.In(shanghai), want.In(shanghai))
	}
}

// TestRolloverClearsCircuitPause covers the other side: a circuit pause is
// a deliberate backoff, so a window rollover still clears it instead of
// pulling an ignition forward.
func TestRolloverClearsCircuitPause(t *testing.T) {
	ts := &store.TargetState{}
	Observe(ts, local(10, 20), local(10, 19), false)
	now := local(10, 20)
	err := &host.Error{Code: "host_call_failed", Message: "upstream rejected", Status: 429}
	if o := schedule().RecordFailure(ts, now, err); !o.CircuitOpened {
		t.Fatalf("hard failure must open the circuit: %+v", o)
	}
	if Observe(ts, local(15, 20), local(10, 21), false) {
		t.Fatal("a new fixed reset is not rolling")
	}
	if ts.RetryAtEpoch != 0 || ts.CircuitOpenUntilEpoch != 0 {
		t.Fatalf("circuit pause must clear on rollover: %+v", ts)
	}
	if due := schedule().DueAt(ts, local(15, 20), local(10, 21)); !due.Equal(local(15, 20).Add(3 * time.Second)) {
		t.Fatalf("due must be the new reset plus grace, got %v", due.In(shanghai))
	}
}

func TestHardFailureOpensCircuitImmediately(t *testing.T) {
	ts := &store.TargetState{}
	now := local(10, 0)
	err := &host.Error{Code: "host_call_failed", Message: "upstream rejected", Status: 429}
	outcome := schedule().RecordFailure(ts, now, err)
	if !outcome.CircuitOpened || !outcome.NotifyCircuit || !outcome.Until.Equal(local(7, 0).AddDate(0, 0, 1)) {
		t.Fatalf("outcome %+v", outcome)
	}
	again := schedule().RecordFailure(ts, now.Add(time.Minute), err)
	if again.NotifyCircuit {
		t.Fatal("the pause must be notified only once")
	}
}

func TestTransientFailureBacksOffThenOpensCircuit(t *testing.T) {
	ts := &store.TargetState{}
	now := local(10, 0)
	err := errors.New("connection reset")
	if o := schedule().RecordFailure(ts, now, err); o.CircuitOpened || o.RetryIn != 5*time.Minute {
		t.Fatalf("first failure %+v", o)
	}
	if o := schedule().RecordFailure(ts, now, err); o.CircuitOpened || o.RetryIn != 15*time.Minute {
		t.Fatalf("second failure %+v", o)
	}
	if o := schedule().RecordFailure(ts, now, err); !o.CircuitOpened || !o.Until.Equal(local(11, 0)) {
		t.Fatalf("third failure must pause one hour, got %+v", o)
	}
}

// TestAuthUnavailableWrapping402IsTransientAndCapped covers the akk@
// outage: the upstream answers 402 deactivated_workspace, CPA surfaces it
// as auth_unavailable, and the ignition fails three times. The 402 must
// stay transient (the auth may come back), and the circuit it opens must
// last one hour, not until the next daily start.
func TestAuthUnavailableWrapping402IsTransientAndCapped(t *testing.T) {
	ts := &store.TargetState{}
	now := local(10, 0)
	err := errors.New(`host_call_failed: auth_unavailable: no auth available (providers=codex, model=gpt-6-luna; last upstream error: {"error": {"message": "Payment Required", "code": "deactivated_workspace"}, "status": 402}) (HTTP 503)`)
	if Classify(err) != Transient {
		t.Fatalf("402 wrapped in auth_unavailable must be transient, got %v", Classify(err))
	}
	for i := 0; i < 2; i++ {
		if o := schedule().RecordFailure(ts, now, err); o.CircuitOpened {
			t.Fatalf("failure %d must not open the circuit: %+v", i+1, o)
		}
	}
	o := schedule().RecordFailure(ts, now, err)
	if !o.CircuitOpened || !o.Until.Equal(local(11, 0)) {
		t.Fatalf("third failure must pause one hour, got %+v", o)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		want Kind
	}{
		{&host.Error{Code: "host_call_failed", Message: "auth_not_found: no auth available", Status: 503}, Unsupported},
		{&host.Error{Code: "host_call_failed", Message: "unknown provider for model x", Status: 400}, Unsupported},
		{&host.Error{Code: "host_call_failed", Message: "All credentials for model x are cooling down", Status: 429}, Transient},
		{&host.Error{Code: "host_call_failed", Message: "upstream error", Status: 401}, Hard},
		{&host.Error{Code: "host_call_failed", Message: "upstream error", Status: 502}, Transient},
		{&host.Error{Code: "host_call_failed", Message: "upstream error", Status: 402}, Transient},
		{ErrNotConfirmed, Hard},
		{errors.Join(ErrNoModel, errors.New("auth_not_found")), Hard},
	}
	for _, c := range cases {
		if got := Classify(c.err); got != c.want {
			t.Errorf("%v: got %v want %v", c.err, got, c.want)
		}
	}
}

func TestModelRejected(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&host.Error{Code: "model_execution_failed", Message: `{"type":"error","error":{"type":"not_found_error","message":"model: claude-haiku-5-5"}}`, Status: 404}, true},
		{&host.Error{Code: "model_execution_failed", Message: "invalid_request_error", Status: 400}, true},
		{errors.New("upstream returned HTTP 404"), true},
		{&host.Error{Code: "model_execution_failed", Message: "model not found", Status: 401}, false},
		{&host.Error{Code: "model_execution_failed", Message: "upstream error", Status: 403}, false},
		{&host.Error{Code: "model_execution_failed", Message: "rate_limit_error", Status: 429}, false},
		{&host.Error{Code: "host_call_failed", Message: "auth_not_found: no auth available", Status: 503}, false},
		{&host.Error{Code: "host_call_failed", Message: "upstream error", Status: 502}, false},
		// A disabled account refuses every model; it is no model rejection.
		{&host.Error{Code: "host_call_failed", Message: `{"error":{"code":400,"message":"This service has been disabled in this account for violation of Terms of Service.","status":"FAILED_PRECONDITION"}}`, Status: 400}, false},
		{&host.Error{Code: "host_call_failed", Message: `{"error":{"code":403,"message":"This service has been disabled in this account.","details":[{"reason":"TOS_VIOLATION"}]}}`, Status: 403}, false},
		// A model disabled in the account is one, also with HTTP 403.
		{&host.Error{Code: "host_call_failed", Message: `{"error":{"code":403,"message":"Model x is disabled in this account.","status":"PERMISSION_DENIED"}}`, Status: 403}, true},
		{&host.Error{Code: "host_call_failed", Message: `{"error":{"message":"Your account has been deactivated.","type":"invalid_request_error","code":"account_deactivated"}}`, Status: 400}, false},
		{ErrNotConfirmed, false},
		{errors.Join(ErrNoModel, errors.New("not found")), false},
	}
	for _, c := range cases {
		if got := ModelRejected(c.err); got != c.want {
			t.Errorf("%v: got %v want %v", c.err, got, c.want)
		}
	}
}

// cooldownError is the error CPA returned at 22:00:01 on 2026-10-04, when the
// credential was still cooling down 16 seconds after the 5-hour reset.
func cooldownError() error {
	return &host.Error{Code: "host_call_failed", Status: 429, Message: `{"error":{"code":"model_cooldown","last_upstream_error":"rate_limit_error: This request would exceed your account's rate limit. Please try again later.","message":"All credentials for model claude-sonnet-4-6 are cooling down via provider claude","model":"claude-sonnet-4-6","provider":"claude","reset_seconds":17,"reset_time":"16s"}}`}
}

func TestCooldownRetriesWhenItEnds(t *testing.T) {
	ts := &store.TargetState{}
	now := local(22, 0)
	o := schedule().RecordFailure(ts, now, cooldownError())
	if o.CircuitOpened || !o.Cooldown || o.RetryIn != 20*time.Second {
		t.Fatalf("outcome %+v", o)
	}
	if ts.ConsecutiveFailures != 0 {
		t.Fatalf("a cooldown must not count as a failure, got %d", ts.ConsecutiveFailures)
	}
	if held := schedule().HeldUntil(ts, now); !held.Equal(now.Add(20 * time.Second)) {
		t.Fatalf("held until %v", held)
	}
}

func TestRepeatedCooldownCountsAsFailure(t *testing.T) {
	ts := &store.TargetState{}
	now := local(22, 0)
	schedule().RecordFailure(ts, now, cooldownError())
	o := schedule().RecordFailure(ts, now.Add(20*time.Second), cooldownError())
	if o.Cooldown || ts.ConsecutiveFailures != 1 || o.RetryIn != 5*time.Minute {
		t.Fatalf("second cooldown %+v, failures %d", o, ts.ConsecutiveFailures)
	}
}

func TestLongCooldownIsNotWaitedOut(t *testing.T) {
	if _, ok := CooldownWait(errors.New(`model_cooldown "reset_seconds":3600`)); ok {
		t.Fatal("an hour-long cooldown must use the normal retry")
	}
	if _, ok := CooldownWait(errors.New("connection reset")); ok {
		t.Fatal("other errors are not cooldowns")
	}
}

// overloadError is the stream error the parser produces when OpenAI answers
// server_is_overloaded during an ignition.
func overloadError() error {
	return &host.Error{Code: "server_is_overloaded", Status: 502, Message: "ignition provider stream error"}
}

// overloadAuthUnavailableError is the host error CPA returned at 09:05 on
// 2026-12-11, when the Codex credential was in local cooldown because the
// upstream was overloaded.
func overloadAuthUnavailableError() error {
	return errors.New("host_call_failed: auth_unavailable: no auth available (providers=codex, model=gpt-6-luna; last upstream error: server_is_overloaded: Our servers are currently overloaded. Please try again later.) (HTTP 503)")
}

func TestOverloadDoesNotCountAsFailure(t *testing.T) {
	ts := &store.TargetState{}
	now := local(22, 0)
	o := schedule().RecordFailure(ts, now, overloadError())
	if o.CircuitOpened || ts.ConsecutiveFailures != 0 || o.RetryIn != 5*time.Minute {
		t.Fatalf("outcome %+v, failures %d", o, ts.ConsecutiveFailures)
	}
	if held := schedule().HeldUntil(ts, now); !held.Equal(now.Add(5 * time.Minute)) {
		t.Fatalf("held until %v", held)
	}
}

func TestOverloadAuthUnavailableDoesNotCountAsFailure(t *testing.T) {
	ts := &store.TargetState{}
	now := local(22, 0)
	o := schedule().RecordFailure(ts, now, overloadAuthUnavailableError())
	if o.CircuitOpened || ts.ConsecutiveFailures != 0 || o.RetryIn != 5*time.Minute {
		t.Fatalf("outcome %+v, failures %d", o, ts.ConsecutiveFailures)
	}
}

func TestRepeatedOverloadStillRetries(t *testing.T) {
	ts := &store.TargetState{}
	now := local(22, 0)
	for i := 0; i < 5; i++ {
		o := schedule().RecordFailure(ts, now.Add(time.Duration(i)*5*time.Minute), overloadError())
		if o.CircuitOpened || ts.ConsecutiveFailures != 0 || o.RetryIn != 5*time.Minute {
			t.Fatalf("attempt %d: outcome %+v, failures %d", i, o, ts.ConsecutiveFailures)
		}
	}
}

func TestIsOverload(t *testing.T) {
	if !IsOverload(overloadError()) || !IsOverload(overloadAuthUnavailableError()) {
		t.Fatal("overload errors must be recognized")
	}
	if IsOverload(errors.New("provider_stream_error: ignition provider stream error")) || IsOverload(errors.New("connection reset")) {
		t.Fatal("other errors are not overloads")
	}
}
