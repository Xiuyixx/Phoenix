package notify

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/redact"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// totalRetryGap is how long after a notification of a total failed it is
// tried again. Totals are processed in every pass of the loop, which can
// follow each other at once.
const totalRetryGap = 5 * time.Minute

// Total is one window of a quota group over several accounts.
type Total struct {
	// Key is the key of its baseline in store.State Totals.
	Key      string
	Provider string
	// Group is the source label of the quota group, such as "GPT".
	Group    string
	WindowID string
	// Members are the windows of all accounts of the total, each with a
	// reading that still holds.
	Members []TotalMember
}

// TotalMember is the window of one account in a Total.
type TotalMember struct {
	// Key is the quota group key.
	Key    string
	Weight float64
	Plan   string
	Window quota.Window
	// Limits are the other windows of the account that apply together with
	// Window (the 7-day window next to the 5-hour one and the other way
	// round), for the expected recovery of a used-up Window: while either
	// is used up, neither can be used.
	Limits []quota.Window
}

// weighted returns the average of the members' remaining percentages by
// weight, and whether every one of them is used up. The weights are scaled
// by the largest, so that their sum stays finite, and the average is
// rounded to a millionth, so that equal members at a threshold are not
// above it.
func (t Total) weighted() (average float64, exhausted bool) {
	largest := 0.0
	for _, m := range t.Members {
		largest = math.Max(largest, m.Weight)
	}
	if largest <= 0 {
		return 0, false
	}
	sum, weights := 0.0, 0.0
	exhausted = true
	for _, m := range t.Members {
		weight := m.Weight / largest
		sum += m.Window.Remaining * weight
		weights += weight
		exhausted = exhausted && m.Window.Remaining <= ExhaustedRemaining
	}
	return math.Round(sum/weights*1e6) / 1e6, exhausted
}

// totalSeverity is Severity for a total. Only a total whose members are all
// used up is exhausted: one with little weight left does not round down.
func (a *Alerts) totalSeverity(remaining float64, exhausted bool) string {
	if exhausted {
		return SeverityExhausted
	}
	return a.Severity(math.Max(remaining, math.Nextafter(ExhaustedRemaining, 1)))
}

// criticalRemaining is the remaining percentage at or below which a window
// counts as critical for the reset reminder.
func (a *Alerts) criticalRemaining() float64 {
	return math.Max(a.Cfg.CriticalThreshold, ExhaustedRemaining)
}

// sameMembers reports whether old counts the accounts of t with their
// weights and plans. A plan that was not known before is no change.
func sameMembers(old *store.TotalState, t Total) bool {
	if len(old.Members) != len(t.Members) {
		return false
	}
	for _, m := range t.Members {
		was := old.Members[m.Key]
		if was == nil || was.Weight != m.Weight ||
			was.Plan != "" && m.Plan != "" && was.Plan != m.Plan {
			return false
		}
	}
	return true
}

// ProcessTotal compares t with its stored baseline, sends threshold,
// recovery and reset-reminder notifications, one window to a message, and
// updates the baseline. The caller gives only totals whose members all have
// a reading that holds.
//
// A total seen for the first time, or with other members, weights or plans,
// only records its baseline. Members are the same between two readings that
// are compared, so a total that rises by RecoveryJump has an account whose
// quota came back; the reset times of the accounts differ and decide
// nothing.
//
// What is done of a notification that is still retried, the push or the MCP
// inbox, is kept in the baseline, and the finished half is not repeated. It
// ends with what the notification tells: a recovery, other members or
// another reset start without it.
//
// tried is set when a notification was handed to the channels: the caller
// then saves the state, as a restart would otherwise repeat it.
func (a *Alerts) ProcessTotal(ctx context.Context, st *store.State, t Total, now time.Time) (tried bool) {
	if len(t.Members) == 0 {
		return false
	}
	old := st.Totals[t.Key]
	remaining, exhausted := t.weighted()
	current := a.totalSeverity(remaining, exhausted)
	levels := [3]float64{a.Cfg.NoticeThreshold, a.Cfg.LowThreshold, a.Cfg.CriticalThreshold}

	members := make(map[string]*store.TotalMember, len(t.Members))
	long := old != nil && old.Long
	for _, m := range t.Members {
		member := &store.TotalMember{Weight: m.Weight, Plan: m.Plan, Remaining: m.Window.Remaining}
		if old != nil {
			if was := old.Members[m.Key]; was != nil {
				member.ResetNotices = maps.Clone(was.ResetNotices)
				member.Undelivered = maps.Clone(was.Undelivered)
				withReminders(member, func(ws *store.WindowState) { dropPassedReminders(ws, now) })
				if member.Plan == "" {
					member.Plan = was.Plan
				}
			}
		}
		members[m.Key] = member
		long = long || !m.Window.Reset.IsZero() && m.Window.Reset.Sub(now) > 24*time.Hour
	}
	sevenDay := SevenDayClass(t.Members[0].Window, &store.WindowState{Long: long})

	if old == nil || !sameMembers(old, t) {
		if st.Totals == nil {
			st.Totals = map[string]*store.TotalState{}
		}
		ts := &store.TotalState{
			Members: members, Levels: levels, Severity: current, NotifiedSeverity: current,
			Remaining: remaining, NotifiedRemaining: remaining, RiseFrom: remaining, Lowest: remaining,
			Exhausted: exhausted, Long: long,
		}
		for _, member := range members {
			member.Undelivered = nil
		}
		// The reminders due already belong to the time before.
		for _, r := range a.totalReminders(t, ts, sevenDay, now) {
			r.record(ts)
		}
		st.Totals[t.Key] = ts
		return false
	}
	old.Members, old.Long = members, long

	if old.Levels != levels {
		// Other thresholds are no change of the quota: what was notified is
		// taken as notified under them. While an alert is still to be sent,
		// they do not raise the notified severity, which would drop it.
		pending := severityRank[old.Severity] > severityRank[old.NotifiedSeverity]
		to := a.totalSeverity(old.NotifiedRemaining, old.NotifiedSeverity == SeverityExhausted)
		if !pending || severityRank[to] < severityRank[old.NotifiedSeverity] {
			old.NotifiedSeverity = to
		}
		if old.Levels[2] != levels[2] {
			old.Lowest = old.Remaining
		}
		old.Levels = levels
	}

	critical := a.criticalRemaining()
	mode := a.Cfg.RecoveryNotify.For(sevenDay)
	if exhausted {
		old.Exhausted = true
	}
	rose := remaining-old.RiseFrom >= RecoveryJump
	if rose {
		wasExhausted := old.Exhausted
		p := &store.TotalRecovery{At: now.Unix(), Previous: old.RiseFrom, Rose: true, Exhausted: wasExhausted}
		if was := old.PendingRecovery; was != nil {
			p.Previous = math.Min(p.Previous, was.Previous)
			p.Exhausted = p.Exhausted || was.Exhausted
			if news := mode == config.RecoveryAll || mode == config.RecoveryAfterExhausted && wasExhausted; !news {
				// The same notification as the one still undelivered.
				p.Delivery = was.Delivery
			}
		}
		old.PendingRecovery = p
		old.Exhausted = false
		// The next fall below a threshold is notified again.
		to := a.totalSeverity(remaining, exhausted)
		if severityRank[to] < severityRank[old.NotifiedSeverity] {
			old.NotifiedSeverity = to
		}
		old.NotifiedRemaining = math.Max(old.NotifiedRemaining, remaining)
		// An alert still to be sent goes on from the risen total, and the
		// other ones are forgotten.
		done := a.totalProgress(old, to)
		old.Undelivered = store.TotalAlerts{}
		if severityRank[to] > severityRank[old.NotifiedSeverity] {
			a.noteThreshold(old, to, remaining, done)
		}
		old.RiseFrom = remaining
		if remaining > critical {
			old.Lowest = remaining
		}
	}
	old.RiseFrom = math.Min(old.RiseFrom, remaining)
	old.Lowest = math.Min(old.Lowest, remaining)
	old.Severity, old.Remaining = current, remaining
	if severityRank[current] <= severityRank[old.NotifiedSeverity] {
		old.NotifiedRemaining = math.Min(old.NotifiedRemaining, remaining)
	}
	for _, half := range []**store.TotalAlert{&old.Undelivered.Pushed, &old.Undelivered.Queued} {
		alert := *half
		if alert == nil {
			continue
		}
		if severity := a.totalSeverity(alert.Remaining, alert.Exhausted); severity == current {
			alert.Remaining = math.Min(alert.Remaining, remaining)
		}
		if severity := a.totalSeverity(alert.Remaining, alert.Exhausted); severityRank[severity] <= severityRank[old.NotifiedSeverity] && alert.Remaining >= old.NotifiedRemaining {
			*half = nil
		}
	}

	if wait := time.Unix(old.RetryAt, 0).Sub(now); old.RetryAt != 0 && wait > 0 && wait <= totalRetryGap {
		return false
	}
	old.RetryAt = 0
	// deliver sends msg, of whose earlier tries progress is done, and
	// reports whether nothing of it is left to deliver.
	deliver := func(msg Message, progress store.Delivery) (store.Delivery, bool) {
		tried = true
		out := a.deliver(ctx, msg, []store.Delivery{progress})
		if !out.Done[0] {
			old.RetryAt = now.Add(totalRetryGap).Unix()
		}
		return out.Progress[0], out.Done[0]
	}

	if severityRank[current] > severityRank[old.NotifiedSeverity] {
		progress, done := deliver(a.totalChangeMessage(t, current, remaining, now), a.totalProgress(old, current))
		if done {
			old.NotifiedSeverity, old.NotifiedRemaining = current, remaining
			for _, half := range []**store.TotalAlert{&old.Undelivered.Pushed, &old.Undelivered.Queued} {
				// That of a lower severity stays: the total may fall there
				// again.
				if alert := *half; alert != nil && severityRank[a.totalSeverity(alert.Remaining, alert.Exhausted)] <= severityRank[current] {
					old.NotifiedRemaining = math.Min(old.NotifiedRemaining, alert.Remaining)
					*half = nil
				}
			}
		} else {
			a.noteThreshold(old, current, remaining, progress)
		}
	}
	if p := old.PendingRecovery; p != nil {
		switch {
		case now.Sub(time.Unix(p.At, 0)) > pendingRecoveryAge,
			mode == config.RecoveryOff,
			mode == config.RecoveryAll && !p.Rose,
			mode == config.RecoveryAfterExhausted && !p.Exhausted,
			// Used again before the notification was delivered.
			remaining-p.Previous < RecoveryJump:
			old.PendingRecovery = nil
		default:
			var done bool
			if p.Delivery, done = deliver(a.totalRecoveryMessage(t, p.Previous, remaining, now), p.Delivery); done {
				old.PendingRecovery = nil
			}
		}
	}
	// Reminders of which different halves are done go apart: one that came
	// due since the last try does not repeat the others.
	due := a.totalReminders(t, old, sevenDay, now)
	for len(due) > 0 {
		progress := due[0].progress(old)
		var batch, rest []totalReminder
		for _, r := range due {
			if r.progress(old) == progress {
				batch = append(batch, r)
			} else {
				rest = append(rest, r)
			}
		}
		progress, done := deliver(a.totalReminderMessage(t, batch, current, remaining, now), progress)
		for _, r := range batch {
			if done {
				r.record(old)
			} else {
				r.note(old, progress)
			}
		}
		due = rest
	}
	return tried
}

// totalProgress is what is done of a pending alert of severity to. An alert
// of a lower total covers it, as in thresholdDelivery.
func (a *Alerts) totalProgress(ts *store.TotalState, to string) store.Delivery {
	covers := func(alert *store.TotalAlert) bool {
		return alert != nil && severityRank[a.totalSeverity(alert.Remaining, alert.Exhausted)] >= severityRank[to]
	}
	return store.Delivery{Pushed: covers(ts.Undelivered.Pushed), Queued: covers(ts.Undelivered.Queued)}
}

// noteThreshold records what is done of the alert of severity to about the
// total remaining. A half that already has an alert covering it keeps that.
func (a *Alerts) noteThreshold(ts *store.TotalState, to string, remaining float64, done store.Delivery) {
	had := a.totalProgress(ts, to)
	if done.Pushed && !had.Pushed {
		ts.Undelivered.Pushed = &store.TotalAlert{Remaining: remaining, Exhausted: to == SeverityExhausted}
	}
	if done.Queued && !had.Queued {
		ts.Undelivered.Queued = &store.TotalAlert{Remaining: remaining, Exhausted: to == SeverityExhausted}
	}
}

// totalReminder is a reset reminder due for one account of a total.
type totalReminder struct {
	key string
	reminder
}

// withReminders calls f with the reminders of member as those of a window,
// so that totals and single accounts match and keep them by the same rules.
func withReminders(member *store.TotalMember, f func(ws *store.WindowState)) {
	ws := store.WindowState{ResetNotices: member.ResetNotices, UndeliveredReminders: member.Undelivered}
	f(&ws)
	member.ResetNotices, member.Undelivered = ws.ResetNotices, ws.UndeliveredReminders
}

// record marks the leads of r as sent (recordReminders).
func (r totalReminder) record(ts *store.TotalState) {
	withReminders(ts.Members[r.key], func(ws *store.WindowState) { recordReminders(ws, r.reminder) })
}

// progress returns what is done of the reminder r (reminderDelivery).
func (r totalReminder) progress(ts *store.TotalState) (done store.Delivery) {
	withReminders(ts.Members[r.key], func(ws *store.WindowState) { done = reminderDelivery(ws, r.reminder) })
	return done
}

// note records what is done of the reminder r for its next try
// (noteReminder).
func (r totalReminder) note(ts *store.TotalState, progress store.Delivery) {
	withReminders(ts.Members[r.key], func(ws *store.WindowState) { noteReminder(ws, r.reminder, progress) })
}

// totalReminders returns the reset reminders due for the accounts of t,
// each by its own reset. The reset of an account that used nothing brings
// nothing back, and Codex moves it forward with every query.
func (a *Alerts) totalReminders(t Total, ts *store.TotalState, sevenDay bool, now time.Time) []totalReminder {
	mode := a.Cfg.ResetReminder.For(sevenDay)
	if mode == config.ReminderOff {
		return nil
	}
	var out []totalReminder
	for _, m := range t.Members {
		w := m.Window
		if w.Reset.IsZero() || roundPercent(w.Remaining) >= 100 || mode != config.ReminderAll && w.Remaining <= a.criticalRemaining() {
			continue
		}
		ws := store.WindowState{ResetNotices: ts.Members[m.Key].ResetNotices}
		reset := formatReset(w.Reset)
		if keys := dueReminders(&ws, a.Cfg.ResetReminderHours.For(sevenDay), reset, w.Reset.Sub(now)); len(keys) > 0 {
			out = append(out, totalReminder{key: m.Key, reminder: reminder{window: w, reset: reset, keys: keys}})
		}
	}
	slices.SortStableFunc(out, func(x, y totalReminder) int { return x.window.Reset.Compare(y.window.Reset) })
	return out
}

// totalPercent formats a total. One that rounds to 0% without being used
// up is "<1%".
func totalPercent(remaining float64, exhausted bool) string {
	if !exhausted && roundPercent(remaining) == 0 {
		return "<1%"
	}
	return fmt.Sprintf("%d%%", roundPercent(remaining))
}

// totalMessage returns a message about t with the item for the channels.
// It names no account and gives the item no reset time: a total has none.
func (a *Alerts) totalMessage(t Total, kind, itemType string, remaining float64) Message {
	group := redact.Text(t.Group)
	value := math.Round(remaining*100) / 100
	if value == 0 && itemType != SeverityExhausted && remaining > 0 {
		value = 0.01
	}
	return Message{
		Kind:  kind,
		Level: LevelActive,
		Label: T(a.Lang, "total_label", group),
		Group: t.Key,
		Items: []Item{{Type: itemType, Scope: config.ScopeTotal, Provider: t.Provider, Group: group, Window: t.WindowID, RemainingPercent: &value}},
	}
}

// totalBody returns the lines every message about t ends with: the total
// and the next reset of an account that used any quota.
func (a *Alerts) totalBody(t Total, remaining float64, exhausted bool, next bool, now time.Time) []string {
	lines := []string{T(a.Lang, "total_remaining", totalPercent(remaining, exhausted), len(t.Members))}
	var reset time.Time
	for _, m := range t.Members {
		w := m.Window
		if w.Reset.After(now) && roundPercent(w.Remaining) < 100 && (reset.IsZero() || w.Reset.Before(reset)) {
			reset = w.Reset
		}
	}
	if next && !reset.IsZero() {
		lines = append(lines, T(a.Lang, "total_next", CompactDuration(reset.Sub(now), a.Lang), FormatTime(reset, a.Cfg.Location(), a.Lang)))
	}
	return lines
}

func (t Total) short() string { return quota.ShortLabel(t.Members[0].Window.Label) }

func (a *Alerts) totalChangeMessage(t Total, severity string, remaining float64, now time.Time) Message {
	msg := a.totalMessage(t, KindQuota, severity, remaining)
	prefix := "🟡"
	switch severity {
	case SeverityLow:
		prefix = "🟠"
	case SeverityCritical, SeverityExhausted:
		prefix, msg.Level = "🔴", LevelTimeSensitive
	}
	exhausted := severity == SeverityExhausted
	msg.Title = fmt.Sprintf("%s %s · %s %s", prefix, msg.Label, t.short(), totalPercent(remaining, exhausted))
	if !exhausted {
		msg.Body = strings.Join(a.totalBody(t, remaining, exhausted, true, now), "\n")
		return msg
	}
	// The next reset alone may bring nothing back, while another window of
	// that account is used up: it is shown only when no step is known.
	steps, incomplete := recoverySteps(t.Members, now)
	lines := append(a.totalBody(t, remaining, exhausted, len(steps) == 0, now),
		a.totalForecastLines(steps, incomplete, now)...)
	msg.Body = strings.Join(lines, "\n")
	return msg
}

func (a *Alerts) totalRecoveryMessage(t Total, previous, remaining float64, now time.Time) Message {
	msg := a.totalMessage(t, KindRecovery, config.TypeRecovery, remaining)
	msg.Title = T(a.Lang, "total_recovered", msg.Label, t.short(), totalPercent(remaining, false))
	lines := append([]string{T(a.Lang, "total_previous", totalPercent(previous, previous == 0))}, a.totalBody(t, remaining, false, true, now)...)
	msg.Body = strings.Join(lines, "\n")
	return msg
}

func (a *Alerts) totalReminderMessage(t Total, due []totalReminder, severity string, remaining float64, now time.Time) Message {
	msg := a.totalMessage(t, KindReminder, config.TypeReminder, remaining)
	title, head := "total_reminder_part", T(a.Lang, "total_due_part", len(t.Members), len(due))
	if len(due) == len(t.Members) {
		title, head = "total_reminder_all", T(a.Lang, "total_due_all", len(t.Members))
	}
	msg.Title = T(a.Lang, title, msg.Label, t.short())
	lines := []string{head}
	for _, r := range due {
		lines = append(lines, T(a.Lang, "total_due", CompactDuration(r.window.Reset.Sub(now), a.Lang), FormatTime(r.window.Reset, a.Cfg.Location(), a.Lang)))
	}
	msg.Body = strings.Join(append(lines, a.totalBody(t, remaining, severity == SeverityExhausted, false, now)...), "\n")
	return msg
}
