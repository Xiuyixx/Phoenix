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
	"github.com/Xiuyixx/Phoenix/internal/failure"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/redact"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// Severities, from best to worst.
const (
	SeverityNormal    = "normal"
	SeverityNotice    = "notice"
	SeverityLow       = "low"
	SeverityCritical  = "critical"
	SeverityExhausted = "exhausted"
)

var severityRank = map[string]int{
	SeverityNormal: 0, SeverityNotice: 1, SeverityLow: 2, SeverityCritical: 3, SeverityExhausted: 4,
}

// resetTolerance treats two reset times as the same cycle when they differ
// by at most this much; providers return slightly different values per call.
const resetTolerance = 10 * time.Second

// alertResetTolerance is the resetTolerance of the alert decisions: whether
// a cycle ended, whether a recovery renews the threshold baseline, and
// whether a reset reminder was already sent. A passive reading can carry
// the reset time truncated to the minute (19:59:00 for 19:59:59) while an
// active query gives it to the second, so an alert sent for one reading
// would otherwise be sent again for the other. SameResetCycle keeps the
// narrower resetTolerance for its other callers.
const alertResetTolerance = 2 * time.Minute

// RecoveryJump is the rise, in percentage points since the previous reading,
// that counts as a recovery when the reset time has not changed. Smaller
// rises are noise: usage endpoints and response headers can differ by a
// point. The page uses the same value to find resets in the chart.
const RecoveryJump = 5

// Group is a quota group as seen by the alert logic.
type Group struct {
	Key     string
	Label   string
	Windows []quota.Window
	// Account is the account email when the host listed one, empty
	// otherwise; the Phoenix body falls back to the credential index from
	// Key. Provider is the provider ID, for the 模型 line.
	Account  string
	Provider string
	// SourceLabel is the name of the quota group without the account, and
	// AccountLabel the masked name of the account; both go into the items
	// of the messages (Item Group and Account).
	SourceLabel  string
	AccountLabel string
	// Single marks the windows, by ID, that no other account has: their
	// items stand for the account and the total (ScopeBoth).
	Single map[string]bool
}

// item returns the item of type kind about window w of g.
func (g Group) item(kind string, w quota.Window) Item {
	group := g.SourceLabel
	if group == "" {
		group = cleanLabel(g.Label)
	}
	item := Item{Type: kind, Scope: config.ScopeAccount, Provider: groupProvider(g), Group: group,
		Account: g.AccountLabel, Window: w.ID, ResetAt: formatReset(w.Reset)}
	if g.Single[w.ID] {
		item.Scope = ScopeBoth
	}
	if remaining := w.Remaining; !math.IsNaN(remaining) && !math.IsInf(remaining, 0) {
		item.RemainingPercent = &remaining
	}
	return item
}

// itemMessage is build's message about parts, with an item per part, which
// a channel can also get in part.
func itemMessage[T any](g Group, parts []T, item func(T) Item, build func(Group, []T) Message) Message {
	msg := build(g, parts)
	for _, part := range parts {
		msg.Items = append(msg.Items, item(part))
	}
	items := msg.Items
	msg.subset = func(keep []bool) Message {
		var kept []T
		var keptItems []Item
		left := map[string]bool{}
		for i, part := range parts {
			if keep[i] {
				kept, keptItems = append(kept, part), append(keptItems, items[i])
			} else {
				left[items[i].Window] = true
			}
		}
		shown := g
		shown.Windows = slices.DeleteFunc(slices.Clone(g.Windows), func(w quota.Window) bool { return left[w.ID] })
		msg := build(shown, kept)
		msg.Items = keptItems
		return msg
	}
	return msg
}

// Alerts turns quota changes into notifications.
type Alerts struct {
	Cfg    config.Config
	Sender Sender
	// Lang is the notification language, LangZH or LangEN.
	Lang string
	// OnSent is called for every delivered notification, for the event log.
	OnSent func(msg Message)
	// OnError is called when a delivery fails.
	OnError func(msg Message, err error)
}

// ExhaustedRemaining is the remaining percentage at or below which a window
// counts as used up.
const ExhaustedRemaining = 0.01

// Severity classifies a remaining percentage with the configured thresholds.
func (a *Alerts) Severity(remaining float64) string {
	switch {
	case remaining <= ExhaustedRemaining:
		return SeverityExhausted
	case remaining <= a.Cfg.CriticalThreshold:
		return SeverityCritical
	case remaining <= a.Cfg.LowThreshold:
		return SeverityLow
	case remaining <= a.Cfg.NoticeThreshold:
		return SeverityNotice
	}
	return SeverityNormal
}

func formatReset(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func parseReset(value string) time.Time {
	return quota.ParseTime(value)
}

// SameResetCycle reports whether two stored reset times belong to the same window.
func SameResetCycle(left, right string) bool {
	return resetsWithin(left, right, resetTolerance)
}

// resetsWithin reports whether two stored reset times differ by at most
// tolerance.
func resetsWithin(left, right string, tolerance time.Duration) bool {
	if left == "" || right == "" {
		return false
	}
	if left == right {
		return true
	}
	l, r := parseReset(left), parseReset(right)
	if l.IsZero() || r.IsZero() {
		return false
	}
	diff := l.Sub(r)
	if diff < 0 {
		diff = -diff
	}
	return diff <= tolerance
}

// CompactDuration formats a duration as 05h, 03d or 12m.
func CompactDuration(d time.Duration, lang string) string {
	seconds := d.Seconds()
	if seconds <= 0 {
		return T(lang, "due")
	}
	unit := func(size float64, suffix string) string {
		n := int(seconds/size + 0.5)
		if n < 1 {
			n = 1
		}
		return fmt.Sprintf("%02d%s", n, suffix)
	}
	switch {
	case seconds >= 86400:
		return unit(86400, "d")
	case seconds >= 3600:
		return unit(3600, "h")
	}
	return unit(60, "m")
}

// roundPercent rounds half to even, matching the notification format of the
// Python version this plugin replaces.
func roundPercent(value float64) int {
	return int(math.RoundToEven(value))
}

func (a *Alerts) windowLine(w quota.Window, now time.Time) string {
	label := quota.ShortLabel(w.Label)
	value := fmt.Sprintf("%d%%", roundPercent(w.Remaining))
	if w.Reset.IsZero() {
		return T(a.Lang, "window_line", label, value)
	}
	return T(a.Lang, "window_line_reset", label, value, CompactDuration(w.Reset.Sub(now), a.Lang), FormatTime(w.Reset, a.Cfg.Location(), a.Lang))
}

func (a *Alerts) body(g Group, now time.Time) string {
	lines := make([]string, 0, len(g.Windows))
	for _, w := range g.Windows {
		lines = append(lines, a.windowLine(w, now))
	}
	return strings.Join(lines, "\n")
}

type change struct {
	window quota.Window
	to     string
}

type recovery struct {
	window   quota.Window
	previous *float64
}

// reminder is a reset reminder of one window. keys are the ResetNotices
// keys of the leads that are due; one message covers all of them.
type reminder struct {
	window quota.Window
	reset  string
	keys   []string
}

func (a *Alerts) buildChangeMessage(g Group, changes []change, now time.Time) Message {
	worst := changes[0]
	for _, c := range changes[1:] {
		if severityRank[c.to] > severityRank[worst.to] {
			worst = c
		}
	}
	forecast := a.groupForecastLine(g, changes, now)
	if a.Lang != LangEN {
		// Phoenix style (v0.0.18): single-emoji title and the
		// 账号 / 模型 / 5H / 7D / 状态 / 时间 body.
		now = now.In(a.Cfg.Location())
		title, body := quotaStatusMessage(g, quota.Kind(worst.window), worst.to, now, forecast)
		level := LevelActive
		if worst.to == SeverityCritical || worst.to == SeverityExhausted {
			level = LevelTimeSensitive
		}
		return Message{
			Kind:  KindQuota,
			Title: title,
			Body:  body,
			Level: level,
			Label: g.Label,
			Group: g.Key,
		}
	}
	parts := make([]string, 0, len(changes))
	for _, c := range changes {
		text := fmt.Sprintf("%s %d%%", quota.ShortLabel(c.window.Label), roundPercent(c.window.Remaining))
		if !c.window.Reset.IsZero() {
			text += " | " + CompactDuration(c.window.Reset.Sub(now), a.Lang)
		}
		parts = append(parts, text)
	}
	// Yellow for the first threshold, red from the second one down; the
	// page colors quota the same way. ⚠️ is kept for errors.
	prefix, level := "🟡", LevelActive
	if worst.to != SeverityNotice {
		prefix = "🔴"
	}
	if worst.to == SeverityCritical || worst.to == SeverityExhausted {
		level = LevelTimeSensitive
	}
	body := a.body(g, now)
	if forecast != "" {
		body += "\n" + forecast
	}
	return Message{
		Kind:  KindQuota,
		Title: fmt.Sprintf("%s %s · %s", prefix, g.Label, strings.Join(parts, " / ")),
		Body:  body,
		Level: level,
		Label: g.Label,
		Group: g.Key,
	}
}

// buildRecoveryMessage lists the reset windows in the title. The body starts
// with what was left of each window in the ended cycle, when known.
func (a *Alerts) buildRecoveryMessage(g Group, recoveries []recovery, now time.Time) Message {
	if a.Lang != LangEN {
		// Phoenix style (v0.0.18): a recovery is a green Normal status
		// notification with the 账号 / 模型 / 5H / 7D / 状态 / 时间 body.
		now = now.In(a.Cfg.Location())
		trigger := quota.Kind(recoveries[0].window)
		title, body := quotaStatusMessage(g, trigger, SeverityNormal, now)
		ids := make([]string, 0, len(recoveries))
		for _, r := range recoveries {
			ids = append(ids, r.window.ID)
		}
		return Message{
			Kind:    KindRecovery,
			Title:   title,
			Body:    body,
			Level:   LevelActive,
			Label:   g.Label,
			Group:   g.Key,
			Windows: ids,
		}
	}
	labels := make([]string, 0, len(recoveries))
	ids := make([]string, 0, len(recoveries))
	var previous []string
	for _, r := range recoveries {
		label := quota.ShortLabel(r.window.Label)
		labels = append(labels, label)
		ids = append(ids, r.window.ID)
		if r.previous != nil {
			previous = append(previous, fmt.Sprintf("%s %d%%", label, roundPercent(*r.previous)))
		}
	}
	body := a.body(g, now)
	if len(previous) > 0 {
		body = T(a.Lang, "previous_cycle", strings.Join(previous, " / ")) + "\n" + body
	}
	return Message{
		Kind:    KindRecovery,
		Title:   T(a.Lang, "recovered", g.Label, strings.Join(labels, " / ")),
		Body:    body,
		Level:   LevelActive,
		Label:   g.Label,
		Group:   g.Key,
		Windows: ids,
	}
}

func (a *Alerts) buildReminderMessage(g Group, reminders []reminder, now time.Time) Message {
	if a.Lang != LangEN {
		// Phoenix style (v0.0.18): single-⏰ title and the 账号 / 模型 /
		// 5H / 7D / 状态 / 时间 body, one countdown per reminding window.
		now = now.In(a.Cfg.Location())
		var parts []string
		for _, r := range reminders {
			parts = append(parts, fmt.Sprintf("%s 窗口将于 %s 后重置", windowShort(quota.Kind(r.window)), formatQuotaRemaining(r.window.Reset.Sub(now))))
		}
		title := fmt.Sprintf("⏰ %s 重置提醒", cleanLabel(g.Label))
		body := phoenixBody(g, "Reminder（"+strings.Join(parts, "；")+"）", true, now)
		return Message{
			Kind:  KindReminder,
			Title: title,
			Body:  body,
			Level: LevelActive,
			Label: g.Label,
			Group: g.Key,
		}
	}
	labels := make([]string, 0, len(reminders))
	for _, r := range reminders {
		labels = append(labels, quota.ShortLabel(r.window.Label))
	}
	return Message{
		Kind:  KindReminder,
		Title: T(a.Lang, "reset_reminder", g.Label, strings.Join(labels, " / ")),
		Body:  a.body(g, now),
		Level: LevelActive,
		Label: g.Label,
		Group: g.Key,
	}
}

// SevenDayClass reports whether the recovery and reminder settings treat w
// as a 7-day window. 5-hour and 7-day windows are known by their labels. A
// window of another kind counts as a 7-day window once it was seen more
// than a day before its reset; ws may be nil.
func SevenDayClass(w quota.Window, ws *store.WindowState) bool {
	switch {
	case quota.IsSevenDay(w):
		return true
	case quota.IsFiveHour(w):
		return false
	}
	return ws != nil && ws.Long
}

// cycleEnded reports whether w belongs to a new cycle after the reading in
// old. When both reset times are known, the reset time must have moved and
// either the old one must have passed or the quota must have risen by
// RecoveryJump; Codex reports a reset time that moves forward with every
// query while a window is unused, and that alone is no reset. Without a new
// reset time, a passed old reset time or a rise by RecoveryJump counts.
func cycleEnded(old *store.WindowState, w quota.Window, now time.Time) bool {
	rose := w.Remaining-old.Remaining >= RecoveryJump
	oldReset := parseReset(old.Reset)
	passed := !oldReset.IsZero() && !now.Before(oldReset.Add(-resetTolerance))
	if !oldReset.IsZero() && !w.Reset.IsZero() {
		if resetsWithin(old.Reset, formatReset(w.Reset), alertResetTolerance) {
			return false
		}
		return passed || rose
	}
	return passed || rose
}

// staleReading reports whether w reports a reset time that already passed
// and belongs to a cycle that ended or was followed by a later one. Usage
// records arrive when a request completes, so a long request started before
// a reset delivers the old cycle's headers after it.
func staleReading(old *store.WindowState, w quota.Window, now time.Time) bool {
	if w.Reset.IsZero() || now.Before(w.Reset) {
		return false
	}
	reset := formatReset(w.Reset)
	if SameResetCycle(reset, old.EndedReset) {
		return true
	}
	oldReset := parseReset(old.Reset)
	return !oldReset.IsZero() && w.Reset.Before(oldReset.Add(-resetTolerance))
}

// Bounced reports whether w reports the reset time of the cycle that ended
// last, ws.EndedReset. The Antigravity quota API sometimes answers from the
// state before a reset for a few minutes after it: the 7-day window goes
// from 95% to 100% with a new reset time and back to 95% with the old one.
// Such a reading neither changes the baseline nor notifies, and records no
// reset or exhaustion event. A reading whose reset time has passed is
// handled as stale before this check.
func Bounced(ws *store.WindowState, w quota.Window) bool {
	return ws != nil && !ws.Rebase && !w.Reset.IsZero() && SameResetCycle(formatReset(w.Reset), ws.EndedReset)
}

// A bounce that lasts shows that the detected reset was wrong and the
// provider still counts the old cycle. Seen 2026-10-22 on Antigravity: the
// 7-day window reported an unused new cycle for almost five hours, then the
// old cycle with 95% until its reset two days later. The reading of the old
// cycle is accepted once bounced readings in a row span bounceAcceptAge and
// number at least bounceAcceptReadings. The bounces seen so far ended after
// one or two readings, under 10 minutes with the default 5-minute poll, so
// 30 minutes leaves a wide margin; the reading count keeps two readings far
// apart, after a restart or with a long poll interval, from deciding alone.
const (
	bounceAcceptAge      = 30 * time.Minute
	bounceAcceptReadings = 3
)

// bounceAccepted counts one bounced reading and reports whether the old
// cycle is to be accepted.
func bounceAccepted(ws *store.WindowState, now time.Time) bool {
	if ws.BounceSince == 0 || ws.BounceReadings == 0 {
		ws.BounceSince, ws.BounceReadings = now.Unix(), 0
	}
	ws.BounceReadings++
	return ws.BounceReadings >= bounceAcceptReadings && now.Sub(time.Unix(ws.BounceSince, 0)) >= bounceAcceptAge
}

// newBaseline returns the baseline for a window seen for the first time.
// keep is the earlier state of the window or nil; a new baseline after a
// plan change keeps the reminders already sent for a reset, and the cycle
// that already ended.
func (a *Alerts) newBaseline(w quota.Window, keep *store.WindowState, now time.Time) *store.WindowState {
	current := a.Severity(w.Remaining)
	long := !w.Reset.IsZero() && w.Reset.Sub(now) > 24*time.Hour
	ws := &store.WindowState{
		Severity:         current,
		NotifiedSeverity: current,
		Remaining:        w.Remaining,
		Reset:            formatReset(w.Reset),
		LastSeen:         now.Unix(),
		Exhausted:        w.Remaining <= ExhaustedRemaining,
		Long:             long,
	}
	if keep != nil {
		ws.ResetNotices = maps.Clone(keep.ResetNotices)
		ws.UndeliveredReminders = maps.Clone(keep.UndeliveredReminders)
		ws.EndedReset, ws.Long = keep.EndedReset, keep.Long || long
	}
	if !w.Reset.IsZero() && now.Before(w.Reset) {
		ws.CycleReset, ws.CycleRemaining, ws.CycleSeen = ws.Reset, w.Remaining, now.Unix()
	}
	return ws
}

// previousReadingAge is how old the last reading of an ended cycle may be,
// measured at the reset, to be reported as what was left of that cycle.
const previousReadingAge = 15 * time.Minute

// pendingRecoveryAge is how long an undelivered recovery notification is
// retried.
const pendingRecoveryAge = time.Hour

// endedCycle returns the last remaining percentage of the cycle that ended
// before w, or nil when no reading close enough to its end exists. With a
// known reset time only readings taken before it count; a provider may keep
// reporting the passed reset time with the new cycle's value. A used-up
// window stays used up until its reset, so that reading never gets old.
func endedCycle(old *store.WindowState, now time.Time) *float64 {
	previous, seen, end := old.Remaining, old.LastSeen, now
	if reset := parseReset(old.Reset); !reset.IsZero() {
		if !SameResetCycle(old.CycleReset, old.Reset) {
			return nil
		}
		previous, seen = old.CycleRemaining, old.CycleSeen
		if reset.Before(now) {
			end = reset
		}
	}
	if previous <= ExhaustedRemaining {
		return &previous
	}
	if seen == 0 || end.Sub(time.Unix(seen, 0)) > previousReadingAge {
		return nil
	}
	return &previous
}

// unusedCycle reports whether the cycle that ended before w was never used:
// its last reading before the reset still showed full quota. Codex moves
// the reset time of an unused window forward, so after a gap longer than
// the window its reset looks like a recovery.
func unusedCycle(old *store.WindowState) bool {
	return old.Reset != "" && SameResetCycle(old.CycleReset, old.Reset) && roundPercent(old.CycleRemaining) >= 100
}

// renewed reports whether w really recovered since the previous reading:
// its reset time moved to a new window, or it rose by RecoveryJump or more.
// Within a window the notified severity only moves down, so a reading that
// bounces around a threshold notifies once.
func renewed(old *store.WindowState, w quota.Window) bool {
	reset := formatReset(w.Reset)
	if old.Reset != "" && reset != "" && !resetsWithin(old.Reset, reset, alertResetTolerance) {
		return true
	}
	return w.Remaining-old.Remaining >= RecoveryJump
}

// dueReminders returns the ResetNotices keys of the leads in hours that
// are due for the cycle ending at reset, untilReset from now: the reset is
// at most that many hours away and no reminder for the lead was sent in
// this cycle. Leads already passed when first checked are all due at once,
// so a gap in readings sends one reminder for them, not one each.
func dueReminders(ws *store.WindowState, hours []float64, reset string, untilReset time.Duration) []string {
	if untilReset <= 0 {
		return nil
	}
	var keys []string
	for _, h := range hours {
		key := store.ReminderKey(h)
		if untilReset <= time.Duration(h*float64(time.Hour)) && !resetsWithin(ws.ResetNotices[key], reset, alertResetTolerance) {
			keys = append(keys, key)
		}
	}
	return keys
}

// recordReminders marks the leads of r as sent for its cycle. Entries of
// other cycles stay: a reading that reports another cycle by mistake must
// not clear the leads already sent for the actual one.
func recordReminders(ws *store.WindowState, r reminder) {
	if ws.ResetNotices == nil {
		ws.ResetNotices = make(map[string]string, len(r.keys))
	}
	for _, key := range r.keys {
		ws.ResetNotices[key] = r.reset
		delete(ws.UndeliveredReminders, key)
	}
}

// dropPassedReminders forgets what is done of the reminders whose reset has
// passed. alertResetTolerance is left for a reading that reports the same
// reset a little later.
func dropPassedReminders(ws *store.WindowState, now time.Time) {
	maps.DeleteFunc(ws.UndeliveredReminders, func(_ string, d store.TotalReminderDelivery) bool {
		return !parseReset(d.Reset).Add(alertResetTolerance).After(now)
	})
}

// reminderDelivery is what is done of the reminder r. Progress for another
// reset does not count, and a lead that came due since the last try is not
// covered by the earlier ones.
func reminderDelivery(ws *store.WindowState, r reminder) store.Delivery {
	out := store.Delivery{Pushed: true, Queued: true}
	for _, key := range r.keys {
		d := ws.UndeliveredReminders[key]
		same := resetsWithin(d.Reset, r.reset, alertResetTolerance)
		out.Pushed, out.Queued = out.Pushed && same && d.Pushed, out.Queued && same && d.Queued
	}
	return out
}

// noteReminder records what is done of the reminder r for its next try. The
// reset of the first try stays: following a reset that moves a little with
// every reading would carry the progress into another cycle.
func noteReminder(ws *store.WindowState, r reminder, progress store.Delivery) {
	for _, key := range r.keys {
		if progress == (store.Delivery{}) {
			delete(ws.UndeliveredReminders, key)
			continue
		}
		d := store.TotalReminderDelivery{Reset: r.reset, Delivery: progress}
		if first := ws.UndeliveredReminders[key].Reset; resetsWithin(first, r.reset, alertResetTolerance) {
			d.Reset = first
		}
		if ws.UndeliveredReminders == nil {
			ws.UndeliveredReminders = map[string]store.TotalReminderDelivery{}
		}
		ws.UndeliveredReminders[key] = d
	}
}

// thresholdDelivery is what is done of a pending alert of severity to. An
// alert of a lower quota covers it, as it does once delivered: quota that
// moves around a threshold does not notify again.
func thresholdDelivery(ws *store.WindowState, to string) store.Delivery {
	var out store.Delivery
	for key, d := range ws.Undelivered {
		if rank, ok := severityRank[key]; ok && rank >= severityRank[to] {
			out.Pushed, out.Queued = out.Pushed || d.Pushed, out.Queued || d.Queued
		}
	}
	return out
}

// setUndelivered records what is done of the alert of severity of ws.
func setUndelivered(ws *store.WindowState, severity string, d store.Delivery) {
	if d == (store.Delivery{}) {
		delete(ws.Undelivered, severity)
		return
	}
	if ws.Undelivered == nil {
		ws.Undelivered = map[string]store.Delivery{}
	}
	ws.Undelivered[severity] = d
}

// deliver sends msg; progress is that of its earlier tries. An item is done
// with when it was delivered, and when no channel takes it: dropped items
// update the baseline like delivered ones, so setting up a channel or
// selecting a type later does not send old alerts.
func (a *Alerts) deliver(ctx context.Context, msg Message, progress []store.Delivery) Outcome {
	if a.Sender == nil {
		return Outcome{Done: make([]bool, len(msg.Items)), Progress: progress}
	}
	out := SendItems(ctx, a.Sender, msg, progress)
	if out.Sent != nil && a.OnSent != nil {
		a.OnSent(*out.Sent)
	}
	if out.Failed != nil && a.OnError != nil {
		a.OnError(*out.Failed, out.Err)
	}
	return out
}

// ProcessGroup compares g with the stored baseline, sends threshold,
// recovery and reset-reminder notifications, and updates the baseline. A
// window seen for the first time, or marked Rebase, only records its
// baseline.
func (a *Alerts) ProcessGroup(ctx context.Context, st *store.State, g Group, now time.Time) {
	groupState := st.Group(g.Key)
	var changes []change
	var recoveries []recovery
	var reminders []reminder

	for _, w := range g.Windows {
		if math.IsNaN(w.Remaining) || math.IsInf(w.Remaining, 0) {
			// No reading: it must not enter the baseline, which JSON
			// cannot store, or count as the lowest of the cycle.
			continue
		}
		current := a.Severity(w.Remaining)
		exhausted := w.Remaining <= ExhaustedRemaining
		long := !w.Reset.IsZero() && w.Reset.Sub(now) > 24*time.Hour
		old, seen := groupState.Windows[w.ID]
		if old != nil {
			dropPassedReminders(old, now)
		}
		if !seen || old == nil || old.Rebase {
			groupState.Windows[w.ID] = a.newBaseline(w, old, now)
			continue
		}
		if staleReading(old, w, now) {
			continue
		}
		if Bounced(old, w) {
			if bounceAccepted(old, now) {
				// The cycle did not end: start over from its reading without
				// a notification, as after a plan change.
				ws := a.newBaseline(w, old, now)
				ws.EndedReset = ""
				groupState.Windows[w.ID] = ws
			}
			continue
		}
		old.BounceSince, old.BounceReadings = 0, 0
		if long {
			old.Long = true
		}
		sevenDay := SevenDayClass(w, old)
		ended := cycleEnded(old, w, now)
		if ended {
			// A new cycle is notified on its own: its first reading may
			// already be below a threshold the ended cycle was notified
			// for, or below a lower one.
			old.NotifiedSeverity = SeverityNormal
			old.Undelivered = nil
		} else if renewed(old, w) {
			// A later drop notifies again; see the baseline below.
			d := thresholdDelivery(old, current)
			old.Undelivered = nil
			if current != SeverityNormal {
				setUndelivered(old, current, d)
			}
		}
		notified := old.NotifiedSeverity
		if notified == "" {
			notified = SeverityNormal
		}

		switch {
		case severityRank[current] > severityRank[notified]:
			changes = append(changes, change{window: w, to: current})
		case severityRank[notified] > severityRank[current] && renewed(old, w):
			// The baseline follows the recovered quota; otherwise an old
			// exhausted state would suppress alerts in the next cycle.
			old.NotifiedSeverity = current
		}

		if ended {
			if !unusedCycle(old) {
				old.PendingRecovery = &store.PendingRecovery{At: now.Unix(), Previous: endedCycle(old, now), Exhausted: old.Exhausted}
			}
			if old.Reset != "" {
				old.EndedReset = old.Reset
			}
			old.Exhausted = false
		}
		if exhausted {
			old.Exhausted = true
		}
		if p := old.PendingRecovery; p != nil {
			mode := a.Cfg.RecoveryNotify.For(sevenDay)
			switch {
			case now.Sub(time.Unix(p.At, 0)) > pendingRecoveryAge,
				mode == config.RecoveryOff,
				mode == config.RecoveryAfterExhausted && !p.Exhausted:
				old.PendingRecovery = nil
			default:
				recoveries = append(recoveries, recovery{window: w, previous: p.Previous})
			}
		}

		resetValue := formatReset(w.Reset)
		mode := a.Cfg.ResetReminder.For(sevenDay)
		if resetValue != "" && mode != config.ReminderOff &&
			(mode == config.ReminderAll || w.Remaining > math.Max(a.Cfg.CriticalThreshold, ExhaustedRemaining)) {
			if keys := dueReminders(old, a.Cfg.ResetReminderHours.For(sevenDay), resetValue, w.Reset.Sub(now)); len(keys) > 0 {
				reminders = append(reminders, reminder{window: w, reset: resetValue, keys: keys})
			}
		}

		old.Severity = current
		old.Remaining = w.Remaining
		old.Reset = resetValue
		old.LastSeen = now.Unix()
		if !w.Reset.IsZero() && now.Before(w.Reset) {
			old.CycleReset, old.CycleRemaining, old.CycleSeen = resetValue, w.Remaining, now.Unix()
		}
	}

	if len(changes) > 0 {
		progress := make([]store.Delivery, len(changes))
		for i, c := range changes {
			progress[i] = thresholdDelivery(groupState.Windows[c.window.ID], c.to)
		}
		msg := itemMessage(g, changes, func(c change) Item { return g.item(c.to, c.window) },
			func(g Group, changes []change) Message { return a.buildChangeMessage(g, changes, now) })
		out := a.deliver(ctx, msg, progress)
		for i, c := range changes {
			ws := groupState.Windows[c.window.ID]
			if out.Done[i] {
				ws.NotifiedSeverity = c.to
				ws.Undelivered = nil
			} else {
				setUndelivered(ws, c.to, out.Progress[i])
			}
		}
	}
	if len(recoveries) > 0 {
		progress := make([]store.Delivery, len(recoveries))
		for i, r := range recoveries {
			progress[i] = groupState.Windows[r.window.ID].PendingRecovery.Delivery
		}
		msg := itemMessage(g, recoveries, func(r recovery) Item { return g.item(config.TypeRecovery, r.window) },
			func(g Group, recoveries []recovery) Message { return a.buildRecoveryMessage(g, recoveries, now) })
		out := a.deliver(ctx, msg, progress)
		for i, r := range recoveries {
			ws := groupState.Windows[r.window.ID]
			if out.Done[i] {
				ws.PendingRecovery = nil
			} else {
				p := *ws.PendingRecovery
				p.Delivery = out.Progress[i]
				ws.PendingRecovery = &p
			}
		}
	}
	if len(reminders) > 0 {
		progress := make([]store.Delivery, len(reminders))
		for i, r := range reminders {
			progress[i] = reminderDelivery(groupState.Windows[r.window.ID], r)
		}
		msg := itemMessage(g, reminders, func(r reminder) Item { return g.item(config.TypeReminder, r.window) },
			func(g Group, reminders []reminder) Message { return a.buildReminderMessage(g, reminders, now) })
		out := a.deliver(ctx, msg, progress)
		for i, r := range reminders {
			ws := groupState.Windows[r.window.ID]
			if out.Done[i] {
				recordReminders(ws, r)
			} else {
				noteReminder(ws, r, out.Progress[i])
			}
		}
	}
	groupState.Label = g.Label
	groupState.LastSeen = now.Unix()
}

// CooldownMessage is sent once when CPA keeps an account in a cooldown
// although its quota has recovered.
func CooldownMessage(lang string, g Group, until time.Time, loc *time.Location, now time.Time) Message {
	if lang != LangEN {
		// Phoenix style (v0.0.18): single-⚠️ title and the 账号 / 模型 /
		// 5H / 7D / 状态 / 时间 body.
		return Message{
			Kind:  KindCooldown,
			Title: fmt.Sprintf("⚠️ %s 冷却过期提醒", cleanLabel(g.Label)),
			Body:  phoenixBody(g, "额度已恢复，但 CPA 仍冷却到 "+formatResetTime(until.In(displayLoc(loc)))+"，请手动解除冷却", true, now.In(displayLoc(loc))),
			Level: LevelTimeSensitive,
			Label: g.Label,
			Group: g.Key,
		}
	}
	return Message{
		Kind:  KindCooldown,
		Title: T(lang, "cooldown_title", g.Label),
		Body:  T(lang, "cooldown_body", FormatTime(until, loc, lang)),
		Level: LevelTimeSensitive,
		Label: g.Label,
		Group: g.Key,
	}
}

// PlanMessage is sent when the plan of an account changes, such as an
// expired subscription.
func PlanMessage(lang, label, from, to string) Message {
	return Message{
		Kind:  KindPlan,
		Title: T(lang, "plan_title", label, from, to),
		Body:  T(lang, "plan_body"),
		Level: LevelTimeSensitive,
		Label: label,
	}
}

// CircuitMessage is sent once when ignition pauses until the next day.
// summary is the error in one sentence, see failure.Diagnose.
func CircuitMessage(lang string, g Group, until time.Time, summary string, loc *time.Location, now time.Time) Message {
	if lang != LangEN {
		// Phoenix style (v0.0.18): single-⏸️ title and the 账号 / 模型 /
		// 状态 / 时间 body.
		return Message{
			Kind:  KindCircuit,
			Title: fmt.Sprintf("⏸️ %s 点火已暂停", cleanLabel(g.Label)),
			Body:  phoenixBody(g, "点火失败已触发熔断，将暂停到 "+formatResetTime(until.In(displayLoc(loc)))+"："+truncate(summary, 220), false, now.In(displayLoc(loc))),
			Level: LevelTimeSensitive,
			Label: g.Label,
			Group: g.Key,
		}
	}
	return Message{
		Kind:  KindCircuit,
		Title: T(lang, "circuit_title", g.Label),
		Body:  T(lang, "circuit_body", FormatTime(until, loc, lang), truncate(summary, 220)),
		Level: LevelTimeSensitive,
		Label: g.Label,
		Group: g.Key,
	}
}

// StaleQuotaMessage is sent once when the quota data of an account has not
// refreshed for a while, so that a failing quota query is noticed even when
// it is no credential problem. since is the last successful reading.
func StaleQuotaMessage(lang string, g Group, since time.Time, loc *time.Location, now time.Time) Message {
	if lang != LangEN {
		// Phoenix style (v0.0.18): single-⚠️ title and the 账号 / 模型 /
		// 状态 / 时间 body.
		return Message{
			Kind:  KindStale,
			Title: fmt.Sprintf("⚠️ %s 额度数据已过期", cleanLabel(g.Label)),
			Body:  phoenixBody(g, "额度查询连续失败，数据停留在 "+FormatTime(since, loc, lang)+"，请检查账号。", false, now.In(displayLoc(loc))),
			Level: LevelTimeSensitive,
			Label: g.Label,
			Group: g.Key,
		}
	}
	return Message{
		Kind:  KindStale,
		Title: T(lang, "stale_title", g.Label),
		Body:  T(lang, "stale_body", FormatTime(since, loc, lang)),
		Level: LevelTimeSensitive,
		Label: g.Label,
		Group: g.Key,
	}
}

// Problem describes a credential problem for CredentialMessage.
type Problem struct {
	// Kind is KindCredential, KindSuspended or KindRateLimited.
	Kind string
	// Status and Code are the HTTP status and error code, either may be
	// empty; Summary is the error in one sentence.
	Status, Code, Summary string
	// AppealURL is the appeal form of a suspended account, or empty.
	AppealURL string
	// Ignition is true when an ignition found the problem, false for a
	// quota query.
	Ignition bool
	// Until is when ignition resumes after a rate limit.
	Until time.Time
}

// CredentialMessage is sent once when a credential stops working: rejected
// (KindCredential), account disabled by the provider (KindSuspended) or
// rate limited during ignition (KindRateLimited).
func CredentialMessage(lang string, g Group, p Problem, loc *time.Location, now time.Time) Message {
	// The code, summary and appeal link come from the provider's error, or
	// from state saved before they were filtered: credentials are left
	// out, and only an allowlisted appeal form is shown and used as the
	// jump link.
	p.Code, p.Summary = redact.Text(p.Code), redact.Text(p.Summary)
	if p.AppealURL = redact.Text(strings.TrimSpace(p.AppealURL)); !failure.AllowedAppealURL(p.AppealURL) {
		p.AppealURL = ""
	}
	if lang != LangEN {
		// Phoenix style (v0.0.18): single-emoji title and the 账号 / 模型 /
		// 状态 / 时间 body.
		var title, status string
		switch p.Kind {
		case KindSuspended:
			title = fmt.Sprintf("🔴 %s 账号已停用", cleanLabel(g.Label))
			status = "账号已被停用，请检查凭证。"
			if head := joinNonEmpty(" · ", p.Status, p.Code); head != "" {
				status += "（" + head + "）"
			}
			if p.AppealURL != "" {
				status += "申诉：" + p.AppealURL
			}
		case KindRateLimited:
			title = fmt.Sprintf("⏳ %s 被限流", cleanLabel(g.Label))
			status = "被限流，自动点火暂停到 " + formatResetTime(p.Until.In(displayLoc(loc))) + "。"
			if p.Summary != "" {
				status += truncate(p.Summary, 220)
			}
		default:
			title = fmt.Sprintf("🔴 %s 账号异常", cleanLabel(g.Label))
			switch {
			case p.Status != "":
				status = fmt.Sprintf("认证失败（HTTP %s），请检查凭证。", p.Status)
			case p.Summary != "":
				status = p.Summary
			default:
				status = "认证失败，请检查凭证。"
			}
		}
		msg := Message{
			Kind:  p.Kind,
			Title: title,
			Body:  phoenixBody(g, status, false, now.In(displayLoc(loc))),
			Level: LevelTimeSensitive,
			Label: g.Label,
			Group: g.Key,
		}
		if p.Kind == KindSuspended && strings.HasPrefix(p.AppealURL, "https://") {
			msg.JumpURL = p.AppealURL
		}
		return msg
	}
	label := g.Label
	head := joinNonEmpty(" · ", p.Status, p.Code)
	source := T(lang, "source_query")
	if p.Ignition {
		source = T(lang, "source_ignite")
	}
	summary := truncate(p.Summary, 220)
	var title string
	var lines []string
	switch p.Kind {
	case KindSuspended:
		title = T(lang, "suspended_title", label)
		lines = append(lines, joinNonEmpty(" · ", head, T(lang, "suspended_reason")), summary, T(lang, "line_source", source))
		if p.AppealURL != "" {
			lines = append(lines, T(lang, "line_appeal", p.AppealURL))
		}
	case KindRateLimited:
		title = T(lang, "rate_limited_title", label)
		lines = append(lines, joinNonEmpty(" · ", head, summary), T(lang, "rate_limited_until", FormatTime(p.Until, loc, lang)))
	default:
		title = T(lang, "credential_title", label)
		lines = append(lines, joinNonEmpty(" · ", head, summary), T(lang, "line_source", source), T(lang, "credential_fix"))
	}
	msg := Message{
		Kind:  p.Kind,
		Title: title,
		Level: LevelTimeSensitive,
		Label: label,
	}
	for _, line := range lines {
		if line != "" {
			msg.Body = joinNonEmpty("\n", msg.Body, line)
		}
	}
	if p.Kind == KindSuspended && strings.HasPrefix(p.AppealURL, "https://") {
		msg.JumpURL = p.AppealURL
	}
	return msg
}

// CredentialOKMessage is sent when a credential that a CredentialMessage
// reported works again.
func CredentialOKMessage(lang, label string, ignition bool) Message {
	body := T(lang, "credential_ok_query")
	if ignition {
		body = T(lang, "credential_ok_ignite")
	}
	return Message{
		Kind:  KindCredentialOK,
		Title: T(lang, "credential_ok_title", label),
		Body:  body,
		Level: LevelActive,
		Label: label,
	}
}

func joinNonEmpty(sep string, parts ...string) string {
	var kept []string
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, sep)
}
