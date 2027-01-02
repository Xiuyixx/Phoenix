package engine

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/notify"
	"github.com/Xiuyixx/Phoenix/internal/providers"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
)

// agyResetEnabled reports whether a new Agy Reset global-reset
// announcement may clear CPA's stale cooldown of an Antigravity account
// and ignite it once: ignition and ignition.agy_reset are on, Antigravity
// is monitored, and at least one of its quota groups is selected for
// ignition. The Agy Reset forwarding switch plays no part in it.
func agyResetEnabled(cfg config.Config) bool {
	if !cfg.Ignition.Enabled || !cfg.Ignition.AgyReset || !cfg.Provider("antigravity").Monitor {
		return false
	}
	spec := providers.Lookup("antigravity")
	if spec == nil || spec.Ignition == nil {
		return false
	}
	for _, group := range spec.Ignition.Groups {
		if groupIgnitable(cfg, "antigravity", group) {
			return true
		}
	}
	return false
}

// agyResetFreshness is how old a global-reset announcement may be and
// still start a check of an old cooldown. A delayed notification can
// still be useful; a delayed request less so.
const agyResetFreshness = time.Hour

// agyResetSignal is one completed Antigravity global reset announced by
// Agy Reset. before is the earliest time the record states for the reset
// (its completion, effect or announcement); scope, models, plans and
// windows are the record's scope as written.
type agyResetSignal struct {
	before                 time.Time
	scope                  string
	models, plans, windows []string
}

// resetScopeList reads one list of a record's scope. A list holding
// anything but non-empty strings is no list at all.
func resetScopeList(scope map[string]any, key string) []string {
	values, _ := scope[key].([]any)
	var out []string
	for _, v := range values {
		s, ok := v.(string)
		if key != "modelIds" {
			s = strings.ToLower(strings.TrimSpace(s))
		}
		if !ok || s == "" {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// agySignal reads a record as a global-reset signal. Only a completed
// global reset the site is at least 90% sure of, stated within the last
// hour and with a scope that names its models, plans and windows, can
// authorize a check: the list on the page also shows fulfilled schedules
// and local observations, and neither those nor a name from the feed can
// start a request. The announcement is a reason to check an old
// cooldown once, never evidence that the quota is back; that takes a
// fresh quota reading (staleCooldown).
func agySignal(r notify.ResetRecord, now time.Time) (agyResetSignal, bool) {
	var s agyResetSignal
	confidence, _ := r["confidence"].(float64)
	global := r["resetType"] == "global" || r["resetType"] == "global_and_banked"
	if r["kind"] != "reset_completed" || !global || confidence < .9 || confidence > 1 {
		return s, false
	}
	// Without a stated completion time (common on Agy Reset), the
	// announcement time stands in. It is not published as a reset time.
	for _, field := range []string{"completedAt", "effectiveAt", "announcedAt"} {
		if r[field] == nil {
			continue
		}
		at := quota.ParseTime(r[field])
		if at.IsZero() || at.After(now) {
			return s, false
		}
		if s.before.IsZero() || (field != "announcedAt" && at.Before(s.before)) {
			s.before = at
		}
	}
	if s.before.IsZero() || now.Sub(s.before) > agyResetFreshness {
		return s, false
	}
	scope, _ := r["scope"].(map[string]any)
	s.scope, _ = scope["modelScope"].(string)
	switch s.scope {
	case "gemini", "third_party", "all_models":
	case "named":
		s.models = resetScopeList(scope, "modelIds")
		if len(s.models) == 0 {
			return s, false
		}
	default:
		return s, false
	}
	s.plans, s.windows = resetScopeList(scope, "plans"), resetScopeList(scope, "windows")
	for _, w := range s.windows {
		if w != "weekly" && w != "five_hour" && w != "unknown" && w != "all" {
			return s, false
		}
	}
	return s, len(s.plans) != 0 && len(s.windows) != 0
}

// newAgyResets claims the global-reset announcements among records that
// have not been claimed before, and returns the ones to act on. It runs
// on the loop, independently of whether the announcements are forwarded
// as notifications. The first successful read only records the baseline:
// announcements from before it are claimed without being acted on, so
// turning the switch on replays nothing. The batch is saved to
// state.json before even its first cooldown is cleared: losing one check
// on a crash is preferable to clearing and igniting twice, and a restart
// does not act on a claimed announcement again. When the claim cannot be
// saved, nothing is acted on.
func (e *Engine) newAgyResets(records []notify.ResetRecord, now time.Time) []agyResetSignal {
	if e.state == nil {
		return nil
	}
	st := e.state.AgyIgnition
	if st == nil || st.After.IsZero() {
		st = &store.AgyIgnitionState{After: now.UTC()}
		e.state.AgyIgnition = st
		e.dirty = true
	}
	// Only append to Seen. The old slice length still describes the state
	// before this batch if saving it fails.
	previous := *st
	var out []agyResetSignal
	for _, r := range records {
		s, ok := agySignal(r, now)
		if !ok {
			continue
		}
		id, _ := r["signalId"].(string)
		if id == "" {
			id = notify.RecordKey(r)
		}
		if len(id) > 256 || slices.Contains(st.Seen, id) {
			continue
		}
		st.Seen = append(st.Seen, id)
		e.dirty = true
		if s.before.After(st.After) {
			out = append(out, s)
		}
	}
	// A newer announcement can precede a delayed one about another pool.
	// Only advance the cutoff when dropping IDs, to prevent replay.
	if len(st.Seen) > 100 {
		if now.After(st.After) {
			st.After = now.UTC()
		}
		st.Seen = slices.Clone(st.Seen[len(st.Seen)-100:])
	}
	if len(out) > 0 {
		if err := e.saveStateErr(); err != nil {
			*st = previous
			e.logf("warn", "无法保存 Agy Reset 全局重置记录，跳过本次清冷却与点火：%v", err)
			return nil
		}
	}
	return out
}

// unrestrictedReset reports whether a scope list restricts nothing: it
// names all, or the site does not know.
func unrestrictedReset(values []string) bool {
	return slices.Contains(values, "all") || len(values) == 1 && values[0] == "unknown"
}

// scopeGroup reports whether the quota group with this source label is
// in the announcement's model scope.
func (s agyResetSignal) scopeGroup(sourceLabel string) bool {
	label := strings.ToLower(sourceLabel)
	switch s.scope {
	case "gemini":
		return strings.Contains(label, "gemini")
	case "third_party":
		return strings.Contains(label, "claude") || strings.Contains(label, "gpt")
	case "named":
		spec := providers.Lookup("antigravity")
		for _, model := range s.models {
			if spec != nil && spec.Ignition != nil && spec.Ignition.InGroup != nil &&
				spec.Ignition.InGroup(sourceLabel, model) {
				return true
			}
		}
		return false
	case "all_models":
		return true
	}
	return false
}

// planApplies reports whether the announcement's plan scope covers the
// account. An explicit restriction still applies when the site states
// one; an account whose plan is not known does not match it.
func (s agyResetSignal) planApplies(rawPlan string) bool {
	if unrestrictedReset(s.plans) {
		return true
	}
	plan := strings.ToLower(providers.PlanOf("antigravity", rawPlan).Name)
	return plan != "" && plan != "unknown" && slices.Contains(s.plans, plan)
}

// agyResetTarget picks the newest signal and the ignition target of one
// account that may be acted on now. CPA cools a credential down as a
// whole, not per model, so the account is the unit: the target is one
// ignitable quota group of the account inside the announcement's scope,
// and its fresh quota reading must prove the cooldown stale
// (staleCooldown: no window used up in a reading at most freshQuotaAge
// old). A group without such a reading, or with a window still used up,
// is left alone however sure the announcement is. A configured ignition
// model narrows the announcement the same way it narrows the ignition:
// outside the scope, or of another pool, nothing is cleared.
func (e *Engine) agyResetTarget(cfg config.Config, cred *Cred, signals []agyResetSignal, now time.Time) (target, bool) {
	e.mu.Lock()
	rawPlan := e.plans[cred.AuthIndex]
	e.mu.Unlock()
	var best target
	var bestBefore time.Time
	for _, s := range signals {
		if now.Before(s.before) || now.Sub(s.before) > agyResetFreshness {
			continue
		}
		if !s.planApplies(rawPlan) {
			continue
		}
		var candidates []target
		for _, t := range e.collectTargets(cfg) {
			if t.group.Provider != "antigravity" || t.group.AuthIndex != cred.AuthIndex {
				continue
			}
			if !s.scopeGroup(t.group.SourceLabel) {
				continue
			}
			if override := configuredModel(cfg, t.group.Provider, t.group.SourceLabel); override != "" {
				if s.scope == "named" && !slices.ContainsFunc(s.models, func(m string) bool {
					return strings.EqualFold(m, override)
				}) {
					continue
				}
				if providers.CheckGroup(providers.Lookup(t.group.Provider), t.group.SourceLabel, override) != nil {
					continue
				}
			}
			group := t.group
			if !staleCooldown(cred, []*GroupView{&group}, now) {
				continue
			}
			candidates = append(candidates, t)
		}
		if len(candidates) == 0 {
			continue
		}
		// The Gemini group first: it is the one ignited by default, and
		// the larger pool when both are selected.
		sort.SliceStable(candidates, func(i, j int) bool {
			return strings.Contains(strings.ToLower(candidates[i].group.SourceLabel), "gemini") &&
				!strings.Contains(strings.ToLower(candidates[j].group.SourceLabel), "gemini")
		})
		if bestBefore.IsZero() || s.before.After(bestBefore) {
			best, bestBefore = candidates[0], s.before
		}
	}
	return best, !bestBefore.IsZero()
}

// igniteAgyResets clears CPA's stale cooldown of every Antigravity
// account a claimed announcement applies to and ignites it once. It runs
// after the round's quota readings are in, before the scheduled
// ignitions, and outside the ignition hours and slots: the point is to
// start the window the global reset made available again. Starting a
// new account is limited to the first minute, so a round with many
// accounts does not hold the loop; an ignition already started runs
// with its usual timeouts.
func (e *Engine) igniteAgyResets(ctx context.Context, cfg config.Config, signals []agyResetSignal) {
	if len(signals) == 0 || !agyResetEnabled(cfg) || ctx.Err() != nil || e.stopping() {
		return
	}
	e.mu.Lock()
	var indexes []string
	for _, cred := range e.creds {
		if cred.Provider == "antigravity" {
			indexes = append(indexes, cred.AuthIndex)
		}
	}
	e.mu.Unlock()
	sort.Strings(indexes)
	startBefore := e.now().Add(time.Minute)
	var matched, cleared int
	defer func() {
		e.logf("info", "Agy Reset：%d 条全局重置公告，匹配 %d 个账号，清除 %d 个旧冷却", len(signals), matched, cleared)
	}()
	for _, index := range indexes {
		if ctx.Err() != nil || e.stopping() {
			return
		}
		if !e.now().Before(startBefore) {
			e.logf("warn", "本轮全局重置清冷却与点火已用时一分钟，跳过余下账号")
			return
		}
		m, c := e.tryAgyReset(ctx, index, signals)
		if m {
			matched++
		}
		if c {
			cleared++
		}
	}
}

// tryAgyReset acts on one account: it re-reads the settings, the
// credential and its quota groups as they are now, clears CPA's cooldown
// through the host callback, and ignites the account once. It reports
// whether an announcement matched the account and whether the cooldown
// was cleared. A failure to clear clears nothing and ignites nothing; a
// failure to ignite is recorded by igniteTarget without a retry, so the
// announcement is spent either way, as claimed.
func (e *Engine) tryAgyReset(ctx context.Context, authIndex string, signals []agyResetSignal) (matched, cleared bool) {
	cfg := e.config()
	if !agyResetEnabled(cfg) || ctx.Err() != nil || e.stopping() {
		return false, false
	}
	e.mu.Lock()
	cred := e.creds[authIndex]
	e.mu.Unlock()
	if cred == nil || cred.Provider != "antigravity" || cred.Disabled || e.credentialBlocked(authIndex) {
		return false, false
	}
	t, ok := e.agyResetTarget(cfg, cred, signals, e.now())
	if !ok {
		return false, false
	}
	if err := e.resetCooldown(authIndex); err != nil {
		e.logf("warn", "全局重置后清除 CPA 冷却失败，未点火：%s：%v", t.group.Label, err)
		e.addEventDetail("warn", "ignite_failed", t.group.Key, t.group.Label,
			fmt.Sprintf("全局重置后清除 CPA 冷却失败，未点火：%v", err),
			fmt.Sprintf("%s 全局重置后清除 CPA 冷却失败，未点火：%v", t.group.Label, err),
			map[string]string{"agy_reset": "1", "error": err.Error()})
		return true, false
	}
	// The local copy too, so the page and the next check see the account
	// as usable again before the next credential list is read.
	e.mu.Lock()
	if live := e.creds[authIndex]; live != nil {
		live.CooldownUntil = time.Time{}
	}
	e.mu.Unlock()
	e.logf("info", "全局重置后已清除 CPA 旧冷却，点火一次：%s", t.group.Label)
	t.agyReset = true
	_ = e.igniteTarget(ctx, cfg, t, false)
	e.saveState()
	return true, true
}
