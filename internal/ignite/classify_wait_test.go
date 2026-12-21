package ignite

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// An error with a status is classified by the status alone: a server error
// whose body mentions a missing model or a limit stays transient.
func TestClassifyStatusDecidesAlone(t *testing.T) {
	for _, c := range []struct {
		err  error
		want Kind
	}{
		{&host.Error{Message: "model not found, invalid model", Status: 500}, Transient},
		{&host.Error{Message: "credential is unavailable", Status: 502}, Transient},
		{&host.Error{Message: "unsupported", Status: 503}, Transient},
		{&host.Error{Message: "everything is fine", Status: 404}, Hard},
		{&host.Error{Message: "everything is fine", Status: 429}, Hard},
		// Without a status the wording still decides.
		{errors.New("upstream returned HTTP 404"), Hard},
		{errors.New("connection reset"), Transient},
		// A model list that could not be read is no account problem, even
		// when CPA answered 401 or 429 for it.
		{fmt.Errorf("%w：%w", ErrModelList, errors.New("读取 CPA 模型列表失败: HTTP 401")), Transient},
		{fmt.Errorf("%w：%w", ErrModelList, errors.New("读取 CPA 模型列表失败: HTTP 429")), Transient},
	} {
		if got := Classify(c.err); got != c.want {
			t.Errorf("Classify(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}

// When the post-success hold and a retry are both pending, the later end
// holds the target.
func TestHeldUntilTakesLaterEnd(t *testing.T) {
	now := local(10, 0)
	s := schedule() // post-success hold 60s
	ts := &store.TargetState{
		LastSuccessEpoch: epoch(now),
		RetryAtEpoch:     epoch(now.Add(10 * time.Minute)),
	}
	if held := s.HeldUntil(ts, now); !held.Equal(now.Add(10 * time.Minute)) {
		t.Fatalf("held %v, want the retry end", held)
	}
	ts.RetryAtEpoch = epoch(now.Add(30 * time.Second))
	if held := s.HeldUntil(ts, now); !held.Equal(now.Add(time.Minute)) {
		t.Fatalf("held %v, want the hold end", held)
	}
}

// Retry and hold waits are capped at a day, however large the configured or
// stored values are.
func TestIgnitionWaitsCappedAtADay(t *testing.T) {
	now := local(10, 0)
	s := schedule()
	s.Cfg.FailureRetrySeconds = 1 << 40
	s.Cfg.FailureBackoffMultiplier = 10
	s.Cfg.PostSuccessHoldSeconds = 1 << 40
	ts := &store.TargetState{LastSuccessEpoch: epoch(now)}
	if held := s.HeldUntil(ts, now); !held.Equal(now.Add(maxIgnitionWait)) {
		t.Fatalf("held %v, want %v", held, now.Add(maxIgnitionWait))
	}
	ts = &store.TargetState{RetryAtEpoch: epoch(now.Add(30 * 24 * time.Hour))}
	if held := s.HeldUntil(ts, now); !held.Equal(now.Add(maxIgnitionWait)) {
		t.Fatalf("held %v, want the cap", held)
	}
	ts = &store.TargetState{ConsecutiveFailures: 1}
	outcome := s.RecordFailure(ts, now, errors.New("connection reset"))
	if outcome.RetryIn != maxIgnitionWait || !epochTime(ts.RetryAtEpoch).Equal(now.Add(maxIgnitionWait)) {
		t.Fatalf("outcome %+v retry %v", outcome, epochTime(ts.RetryAtEpoch))
	}
}
