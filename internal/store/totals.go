package store

import "maps"

// TotalState is the notification baseline of the total of one window over
// several accounts, kept apart from the baselines of the accounts
// (GroupState). See notify.Alerts ProcessTotal.
type TotalState struct {
	// Members are the accounts counted, by quota group key. Another set of
	// members, weight or plan starts a new baseline.
	Members map[string]*TotalMember `json:"members"`
	// Levels are the notice, low and critical thresholds Severity was
	// decided with.
	Levels           [3]float64 `json:"levels"`
	Severity         string     `json:"severity,omitempty"`
	NotifiedSeverity string     `json:"notified_severity,omitempty"`
	Remaining        float64    `json:"remaining"`
	// NotifiedRemaining is the lowest total since the last recovery that
	// NotifiedSeverity covers. Unlike RiseFrom it leaves out a total whose
	// alert is not delivered yet.
	NotifiedRemaining float64 `json:"notified_remaining"`
	// RiseFrom is the lowest total since the last recovery, or since the
	// baseline: a recovery is a rise from it. Lowest is the lowest total
	// since the total last recovered above the critical threshold.
	RiseFrom float64 `json:"rise_from"`
	Lowest   float64 `json:"lowest"`
	// Exhausted is set while every member was seen used up since the last
	// recovery, for the after_exhausted recovery mode.
	Exhausted bool `json:"exhausted,omitempty"`
	// Long is set once a member was seen more than a day before its reset,
	// like WindowState Long.
	Long bool `json:"long,omitempty"`
	// Undelivered is what is done of the threshold alerts delivered only in
	// part.
	Undelivered     TotalAlerts    `json:"undelivered,omitzero"`
	PendingRecovery *TotalRecovery `json:"pending_recovery,omitempty"`
	// RetryAt is when a notification that failed is tried again, in Unix
	// seconds.
	RetryAt int64 `json:"retry_at,omitempty"`
}

// TotalAlerts holds, for each half of a Delivery, the lowest total it has
// an alert about, nil for none below NotifiedRemaining. They are totals
// rather than severities, so that they keep their meaning under other
// thresholds.
type TotalAlerts struct {
	Pushed *TotalAlert `json:"pushed,omitempty"`
	Queued *TotalAlert `json:"queued,omitempty"`
}

// TotalAlert is a total that was notified. Exhausted is set when all its
// members were used up, which Remaining alone does not tell.
type TotalAlert struct {
	Remaining float64 `json:"remaining"`
	Exhausted bool    `json:"exhausted,omitempty"`
}

func (a *TotalAlert) clone() *TotalAlert {
	if a == nil {
		return nil
	}
	out := *a
	return &out
}

// TotalMember is one account of a total.
type TotalMember struct {
	Weight float64 `json:"weight"`
	Plan   string  `json:"plan,omitempty"`
	// Remaining is the last remaining percentage read.
	Remaining float64 `json:"remaining"`
	// ResetNotices are the reset reminders sent for the member, as in
	// WindowState.
	ResetNotices map[string]string `json:"reset_notices,omitempty"`
	// Undelivered holds the reset reminders of the member delivered only in
	// part, by the ReminderKey of the lead.
	Undelivered map[string]TotalReminderDelivery `json:"undelivered,omitempty"`
}

// TotalReminderDelivery is what is done of the reminder before Reset.
type TotalReminderDelivery struct {
	Reset string `json:"reset"`
	Delivery
}

// TotalRecovery is a rise of a total whose notification is not delivered
// yet.
type TotalRecovery struct {
	// At is when the rise was seen, in Unix seconds.
	At int64 `json:"at"`
	// Previous is the lowest total before the rise.
	Previous float64 `json:"previous"`
	// Rose is set for a rise since the last recovery, Exhausted for one
	// after every member was used up.
	Rose      bool `json:"rose,omitempty"`
	Exhausted bool `json:"exhausted,omitempty"`
	// Delivery is what is done of its notification.
	Delivery Delivery `json:"delivery,omitzero"`
}

// Clone returns a copy of t that shares nothing with it.
func (t *TotalState) Clone() *TotalState {
	if t == nil {
		return nil
	}
	out := *t
	out.Undelivered = TotalAlerts{Pushed: t.Undelivered.Pushed.clone(), Queued: t.Undelivered.Queued.clone()}
	out.Members = make(map[string]*TotalMember, len(t.Members))
	for key, m := range t.Members {
		if m != nil {
			member := *m
			member.ResetNotices = maps.Clone(m.ResetNotices)
			member.Undelivered = maps.Clone(m.Undelivered)
			out.Members[key] = &member
		}
	}
	if t.PendingRecovery != nil {
		pending := *t.PendingRecovery
		out.PendingRecovery = &pending
	}
	return &out
}
