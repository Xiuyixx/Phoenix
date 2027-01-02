package engine

import (
	"context"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/notify"
	"github.com/Xiuyixx/Phoenix/internal/providers"
	"github.com/Xiuyixx/Phoenix/internal/quota"
)

// totalAbsentGrace is how long an account CPA no longer lists still counts
// as missing from its totals, as the accounts of a plugin that is being
// reloaded are. After it the account counts as removed and the total
// rebases on the remaining accounts without a notification. An account CPA
// still lists but that is disabled or not monitored is removed at once.
const totalAbsentGrace = 30 * time.Minute

// quotaTotal is one window of a quota group, by provider, source label and
// window ID as in list_quotas and the chart, with the accounts that have it.
type quotaTotal struct {
	provider, label, window string
	// rawKeys are the quota group keys without the provider and the auth
	// index.
	rawKeys map[string]bool
	pins    map[string]bool
	members []notify.TotalMember
	// missing is set while an account that has the window, or may have it,
	// shows none; stale while the reading of one that shows it does not
	// hold.
	missing, stale bool
}

// pairedWindows reports whether a and b are the 5-hour and 7-day windows
// of one quota group, which limit the same requests.
func pairedWindows(a, b quota.Window) bool {
	ka, kb := quota.Kind(a), quota.Kind(b)
	return ka == quota.KindFiveHour && kb == quota.KindSevenDay ||
		ka == quota.KindSevenDay && kb == quota.KindFiveHour
}

// totalKey is the key of a total in store.State Totals.
func totalKey(provider, label, window string) string {
	return config.GroupID(provider, label) + "|" + window
}

// processTotals runs the alerts on the total of every window that several
// accounts of a provider have (notify.Alerts ProcessTotal). It runs on the
// loop, after the readings of a pass.
//
// A total is processed only while every account of it has a reading that
// holds. Otherwise its baseline stays as it is, and the total is compared
// with it once the last reading is back. The baseline of a window that only
// one account has, or none, is dropped: that account's notifications stand
// for the total as well (notify.ScopeBoth).
func (e *Engine) processTotals(ctx context.Context, cfg config.Config, now time.Time) {
	if e.alerts == nil || e.state == nil || ctx.Err() != nil {
		return
	}
	e.mu.Lock()
	if !e.credsListed {
		e.mu.Unlock()
		return
	}
	totals := e.quotaTotalsLocked(cfg, now, "")
	e.mu.Unlock()
	keys := make([]string, 0, len(totals))
	for key := range totals {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		t := totals[key]
		if !t.missing && len(t.pins) < 2 {
			if _, ok := e.state.Totals[key]; ok {
				delete(e.state.Totals, key)
				e.dirty = true
			}
			continue
		}
		if t.missing || t.stale {
			continue
		}
		before := e.state.Totals[key].Clone()
		tried := e.alerts.ProcessTotal(ctx, e.state, notify.Total{
			Key: key, Provider: t.provider, Group: t.label, WindowID: t.window, Members: t.members,
		}, now)
		if !reflect.DeepEqual(before, e.state.Totals[key]) {
			e.dirty = true
		}
		if tried {
			// What was delivered is not repeated after a crash later in
			// the pass, which an ignition can hold for minutes.
			e.saveState()
		}
	}
}

// singleQuotaWindow reports whether the quota group groupKey is of the only
// account that has its window windowID, so that the account is the total.
// It is false while another account that has the window, or may have it,
// shows none. It runs on the loop, without mu.
func (e *Engine) singleQuotaWindow(groupKey, windowID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	g := e.groups[groupKey]
	if g == nil || e.state == nil || !e.credsListed {
		return false
	}
	key := totalKey(g.Provider, g.SourceLabel, windowID)
	t := e.quotaTotalsLocked(e.cfg, e.now(), key)[key]
	return t != nil && !t.missing && len(t.pins) == 1 && t.pins[g.AuthIndex]
}

// quotaTotalsLocked returns the totals of the accounts cfg monitors and of
// the stored baselines by key, only the one of key only when it is not
// empty. The caller holds mu and runs on the loop, which owns e.state.
func (e *Engine) quotaTotalsLocked(cfg config.Config, now time.Time, only string) map[string]*quotaTotal {
	creds := make([]*Cred, 0, len(e.creds))
	for _, cred := range e.creds {
		if cfg.Provider(cred.Provider).Monitor {
			creds = append(creds, cred)
		}
	}
	totals := map[string]*quotaTotal{}
	groups := make([]*GroupView, 0, len(e.groups))
	for _, g := range e.groups {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Key < groups[j].Key })
	for _, g := range groups {
		cred := e.creds[g.AuthIndex]
		if cred == nil || !slices.Contains(creds, cred) {
			continue
		}
		for _, w := range g.Windows {
			key := totalKey(g.Provider, g.SourceLabel, w.ID)
			if only != "" && key != only {
				continue
			}
			t := totals[key]
			if t == nil {
				t = &quotaTotal{provider: g.Provider, label: g.SourceLabel, window: w.ID, rawKeys: map[string]bool{}, pins: map[string]bool{}}
				totals[key] = t
			}
			t.rawKeys[strings.TrimPrefix(g.Key, g.Provider+":"+g.AuthIndex+":")] = true
			t.pins[g.AuthIndex] = true
			t.stale = t.stale || !e.readingHoldsLocked(cfg, cred, g, w, now)
			plan := providers.PlanOf(cred.Provider, e.plans[cred.AuthIndex])
			weight := cfg.AccountWeights[cred.Name]
			if !(weight > 0) {
				weight = plan.Weight
			}
			if !(weight > 0) {
				weight = 1
			}
			member := notify.TotalMember{Key: g.Key, Weight: weight, Plan: plan.Name, Window: w.Window}
			if w.Remaining <= notify.ExhaustedRemaining {
				// The other of the 5-hour/7-day pair applies together with
				// a used-up window: the account recovers at the later
				// reset of the two (notify recoverySteps).
				for _, other := range g.Windows {
					if other.ID != w.ID && pairedWindows(w.Window, other.Window) {
						member.Limits = append(member.Limits, other.Window)
					}
				}
			}
			t.members = append(t.members, member)
		}
	}
	for key, stored := range e.state.Totals {
		if only != "" && key != only {
			continue
		}
		t := totals[key]
		if t == nil {
			provider, rest, _ := strings.Cut(key, "|")
			cut := max(strings.LastIndex(rest, "|"), 0)
			t = &quotaTotal{provider: provider, label: rest[:cut], window: strings.TrimPrefix(rest[cut:], "|"), rawKeys: map[string]bool{}, pins: map[string]bool{}}
			totals[key] = t
		}
		if stored == nil {
			continue
		}
		for member := range stored.Members {
			pin := groupAuthIndex(member)
			t.rawKeys[strings.TrimPrefix(member, t.provider+":"+pin+":")] = true
			if since, absent := e.state.AbsentSince[pin]; absent && e.creds[pin] == nil && now.Sub(time.Unix(since, 0)) < totalAbsentGrace {
				t.missing = true
			}
		}
	}
	for _, t := range totals {
		for _, cred := range creds {
			if cred.Provider == t.provider && !t.pins[cred.AuthIndex] && len(t.rawKeys) > 0 && e.windowMissingLocked(cred, t.rawKeys, t.window) {
				t.missing = true
			}
		}
	}
	return totals
}

// readingHoldsLocked reports whether the reading w of a window of cred still
// tells its quota. It does not once its reset has passed, while it is one
// of a cycle that ended (notify.Bounced), or while the window's own
// baseline is to start over. A reading holds for three polls, at least 15
// minutes, and for half a poll once the last query of the account failed,
// as a passive reading may have come since.
func (e *Engine) readingHoldsLocked(cfg config.Config, cred *Cred, g *GroupView, w WindowView, now time.Time) bool {
	if math.IsNaN(w.Remaining) || math.IsInf(w.Remaining, 0) || !w.Reset.IsZero() && !now.Before(w.Reset) {
		return false
	}
	if stored := e.state.Groups[g.Key]; stored != nil {
		if ws := stored.Windows[w.ID]; ws != nil && (ws.Rebase || notify.Bounced(ws, w.Window)) {
			return false
		}
	}
	age := now.Sub(w.ReadAt)
	if e.pollErrs[cred.AuthIndex] != "" {
		return age < cfg.PollInterval()/2
	}
	return age <= max(15*time.Minute, 3*cfg.PollInterval())
}

// windowMissingLocked reports whether cred, which shows no window id in the
// quota groups rawKeys, has the window all the same or may have it: its last
// reading had it, or the account was never read.
func (e *Engine) windowMissingLocked(cred *Cred, rawKeys map[string]bool, id string) bool {
	read := false
	for key, g := range e.state.Groups {
		if g == nil || groupAuthIndex(key) != cred.AuthIndex {
			continue
		}
		read = read || len(g.Windows) > 0 || g.ActiveWindows != nil
		if !rawKeys[strings.TrimPrefix(key, cred.Provider+":"+cred.AuthIndex+":")] {
			continue
		}
		if g.ActiveWindows != nil {
			if slices.Contains(g.ActiveWindows, id) {
				return true
			}
		} else if g.Windows[id] != nil {
			return true
		}
	}
	return !read
}
