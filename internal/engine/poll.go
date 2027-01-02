package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/notify"
	"github.com/Xiuyixx/Phoenix/internal/providers"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// Cred is one monitored credential.
type Cred struct {
	ID        string `json:"id"`
	AuthIndex string `json:"auth_index"`
	Name      string `json:"name"`
	Provider  string `json:"provider"`
	// HostProvider is the provider name CPA reports, which can be an alias
	// of Provider, such as "kimi-ai" for "kimi".
	HostProvider string `json:"host_provider,omitempty"`
	Email        string `json:"email,omitempty"`
	Disabled     bool   `json:"disabled"`
	Unavailable  bool   `json:"unavailable"`
	// CooldownUntil is when CPA lets the credential serve requests again,
	// or zero when it is not cooling down.
	CooldownUntil time.Time `json:"cooldown_until,omitempty"`
	// Note is the credential note set in CPA. Its first line names the
	// account.
	Note string `json:"note,omitempty"`
	// Suffix tells accounts apart: "#" and the account name, such as
	// "#主力号", or the full email of an unnamed account, such as
	// "#user@example.com".
	Suffix string `json:"suffix,omitempty"`
}

// WindowView is a quota window with its origin.
type WindowView struct {
	quota.Window
	Source quota.Source
	// ObservedAt is when the reading was applied.
	ObservedAt time.Time
	// ReadAt is when the provider produced the reading; see applyGroups.
	ReadAt time.Time
}

// GroupView is the current state of one quota group.
type GroupView struct {
	Key         string
	Provider    string
	AuthIndex   string
	SourceLabel string
	Label       string
	Windows     []WindowView
	// rolling and startKnown copy the ignition observation for model-safe reads.
	rolling    bool
	startKnown bool
}

func (g *GroupView) windows() []quota.Window {
	out := make([]quota.Window, 0, len(g.Windows))
	for _, w := range g.Windows {
		out = append(out, w.Window)
	}
	return out
}

func (g *GroupView) fiveHour() (WindowView, bool) {
	for _, w := range g.Windows {
		if quota.IsFiveHour(w.Window) {
			return w, true
		}
	}
	return WindowView{}, false
}

// notifyGroup builds the notify.Group for a quota group, carrying the
// account email for the Phoenix notification body (账号 line).
func notifyGroup(cred *Cred, g *GroupView) notify.Group {
	group := notify.Group{Key: g.Key, Label: g.Label, Provider: g.Provider, SourceLabel: g.SourceLabel, Windows: g.windows()}
	if cred != nil {
		group.Account = cred.Email
	}
	return group
}

type usageEvent struct {
	provider  string
	authIndex string
	header    http.Header
	at        time.Time
	// failed carries a failed upstream request: only a Codex 429 with a
	// usage_limit_reached body can trigger an automatic reset.
	failed bool
	status int
	body   string
	authID string
}

type sampleMark struct {
	at        time.Time
	remaining float64
	reset     int64
}

// ObserveUsage receives a usage record from usage.handle. It only parses the
// record and queues it, so the host call returns immediately. A failed
// Codex request is queued too, without headers: a 429 with a
// usage_limit_reached body is the automatic-reset trigger. Anything else
// failed is dropped here; quota state only learns from successful reads.
func (e *Engine) ObserveUsage(record pluginapi.UsageRecord) {
	p := providers.Lookup(record.Provider)
	if p == nil {
		return
	}
	authIndex := strings.TrimSpace(record.AuthIndex)
	if authIndex == "" {
		authIndex = strings.TrimSpace(record.AuthID)
	}
	if authIndex == "" {
		return
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = e.now()
	}
	if record.Failed {
		if p.ID != "codex" || record.Failure.StatusCode != http.StatusTooManyRequests ||
			!strings.Contains(strings.ToLower(record.Failure.Body), "usage_limit_reached") {
			return
		}
		select {
		case e.usageCh <- usageEvent{provider: p.ID, authIndex: authIndex, authID: strings.TrimSpace(record.AuthID), failed: true, status: record.Failure.StatusCode, body: record.Failure.Body, at: at}:
		default:
			// The loop is busy; dropping one failed record is harmless:
			// the next 429 or the next poll retries the reset.
		}
		return
	}
	if p.Headers == nil || len(record.ResponseHeaders) == 0 {
		return
	}
	select {
	case e.usageCh <- usageEvent{provider: p.ID, authIndex: authIndex, header: record.ResponseHeaders, at: at}:
	default:
		// The loop is busy; dropping one passive sample is harmless.
	}
}

func (e *Engine) drainUsage(ctx context.Context) {
	for {
		select {
		case ev := <-e.usageCh:
			e.applyUsage(ctx, ev)
		default:
			return
		}
	}
}

func (e *Engine) applyUsage(ctx context.Context, ev usageEvent) {
	now := e.now()
	if ev.failed {
		e.maybeAutoReset(ev)
		return
	}
	// Relative reset times count from the request, not from when the usage
	// record is processed; a long request delivers its record late.
	groups := providers.Lookup(ev.provider).Headers(ev.header, ev.at)
	if len(groups) == 0 {
		return
	}
	e.mu.Lock()
	cred := e.creds[ev.authIndex]
	e.mu.Unlock()
	if cred == nil || cred.Provider != ev.provider {
		return
	}
	cfg := e.config()
	if !cfg.Provider(cred.Provider).Monitor {
		return
	}
	readAt := ev.at
	if readAt.IsZero() {
		readAt = now
	}
	e.passiveAt[ev.authIndex] = now
	e.notePassiveFable(cred, groups)
	e.applyGroups(ctx, cfg, cred, groups, quota.SourcePassive, now, readAt, true)
}

// notePassiveFable logs the first passive Fable window seen for a credential
// in this process. Regular Claude requests do not carry the 7d_oi headers;
// the log line shows whether a Fable request does.
func (e *Engine) notePassiveFable(cred *Cred, groups []quota.RawGroup) {
	for _, g := range groups {
		if g.Key != providers.FableGroupKey || e.fableSeen[cred.AuthIndex] {
			continue
		}
		if e.fableSeen == nil {
			e.fableSeen = map[string]bool{}
		}
		e.fableSeen[cred.AuthIndex] = true
		w := g.Windows[0]
		e.logf("info", "首次从响应头读到 Fable 额度：%s，剩余 %.1f%%，重置 %s",
			labelFor(providers.Title(cred.Provider), cred), w.Remaining, w.Reset.Format(time.RFC3339))
	}
}

var emailPattern = regexp.MustCompile(`([A-Za-z0-9._%+]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,})`)

func credentialEmail(entry pluginapi.HostAuthFileEntry) string {
	for _, value := range []string{entry.Email, entry.Account} {
		if strings.Contains(value, "@") {
			return strings.TrimSpace(value)
		}
	}
	if match := emailPattern.FindString(entry.Name); match != "" {
		return match
	}
	return ""
}

func emailSuffix(email string, ordinal int) string {
	if strings.TrimSpace(email) != "" {
		return "#" + email
	}
	return "#" + strconv.Itoa(ordinal)
}

// maxNameRunes is the longest account name; a longer one is cut and ends
// with "…".
const maxNameRunes = 20

// accountName returns the account name in a CPA credential note: its first
// line, cut to maxNameRunes characters.
func accountName(note string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(note), "\n")
	runes := []rune(strings.TrimSpace(line))
	if len(runes) > maxNameRunes {
		return string(runes[:maxNameRunes]) + "…"
	}
	return string(runes)
}

// loadCreds reads the credential list and assigns account suffixes. A named
// account gets "#" and its name. An unnamed account gets the full email,
// unless it is the only monitored credential of its provider. A named account
// whose suffix equals that of another account of its provider, such as two
// accounts with the same name, also gets the full email.
func (e *Engine) loadCreds(cfg config.Config) ([]*Cred, error) {
	entries, err := e.host.AuthList()
	if err != nil {
		return nil, err
	}
	var creds []*Cred
	counts := map[string]int{}
	for _, entry := range entries {
		hostProvider := strings.ToLower(strings.TrimSpace(entry.Provider))
		if hostProvider == "" {
			hostProvider = strings.ToLower(strings.TrimSpace(entry.Type))
		}
		p := providers.Lookup(hostProvider)
		if p == nil || entry.Disabled || strings.TrimSpace(entry.AuthIndex) == "" {
			continue
		}
		provider := p.ID
		if !cfg.Provider(provider).Monitor {
			continue
		}
		creds = append(creds, &Cred{
			ID:           entry.ID,
			AuthIndex:    entry.AuthIndex,
			Name:         entry.Name,
			Provider:     provider,
			HostProvider: hostProvider,
			Email:        credentialEmail(entry),
			Note:         entry.Note,
			Unavailable:  entry.Unavailable,
		})
		if entry.Unavailable {
			creds[len(creds)-1].CooldownUntil = entry.NextRetryAfter
		}
		counts[provider]++
	}
	ordinals := map[string]int{}
	emailSuffixes := make([]string, len(creds))
	taken := map[[2]string]int{}
	for i, cred := range creds {
		ordinals[cred.Provider]++
		if counts[cred.Provider] > 1 {
			emailSuffixes[i] = emailSuffix(cred.Email, ordinals[cred.Provider])
		}
		cred.Suffix = emailSuffixes[i]
		if name := accountName(cred.Note); name != "" {
			cred.Suffix = "#" + name
		}
		taken[[2]string{cred.Provider, cred.Suffix}]++
	}
	for i, cred := range creds {
		if accountName(cred.Note) != "" && taken[[2]string{cred.Provider, cred.Suffix}] > 1 {
			cred.Suffix += emailSuffixes[i]
		}
	}
	byIndex := make(map[string]*Cred, len(creds))
	for _, cred := range creds {
		byIndex[cred.AuthIndex] = cred
	}
	// 缺席只看原始列表：停用的凭证、未监控的服务仍在列表中，不算删除。
	present := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.AuthIndex) != "" {
			present[entry.AuthIndex] = true
		}
	}
	e.mu.Lock()
	e.retireAbsent(present)
	e.credsListed = true
	e.creds = byIndex
	for key, group := range e.groups {
		cred, ok := byIndex[group.AuthIndex]
		if !ok || cred.Provider != group.Provider {
			delete(e.groups, key)
			continue
		}
		group.Label = labelFor(group.SourceLabel, cred)
	}
	e.mu.Unlock()
	return creds, nil
}

// shouldSkipActive reports whether the active query of cred can be skipped at
// slot because a passive update arrived shortly before it. Skipping stops
// after PassiveSkipMaxMinutes so that windows without passive data, such as
// Claude's Fable window, still refresh. Providers without quota in their
// response headers are never skipped.
func (e *Engine) shouldSkipActive(cfg config.Config, cred *Cred, slot, now time.Time) bool {
	if p := providers.Lookup(cred.Provider); p == nil || p.Headers == nil || cfg.PassiveSkipSeconds <= 0 {
		return false
	}
	passive, ok := e.passiveAt[cred.AuthIndex]
	if !ok || slot.Sub(passive) > time.Duration(cfg.PassiveSkipSeconds)*time.Second {
		return false
	}
	active, ok := e.activeAt[cred.AuthIndex]
	if !ok || now.Sub(active) >= time.Duration(cfg.PassiveSkipMaxMinutes)*time.Minute {
		return false
	}
	return true
}

// poll runs one round of active queries. slot is the aligned time this round
// belongs to. onlyAuth limits the round to one credential. force disables the
// passive skip rule, for the manual refresh button.
func (e *Engine) poll(ctx context.Context, cfg config.Config, slot time.Time, onlyAuth string, force bool) {
	start := e.now()
	creds, err := e.loadCreds(cfg)
	if err != nil {
		e.mu.Lock()
		e.pollErrs = map[string]string{"": "读取凭证列表失败：" + err.Error()}
		e.mu.Unlock()
		e.logf("warn", "读取凭证列表失败：%v", err)
		return
	}
	errs := map[string]string{}
	for _, cred := range creds {
		if ctx.Err() != nil {
			return
		}
		if onlyAuth != "" && cred.AuthIndex != onlyAuth {
			continue
		}
		now := e.now()
		if !force && e.shouldSkipActive(cfg, cred, slot, now) {
			continue
		}
		if err := e.refreshCred(ctx, cfg, cred); err != nil {
			errs[cred.AuthIndex] = err.Error()
			e.logf("warn", "额度刷新失败：%s：%v", labelFor(providers.Title(cred.Provider), cred), err)
		}
	}
	e.mu.Lock()
	if onlyAuth == "" {
		e.pollErrs = errs
		e.lastPoll = e.now()
	} else {
		delete(e.pollErrs, onlyAuth)
		for key, value := range errs {
			e.pollErrs[key] = value
		}
	}
	e.mu.Unlock()
	// 状态文件只在状态真的变化时重写：各步自己标记 dirty，一轮全部查询
	// 失败或没有账号时不重写相同内容。
	e.checkCooldowns(ctx, cfg)
	e.checkStaleQuotas(ctx, cfg)
	e.flushCredentialNotices(ctx, start)
}

// checkStaleQuotas sends one notification per account whose quota data has
// not refreshed for staleQuotaAge, and records an event. A fresh reading
// clears the record, so a later stale episode notifies again. An account
// with a credential problem already has its own notification, and one that
// never reported quota yet is skipped.
func (e *Engine) checkStaleQuotas(ctx context.Context, cfg config.Config) {
	if e.state == nil {
		return
	}
	now := e.now()
	type stale struct {
		cred     *Cred
		label    string
		group    *GroupView
		lastSeen time.Time
	}
	var found []stale
	e.mu.Lock()
	for _, cred := range e.creds {
		if st := e.state.Credentials[cred.AuthIndex]; st != nil && (st.Reason != "" || st.QueryReason != "") {
			continue
		}
		var newest int64
		var newestGroup *GroupView
		for _, g := range e.groups {
			if g.AuthIndex != cred.AuthIndex {
				continue
			}
			if st := e.state.Groups[g.Key]; st != nil && st.LastSeen > newest {
				newest = st.LastSeen
				newestGroup = g
			}
		}
		if newest == 0 || now.Sub(time.Unix(newest, 0)) <= staleQuotaAge {
			continue
		}
		if e.state.StaleNotices[cred.AuthIndex] == newest {
			continue
		}
		found = append(found, stale{cred: cred, label: labelFor(providers.Title(cred.Provider), cred), group: newestGroup, lastSeen: time.Unix(newest, 0)})
	}
	e.mu.Unlock()
	for _, s := range found {
		group := notify.Group{Key: "", Label: s.label, Provider: s.cred.Provider, Account: s.cred.Email}
		if s.group != nil {
			group = notifyGroup(s.cred, s.group)
		}
		msg := notify.StaleQuotaMessage(e.language(), group, s.lastSeen, cfg.Location(), now)
		e.addEventDetail("warn", "quota_stale", group.Key, s.label,
			fmt.Sprintf("额度数据已过期，上次刷新 %s", s.lastSeen.In(cfg.Location()).Format("01/02 15:04")), msg.Title,
			map[string]string{"last_seen": eventTime(s.lastSeen)})
		if e.alerts == nil || e.alerts.Sender == nil {
			continue
		}
		switch err := e.alerts.Sender.Send(ctx, msg); {
		case errors.Is(err, notify.ErrNotConfigured):
			// Notifications are off.
		case err != nil:
			e.notifyFailed("", msg, err)
		default:
			e.state.StaleNotice(s.cred.AuthIndex, s.lastSeen.Unix())
			e.dirty = true
			e.notified("", msg)
		}
	}
}

// refreshCred runs the active query of one credential.
func (e *Engine) refreshCred(ctx context.Context, cfg config.Config, cred *Cred) error {
	return e.queryCred(ctx, cfg, cred, true)
}

// queryCred runs the active query of one credential. Without track, the
// result does not change the credential state: no new or ended credential
// problem, event or notification.
func (e *Engine) queryCred(ctx context.Context, cfg config.Config, cred *Cred, track bool) error {
	raw, err := e.host.AuthGet(cred.AuthIndex)
	if err != nil {
		return fmt.Errorf("读取凭证文件失败：%w", err)
	}
	p := providers.Lookup(cred.Provider)
	if p == nil {
		return fmt.Errorf("不支持的额度 provider: %s", cred.Provider)
	}
	credential := providers.ParseCredential(raw)
	credential.Provider, credential.ID, credential.Name = cred.HostProvider, cred.ID, cred.Name
	fingerprint := providers.Fingerprint(raw)
	if track {
		e.noteFingerprint(cred, fingerprint)
	}
	readAt := e.now()
	groups, err := providers.Fetch(ctx, p, e.egress, credential, readAt)
	if err != nil {
		if track {
			e.noteQueryFailure(ctx, cred, fingerprint, err)
		}
		return err
	}
	now := e.now()
	e.activeAt[cred.AuthIndex] = now
	if track {
		e.noteCredentialOK(ctx, cred, sourceQuery)
	}
	// A fresh reading ends a stale-data episode: a later stale episode
	// notifies again.
	if e.state != nil && len(e.state.StaleNotices) > 0 {
		delete(e.state.StaleNotices, cred.AuthIndex)
		e.dirty = true
	}
	// The plan comes first, so that a changed plan resets the notification
	// baselines before the new windows are compared with them.
	confirmed := e.notePlan(ctx, p, cred, credential, groups, now)
	e.applyGroups(ctx, cfg, cred, groups, quota.SourceActive, now, readAt, confirmed)
	return nil
}

const (
	// planCheckPeriod is how often the plan of an account is requested on
	// its own, for providers whose usage response does not state it.
	planCheckPeriod = 24 * time.Hour
	// staleQuotaAge is how long the quota data of an account may go
	// unrefreshed before its staleness is notified once, six missed polls
	// at the default interval. A credential problem of the account has its
	// own notification, so a stale reading alone does not repeat it.
	staleQuotaAge = 30 * time.Minute
	// planRecheckPeriod is how long the plan is requested with every active
	// query after the windows of the account changed.
	planRecheckPeriod = time.Hour
	// planRetryPeriod is how long the next plan request waits after a failed
	// recheck, also once the recheck has ended. It goes out with the first
	// active query after that.
	planRetryPeriod = 15 * time.Minute
	// planNoticeAge is how long an undelivered plan change notification is
	// retried.
	planNoticeAge = time.Hour
)

// windowSet lists the quota groups and windows of an active result, sorted,
// to tell when an account starts or stops reporting a window.
func windowSet(groups []quota.RawGroup) string {
	var ids []string
	for _, g := range groups {
		for _, w := range g.Windows {
			ids = append(ids, g.Key+"|"+w.ID)
		}
	}
	sort.Strings(ids)
	return strings.Join(ids, "\n")
}

// notePlan records the plan of cred after a successful quota query: from the
// usage response when it states one, otherwise from the provider's own
// request. That request is sent once per planCheckPeriod, and with every
// active query for planRecheckPeriod after the account reports other
// windows than before: an expired Google AI Pro plan, for one, removes the
// 5-hour windows of Antigravity. Rechecking covers a failed request and a
// plan that changes a little later than the windows. In the latter case the
// quota alerts of the queries before the change compare with the old
// baselines, so a false recovery can still be sent once. A failed request
// keeps the plan read before and does not affect the quota; after a failed
// recheck, the next request follows with the first active query
// planRetryPeriod later even when the recheck has ended. notePlan reports false when a recheck failed for
// an account with a known plan: the quota alerts of the account then wait
// for the next query, as the windows may belong to a plan not read yet.
func (e *Engine) notePlan(ctx context.Context, p *providers.Provider, cred *Cred, credential providers.Credential, groups []quota.RawGroup, now time.Time) bool {
	if p.Plan == nil {
		return true
	}
	state := e.state.PlanFor(cred.AuthIndex)
	if windows := windowSet(groups); windows != state.Windows {
		if state.Windows != "" {
			state.RecheckUntil = now.Add(planRecheckPeriod).Unix()
		}
		state.Windows = windows
		e.dirty = true
	}
	raw := ""
	for _, g := range groups {
		if g.Plan != "" {
			raw = g.Plan
		}
	}
	rechecking := now.Unix() < state.RecheckUntil
	confirmed := true
	if raw == "" && p.Profile != nil && (rechecking || now.Sub(time.Unix(state.Checked, 0)) >= planCheckPeriod) {
		state.Checked = now.Unix()
		e.dirty = true
		plan, err := p.Profile(ctx, e.egress, credential, now)
		if err != nil {
			e.logf("debug", "读取套餐失败：%s：%v", labelFor(providers.Title(cred.Provider), cred), err)
			if rechecking {
				// The daily request follows soon when the recheck ends
				// without a successful read.
				state.Checked = now.Add(planRetryPeriod - planCheckPeriod).Unix()
			}
			// Without a plan read before, a later read only records the plan
			// and leaves the baselines, so waiting would gain nothing.
			confirmed = !rechecking || state.Plan == ""
		}
		raw = plan
	}
	if raw != "" && raw != state.Plan {
		old := state.Plan
		state.Plan = raw
		e.dirty = true
		e.mu.Lock()
		e.plans[cred.AuthIndex] = raw
		e.mu.Unlock()
		from, to := providers.PlanOf(cred.Provider, old).Name, providers.PlanOf(cred.Provider, raw).Name
		if old != "" && from != to {
			state.RecheckUntil = 0
			e.planChanged(cred, state, from, to, now)
		}
	}
	e.sendPlanNotice(ctx, cred, state, now)
	return confirmed
}

// planChanged records a changed plan for its notification and marks the
// notification baselines of the account for a new start. The quota of the
// new plan is unrelated to the old one: a fresh 7-day quota on an expired
// plan is no recovery, and the quota that returns with a renewal is no drop.
// Like a window seen for the first time, each window then only records its
// baseline.
func (e *Engine) planChanged(cred *Cred, state *store.PlanState, from, to string, now time.Time) {
	prefix := cred.Provider + ":" + cred.AuthIndex + ":"
	for key, group := range e.state.Groups {
		if !strings.HasPrefix(key, prefix) || group == nil {
			continue
		}
		for _, ws := range group.Windows {
			if ws != nil {
				ws.Rebase = true
			}
		}
	}
	label := labelFor(providers.Title(cred.Provider), cred)
	e.addEventDetail("info", "plan_change", "", label, from+" → "+to, fmt.Sprintf("%s 套餐变化：%s → %s", label, from, to),
		map[string]string{"from": from, "to": to})
	// A change back before the first one was delivered cancels both.
	if n := state.Notice; n != nil {
		from = n.From
	}
	state.Notice = &store.PlanNotice{From: from, To: to, At: now.Unix()}
	if from == to {
		state.Notice = nil
	}
}

// sendPlanNotice sends the pending plan change notification of cred, and
// retries it with every active query for planNoticeAge after a failure.
func (e *Engine) sendPlanNotice(ctx context.Context, cred *Cred, state *store.PlanState, now time.Time) {
	n := state.Notice
	if n == nil || e.alerts == nil || e.alerts.Sender == nil {
		return
	}
	if now.Sub(time.Unix(n.At, 0)) > planNoticeAge {
		state.Notice = nil
		e.dirty = true
		return
	}
	msg := notify.PlanMessage(e.language(), labelFor(providers.Title(cred.Provider), cred), n.From, n.To)
	switch err := e.alerts.Sender.Send(ctx, msg); {
	case errors.Is(err, notify.ErrNotConfigured):
		// Notifications are off.
	case err != nil:
		e.notifyFailed("", msg, err)
		return
	default:
		e.notified("", msg)
	}
	state.Notice = nil
	e.dirty = true
}

// applyGroups merges new windows into the current view, records history,
// updates the reset observation of ignition targets and, when alerts is
// set, runs the alerts. An active result replaces the group; a passive result only updates the
// windows it contains. Once an active query has described the group, a
// passive result does not add windows: response headers can carry a window
// the usage API does not report, such as a 5-hour window on a ChatGPT Pro
// account whose usage API reports only the weekly one. A new window then
// appears with the next active query.
//
// readAt is when the provider produced the readings: the start of the
// active query, or the start of the request whose response headers carry
// them. A usage record arrives when its request completes, so with parallel
// requests an older reading can arrive after a newer one. A passive window
// read before the current one is dropped; its higher quota would otherwise
// count as a recovery and repeat the threshold alert just sent. A passive
// group whose windows are all dropped is not processed further.
func (e *Engine) applyGroups(ctx context.Context, cfg config.Config, cred *Cred, raw []quota.RawGroup, source quota.Source, now, readAt time.Time, alerts bool) {
	var changed []*GroupView
	previous := map[string][]WindowView{}
	e.mu.Lock()
	if source == quota.SourceActive {
		// A successful active response describes the whole credential. Keep empty
		// groups as tombstones so passive headers cannot resurrect retired pools.
		prefix := cred.Provider + ":" + cred.AuthIndex + ":"
		seen := map[string]bool{}
		for _, rg := range raw {
			seen[prefix+rg.Key] = true
		}
		addMissing := func(key, label string) {
			if strings.HasPrefix(key, prefix) && !seen[key] {
				raw = append(raw, quota.RawGroup{Key: strings.TrimPrefix(key, prefix), SourceLabel: label})
				seen[key] = true
			}
		}
		for key, g := range e.groups {
			addMissing(key, g.SourceLabel)
		}
		if e.state != nil {
			for key := range e.state.Groups {
				addMissing(key, "")
			}
		}
	}
	for _, rg := range raw {
		key := cred.Provider + ":" + cred.AuthIndex + ":" + rg.Key
		group, ok := e.groups[key]
		if !ok {
			group = &GroupView{Key: key, Provider: cred.Provider, AuthIndex: cred.AuthIndex}
			e.groups[key] = group
		}
		previous[key] = append([]WindowView(nil), group.Windows...)
		group.SourceLabel = rg.SourceLabel
		group.Label = labelFor(group.SourceLabel, cred)
		var activeWindows []string
		legacyUnconfirmed := false
		if e.state != nil {
			stored := e.state.Group(key)
			activeWindows = stored.ActiveWindows
			legacyUnconfirmed = stored.LegacyUnconfirmed
		}
		if source == quota.SourceActive {
			group.Windows = group.Windows[:0]
			activeWindows = make([]string, 0, len(rg.Windows))
			for _, w := range rg.Windows {
				activeWindows = append(activeWindows, w.ID)
			}
			if e.state != nil {
				stored := e.state.Group(key)
				if stored.LegacyUnconfirmed {
					// 无可靠存在信息的旧组，以首次主动结果重新建立通知基线。
					for _, ws := range stored.Windows {
						if ws != nil {
							ws.Rebase = true
						}
					}
				}
				stored.ActiveWindows = activeWindows
				stored.LegacyUnconfirmed = false
			}
		}
		stale := 0
		for _, w := range rg.Windows {
			if source == quota.SourcePassive && legacyUnconfirmed && activeWindows == nil && !slices.ContainsFunc(group.Windows, func(existing WindowView) bool { return existing.ID == w.ID }) {
				stale++
				continue
			}
			if source == quota.SourcePassive && activeWindows != nil && !slices.Contains(activeWindows, w.ID) {
				stale++
				continue
			}
			view := WindowView{Window: w, Source: source, ObservedAt: now, ReadAt: readAt}
			replaced := false
			for i := range group.Windows {
				if group.Windows[i].ID == w.ID {
					if source == quota.SourcePassive && readAt.Before(group.Windows[i].ReadAt) {
						stale++
					} else {
						group.Windows[i] = view
					}
					replaced = true
					break
				}
			}
			if !replaced {
				group.Windows = append(group.Windows, view)
			}
		}
		if stale > 0 && stale == len(rg.Windows) {
			continue
		}
		sort.SliceStable(group.Windows, func(i, j int) bool {
			return windowOrder(group.Windows[i].Window) < windowOrder(group.Windows[j].Window)
		})
		snapshot := *group
		snapshot.Windows = append([]WindowView(nil), group.Windows...)
		changed = append(changed, &snapshot)
	}
	e.mu.Unlock()

	for _, group := range changed {
		if source == quota.SourceActive {
			// Missing windows keep their baseline across restarts, but their
			// first reading after a return must not compare unrelated cycles.
			if stored := e.state.Groups[group.Key]; stored != nil {
				present := make(map[string]bool, len(group.Windows))
				for _, w := range group.Windows {
					present[w.ID] = true
				}
				for id, ws := range stored.Windows {
					if ws != nil && !present[id] {
						ws.Rebase = true
					}
				}
			}
		}
		if w, ok := group.fiveHour(); ok {
			target := e.state.Target(group.Key)
			startKnown := source == quota.SourcePassive || target.ResetObservation != nil || w.Reset.Sub(now) < quota.FiveHours-2*time.Minute
			e.schedule(cfg).Observe(target, w.Reset, now, source == quota.SourcePassive)
			e.mu.Lock()
			if live := e.groups[group.Key]; live != nil {
				live.rolling = target.RollingReset
				live.startKnown = startKnown
			}
			e.mu.Unlock()
		} else if source == quota.SourceActive {
			if target := e.state.Scheduler[group.Key]; target != nil {
				target.ResetObservation = nil
				target.RollingReset = false
			}
			e.mu.Lock()
			if live := e.groups[group.Key]; live != nil {
				live.startKnown = false
				live.rolling = false
			}
			e.mu.Unlock()
		}
		e.recordQuotaTransitions(group, previous[group.Key], now)
		e.recordSamples(group, source, now)
		if len(group.Windows) > 0 && e.state != nil {
			// A successful reading refreshes the group, even when its
			// alerts wait for a plan recheck: LastSeen measures the data,
			// not the notifications.
			e.state.Group(group.Key).LastSeen = now.Unix()
		}
		if e.alerts != nil && alerts {
			g := notifyGroup(cred, group)
			g.AccountLabel = e.accountLabel(cfg, cred.AuthIndex)
			g.Single = make(map[string]bool, len(group.Windows))
			for _, w := range group.Windows {
				g.Single[w.ID] = e.singleQuotaWindow(group.Key, w.ID)
			}
			e.alerts.ProcessGroup(ctx, e.state, g, now)
		}
	}
	e.dirty = true
}

func windowOrder(w quota.Window) int {
	switch {
	case quota.IsFiveHour(w):
		return 0
	case w.ID == quota.WindowSevenDay:
		return 1
	case quota.IsSevenDay(w):
		return 2
	}
	return 3
}

// recordSamples writes history samples. Active samples are always written.
// Passive samples are written when the value changes, at most once per
// minute per window; a newer value inside that minute waits in pendingSamp.
func (e *Engine) recordSamples(group *GroupView, source quota.Source, now time.Time) {
	var records []store.Record
	for _, w := range group.Windows {
		if w.Source != source || !w.ObservedAt.Equal(now) {
			continue
		}
		key := group.Key + "|" + w.ID
		record := store.Record{
			Kind:      "s",
			Time:      now.Unix(),
			Group:     group.Key,
			Window:    w.ID,
			Remaining: w.Remaining,
			Source:    string(source),
		}
		if !w.Reset.IsZero() {
			record.Reset = w.Reset.Unix()
		}
		last, seen := e.lastSample[key]
		if source == quota.SourcePassive && seen {
			unchanged := last.remaining == record.Remaining && absInt64(last.reset-record.Reset) <= 10
			if unchanged {
				delete(e.pendingSamp, key)
				continue
			}
			if now.Sub(last.at) < time.Minute {
				e.pendingSamp[key] = record
				continue
			}
		}
		delete(e.pendingSamp, key)
		e.lastSample[key] = sampleMark{at: now, remaining: record.Remaining, reset: record.Reset}
		records = append(records, record)
	}
	if len(records) > 0 && e.history != nil {
		if err := e.history.Append(records...); err != nil {
			e.logf("warn", "写入历史记录失败：%v", err)
		}
	}
}

// flushSamples writes pending passive samples whose minute has passed, or
// all of them when force is set.
func (e *Engine) flushSamples(now time.Time, force bool) {
	var records []store.Record
	for key, record := range e.pendingSamp {
		last := e.lastSample[key]
		if !force && now.Sub(last.at) < time.Minute {
			continue
		}
		record.Time = now.Unix()
		e.lastSample[key] = sampleMark{at: now, remaining: record.Remaining, reset: record.Reset}
		records = append(records, record)
		delete(e.pendingSamp, key)
	}
	if len(records) > 0 && e.history != nil {
		e.history.Append(records...)
	}
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// resetFeed is a site whose reset signals the loop reads and forwards.
type resetFeed struct {
	source notify.ResetSource
	// updates returns the site's settings.
	updates func(config.Config) config.ResetUpdates
	// state returns where state.json keeps the site's records.
	state func(*store.State) **store.ResetFeedState
	// next is when the site is read next, if it is enabled.
	next time.Time
}

// enabled reports whether the site is read in the background: its
// forwarding is on, or, for Agy Reset, ignition.agy_reset acts on its
// announcements. The two switches are independent: neither one's
// delivery or claim state enables the other.
func (f *resetFeed) enabled(cfg config.Config) bool {
	return f.updates(cfg).Enabled ||
		f.source.Kind == notify.KindAgyReset && agyResetEnabled(cfg)
}

// resetFeeds returns the sites, each to be read first at next.
func resetFeeds(next time.Time) []*resetFeed {
	return []*resetFeed{{
		source:  notify.DidCodexReset,
		updates: func(cfg config.Config) config.ResetUpdates { return cfg.CodexResetUpdates },
		state:   func(st *store.State) **store.ResetFeedState { return &st.CodexReset },
		next:    next,
	}, {
		source:  notify.AgyReset,
		updates: func(cfg config.Config) config.ResetUpdates { return cfg.AgyResetUpdates },
		state:   func(st *store.State) **store.ResetFeedState { return &st.AgyReset },
		next:    next,
	}}
}

// nextFeed is when the first enabled site is read next, zero when none
// is enabled.
func nextFeed(cfg config.Config, feeds []*resetFeed) time.Time {
	var next time.Time
	for _, feed := range feeds {
		if feed.enabled(cfg) && (next.IsZero() || feed.next.Before(next)) {
			next = feed.next
		}
	}
	return next
}

// pollResetFeeds reads the enabled sites that are due at now, forwards
// their signals where forwarding is on, and returns the Agy Reset
// global-reset announcements claimed for ignition.agy_reset, for the
// loop to act on once this round's quota readings are in. The sites are
// read at the same time, so that the loop waits for one request timeout
// at most when none of them answers. With the switch off, Agy Reset is
// read only for forwarding, exactly as without it, and the claim state
// is dropped so that turning it on again starts from a fresh baseline.
func (e *Engine) pollResetFeeds(ctx context.Context, cfg config.Config, feeds []*resetFeed, now time.Time) []agyResetSignal {
	if !agyResetEnabled(cfg) && e.state != nil && e.state.AgyIgnition != nil {
		e.state.AgyIgnition = nil
		e.dirty = true
	}
	type reading struct {
		feed    *resetFeed
		records []notify.ResetRecord
		err     error
	}
	var due []*reading
	for _, feed := range feeds {
		if feed.enabled(cfg) && !now.Before(feed.next) {
			due = append(due, &reading{feed: feed})
		}
	}
	client, userAgent := &http.Client{Timeout: cfg.RequestTimeout()}, "Phoenix/"+e.version
	var wg sync.WaitGroup
	for _, r := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if p := recover(); p != nil {
					r.err = fmt.Errorf("panic: %v", p)
				}
			}()
			c := client
			if r.feed.source.Kind == notify.KindAgyReset && agyResetEnabled(cfg) {
				// An announcement that can start a request is read
				// from the site itself, never through a redirect to
				// another host. A redirect then fails the read: it
				// neither triggers an ignition nor forwards.
				c = &http.Client{Timeout: cfg.RequestTimeout(),
					CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			}
			r.records, r.err = notify.FetchResetRecords(ctx, r.feed.source, c, userAgent)
		}()
	}
	wg.Wait()
	var resets []agyResetSignal
	for _, r := range due {
		if r.err == nil && r.feed.source.Kind == notify.KindAgyReset && agyResetEnabled(cfg) {
			resets = e.newAgyResets(r.records, e.now())
		}
		if r.err != nil || r.feed.updates(cfg).Enabled {
			e.forwardResetRecords(ctx, cfg, r.feed, r.records, r.err)
		}
		r.feed.next = alignedAfter(e.now(), time.Duration(r.feed.updates(cfg).PollSeconds)*time.Second)
	}
	e.pendingAgyResets = resets
	return resets
}

// forwardResetRecords sends the news among the records read from feed, or
// logs the error of reading them.
func (e *Engine) forwardResetRecords(ctx context.Context, cfg config.Config, feed *resetFeed, records []notify.ResetRecord, err error) {
	name := feed.source.Name
	if err != nil {
		e.logf("warn", "%s 检查失败：%v", name, err)
		return
	}
	var sender notify.Sender
	if e.alerts != nil && e.alerts.Sender != nil {
		// A record whose delivery failed in part stays unseen and the
		// next poll retries only the failed half (push or MCP inbox);
		// recordingSender records the outcome as an event.
		sender = recordingSender{e: e, next: e.alerts.Sender}
	}
	state := feed.state(e.state)
	if *state == nil {
		*state = &store.ResetFeedState{}
	}
	sent := notify.ProcessResetRecords(ctx, feed.source, *state, records, feed.updates(cfg).NotifyCurrentPending, sender, cfg.Location(), e.language(), e.now())
	if sent > 0 {
		e.addEventDetail("info", feed.source.Kind, "", name, fmt.Sprintf("已发送 %d 条通知", sent), fmt.Sprintf("%s：已发送 %d 条通知", name, sent),
			map[string]string{"count": strconv.Itoa(sent)})
	}
	e.dirty = true
}

var errNoTarget = errors.New("找不到该点火目标")
