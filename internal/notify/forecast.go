package notify

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/quota"
)

// forecastSteps is how many steps of an estimate a push shows.
const forecastSteps = 4

// recoveryStep is one stage of an expected recovery: at that time the
// remaining percentage is back to percent, without any new use.
type recoveryStep struct {
	at      time.Time
	percent float64
}

// recoversAt returns when an account whose windows are used up can be used
// again without any new use: at the latest reset of the used-up windows.
// ok is false when a used-up window has no reset still to come, so the
// time is not known; only a new reading shows that the quota is back.
func recoversAt(windows []quota.Window, now time.Time) (at time.Time, ok bool) {
	for _, w := range windows {
		if w.Remaining > ExhaustedRemaining {
			continue
		}
		if !w.Reset.After(now) {
			return time.Time{}, false
		}
		if w.Reset.After(at) {
			at = w.Reset
		}
	}
	return at, !at.IsZero()
}

// recoverySteps estimates the stages at which the total of members, all
// used up, recovers. Each account brings back its share of the weight of
// all of them, also of those whose time is not known; incomplete is set
// when some account's time is not known and only the known part is listed.
func recoverySteps(members []TotalMember, now time.Time) (steps []recoveryStep, incomplete bool) {
	type share struct {
		at     time.Time
		weight float64
	}
	largest, all := 0.0, 0.0
	for _, m := range members {
		largest = math.Max(largest, m.Weight)
	}
	if largest <= 0 {
		return nil, len(members) > 0
	}
	var shares []share
	for _, m := range members {
		weight := m.Weight / largest
		all += weight
		if at, ok := recoversAt(append([]quota.Window{m.Window}, m.Limits...), now); ok {
			shares = append(shares, share{at.Truncate(time.Second), weight})
		} else {
			incomplete = true
		}
	}
	slices.SortStableFunc(shares, func(x, y share) int { return x.at.Compare(y.at) })
	back := 0.0
	for i, s := range shares {
		back += s.weight
		if i+1 < len(shares) && shares[i+1].at.Equal(s.at) {
			continue
		}
		// Rounding neither hides an account with little weight nor makes up
		// for one that is missing.
		percent := math.Max(math.Round(back/all*1e4)/100, 0.01)
		if i+1 == len(shares) && !incomplete {
			percent = 100
		} else {
			percent = math.Min(percent, 99.99)
		}
		steps = append(steps, recoveryStep{at: s.at, percent: percent})
	}
	return steps, incomplete
}

// stepLines returns a line for each of the first forecastSteps steps, and
// one that says how many are left out. Steps of the same minute, which read
// the same, make one line.
func (a *Alerts) stepLines(steps []recoveryStep, now time.Time) []string {
	var times, lines []string
	for _, step := range steps {
		when := FormatTime(step.at, a.Cfg.Location(), a.Lang)
		line := T(a.Lang, "forecast_step", when, waitText(step.at.Sub(now), a.Lang), forecastPercent(step.percent))
		if n := len(times); n > 0 && times[n-1] == when {
			lines[n-1] = line
			continue
		}
		times, lines = append(times, when), append(lines, line)
	}
	if more := len(lines) - forecastSteps; more > 0 {
		lines = append(lines[:forecastSteps], T(a.Lang, "forecast_more", more))
	}
	return lines
}

// forecastPercent formats a percentage of a step: only a full window is
// 100%.
func forecastPercent(value float64) string {
	switch n := roundPercent(value); {
	case n == 0:
		return "<1%"
	case n == 100 && value < 100:
		return ">99%"
	default:
		return fmt.Sprintf("%d%%", n)
	}
}

// totalForecastLines returns the expected-recovery lines of an exhausted
// total. They name no account.
func (a *Alerts) totalForecastLines(steps []recoveryStep, incomplete bool, now time.Time) []string {
	lines := a.stepLines(steps, now)
	if len(lines) == 0 {
		return []string{T(a.Lang, "forecast_unknown")}
	}
	lines = append([]string{T(a.Lang, "forecast")}, lines...)
	if incomplete {
		lines = append(lines, T(a.Lang, "forecast_part"))
	}
	return lines
}

// groupForecastLine returns the expected-recovery line of a single account
// whose window just ran out, or "" when the body already says it: one
// used-up window with a known reset shows its recovery on its own line.
// The line is added when several windows are used up, so the later reset
// governs, or when the recovery time is not known.
func (a *Alerts) groupForecastLine(g Group, changes []change, now time.Time) string {
	var trigger *quota.Window
	for i := range changes {
		if changes[i].to == SeverityExhausted {
			trigger = &changes[i].window
			break
		}
	}
	if trigger == nil {
		return ""
	}
	var usedUp []quota.Window
	for _, w := range g.Windows {
		if w.Remaining <= ExhaustedRemaining {
			usedUp = append(usedUp, w)
		}
	}
	if len(usedUp) == 0 {
		usedUp = []quota.Window{*trigger}
	}
	at, ok := recoversAt(usedUp, now)
	if ok && len(usedUp) == 1 {
		return ""
	}
	label := quota.ShortLabel(trigger.Label)
	if a.Lang != LangEN {
		if short := windowShort(quota.Kind(*trigger)); short != "" {
			label = short
		}
	}
	if !ok {
		return T(a.Lang, "forecast_one_unknown", label)
	}
	step := T(a.Lang, "forecast_step", FormatTime(at, a.Cfg.Location(), a.Lang),
		waitText(at.Sub(now), a.Lang), forecastPercent(100))
	return T(a.Lang, "forecast_one", label, step)
}

// waitText is how long d is, in its two largest units and rounded up to the
// minute, or to the hour from a day on.
func waitText(d time.Duration, lang string) string {
	unit := time.Minute
	if d > 24*time.Hour-time.Minute {
		unit = time.Hour
	}
	// Divided first: d can be the longest Duration, which adding overflows.
	n := int(d / unit)
	if d%unit > 0 {
		n++
	}
	n = max(1, n)
	big, small, names := n/60, n%60, [2]string{"hours", "minutes"}
	if unit == time.Hour {
		big, small, names = n/24, n%24, [2]string{"days", "hours"}
	}
	var parts []string
	if big > 0 {
		parts = append(parts, T(lang, "wait_"+names[0], big))
	}
	if small > 0 {
		parts = append(parts, T(lang, "wait_"+names[1], small))
	}
	return T(lang, "wait", strings.Join(parts, " "))
}
