package engine

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Xiuyixx/Phoenix/internal/config"
	"github.com/Xiuyixx/Phoenix/internal/failure"
	"github.com/Xiuyixx/Phoenix/internal/host"
	"github.com/Xiuyixx/Phoenix/internal/ignite"
	"github.com/Xiuyixx/Phoenix/internal/notify"
	"github.com/Xiuyixx/Phoenix/internal/providers"
	"github.com/Xiuyixx/Phoenix/internal/quota"
	"github.com/Xiuyixx/Phoenix/internal/store"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// maxCandidates limits how many models one ignition tries.
const maxCandidates = 6

// usedUpReset returns the reset of the 5-hour window of g when it is used
// up, zero otherwise. Until then every request is rejected, so automatic
// timetable ignition skips the slots before it (ignite.Schedule.Plan) and
// sends nothing (execute). A used-up window whose reset is unknown, or
// further ahead than a 5-hour window can reset, holds nothing back:
// nothing tells when its quota returns.
func usedUpReset(g GroupView, now time.Time) time.Time {
	w, ok := g.fiveHour()
	if !ok || w.Remaining > notify.ExhaustedRemaining || w.Reset.After(now.Add(quota.FiveHours+ignite.SlotTolerance)) {
		return time.Time{}
	}
	return w.Reset
}

// TargetView is the ignition status of one quota group.
type TargetView struct {
	Key                 string    `json:"key"`
	Label               string    `json:"label"`
	Provider            string    `json:"provider"`
	AuthIndex           string    `json:"auth_index"`
	NextDue             time.Time `json:"next_due"`
	Reset               time.Time `json:"reset,omitempty"`
	Rolling             bool      `json:"rolling"`
	LastSuccess         time.Time `json:"last_success,omitempty"`
	LastAttempt         time.Time `json:"last_attempt,omitempty"`
	LastModel           string    `json:"last_model,omitempty"`
	LastError           string    `json:"last_error,omitempty"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	CircuitUntil        time.Time `json:"circuit_until,omitempty"`
	CircuitReason       string    `json:"circuit_reason,omitempty"`
	// BlockedWindow names a used-up window that holds ignition back, and
	// BlockedUntil is its reset, zero when unknown. NextDue is zero then,
	// but for the 5-hour window, named only when it makes the target skip
	// a slot in timetable mode: NextDue is the slot after its reset.
	BlockedWindow string    `json:"blocked_window,omitempty"`
	BlockedUntil  time.Time `json:"blocked_until,omitempty"`
}

type target struct {
	group GroupView
	cred  *Cred
	reset time.Time
	// usedUp is usedUpReset of the group when the target was collected.
	usedUp time.Time
	source string
	// slotGuard is set for an automatic timetable ignition: its requests
	// go out only within the slot's tolerance (ignite.Schedule.InSlot)
	// and while the 5-hour quota is not used up past the slot.
	// Manual ignition and the ignition after an automatic reset carry no
	// guard and run at any time.
	slotGuard bool
	// agyReset is set for the one-shot ignition after an Antigravity
	// global reset cleared CPA's stale cooldown (agy_reset.go). It runs
	// outside the ignition hours and slots, and its failure is not
	// retried and does not count against the schedule: the announcement
	// is spent. A credential failure still pauses the account.
	agyReset bool
}

// errSlotClosed means an automatic timetable ignition reached the point
// of sending after its slot's tolerance had ended, as when the model list
// or a refused candidate took the rest of the slot. Nothing more is sent
// for that slot; it is not a failure.
var errSlotClosed = errors.New("已过这个点火时刻的 10 分钟容差，等下一个点火时刻")

// errQuotaUsedUp means an automatic timetable ignition reached the point
// of sending with the 5-hour quota used up past this slot, as when the
// reading that showed it arrived after the target was chosen. Nothing is
// sent for that slot; it is not a failure.
var errQuotaUsedUp = errors.New("5 小时额度已用完，未发送点火请求")

// errAgyResetOff means ignition.agy_reset was turned off after the
// announcement was claimed and the cooldown cleared, before the request
// went out. Nothing is sent; it is not a failure.
var errAgyResetOff = errors.New("全局重置点火已关闭，未发送点火请求")

// groupIgnitable reports whether ignition is enabled for the group.
func groupIgnitable(cfg config.Config, provider, sourceLabel string) bool {
	if spec := providers.Lookup(provider); spec == nil || spec.Ignition == nil {
		return false
	}
	p := cfg.Provider(provider)
	if !p.Ignite {
		return false
	}
	if len(p.Groups) == 0 {
		return true
	}
	label := strings.ToLower(strings.TrimSpace(sourceLabel))
	for _, allowed := range p.Groups {
		if strings.ToLower(strings.TrimSpace(allowed)) == label {
			return true
		}
	}
	return false
}

// collectTargets returns the groups that have a 5-hour window and ignition
// enabled.
func (e *Engine) collectTargets(cfg config.Config) []target {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.collectTargetsLocked(cfg)
}

// collectTargetsLocked is collectTargets with mu held.
func (e *Engine) collectTargetsLocked(cfg config.Config) []target {
	var out []target
	for _, group := range e.groups {
		cred := e.creds[group.AuthIndex]
		if cred == nil || !groupIgnitable(cfg, group.Provider, group.SourceLabel) {
			continue
		}
		w, ok := group.fiveHour()
		if !ok {
			continue
		}
		snapshot := *group
		snapshot.Windows = append([]WindowView(nil), group.Windows...)
		out = append(out, target{group: snapshot, cred: cred, reset: w.Reset, usedUp: usedUpReset(snapshot, e.now()), source: string(w.Source)})
	}
	sortTargets(out)
	return out
}

// liveTarget returns the current target of key, as collectTargets sees it
// now.
func (e *Engine) liveTarget(cfg config.Config, key string) (target, bool) {
	for _, t := range e.collectTargets(cfg) {
		if t.group.Key == key {
			return t, true
		}
	}
	return target{}, false
}

func sortTargets(targets []target) {
	for i := 1; i < len(targets); i++ {
		for j := i; j > 0 && targets[j].group.Label < targets[j-1].group.Label; j-- {
			targets[j], targets[j-1] = targets[j-1], targets[j]
		}
	}
}

func (e *Engine) nextDue(cfg config.Config) time.Time {
	if e.state == nil {
		return time.Time{}
	}
	schedule := e.schedule(cfg)
	now := e.now()
	var next time.Time
	for _, t := range e.collectTargets(cfg) {
		if e.credentialBlocked(t.cred.AuthIndex) {
			continue
		}
		due, changed := schedule.Plan(e.state.Target(t.group.Key), t.reset, t.usedUp, now)
		if changed {
			// nextDue runs after the round's saveState, in nextWake.
			e.dirty = true
			e.saveState()
		}
		if w, blocked := exhaustedWindow(t.group, now); blocked {
			// Wake at the reset; the next poll shows whether the quota is back.
			if w.Reset.IsZero() {
				continue
			}
			due = w.Reset
		}
		if next.IsZero() || due.Before(next) {
			next = due
		}
	}
	return next
}

// refreshTargets 在主循环中记录点火计划，只发布调度状态的副本。窗口随每次
// 读取更新，展示用的时间由 targetViewsLocked 按状态快照中的窗口计算，这样
// 一轮轮询中途读到的状态也不会把新窗口和旧的下次点火拼在一起。
func (e *Engine) refreshTargets(cfg config.Config) {
	if e.state == nil {
		return
	}
	schedule := e.schedule(cfg)
	now := e.now()
	targets := e.collectTargets(cfg)
	states := make(map[string]store.TargetState, len(targets))
	for _, t := range targets {
		ts := e.state.Target(t.group.Key)
		if _, blocked := exhaustedWindow(t.group, now); !blocked && cfg.Ignition.Enabled && !e.credentialBlocked(t.cred.AuthIndex) {
			if _, changed := schedule.Plan(ts, t.reset, t.usedUp, now); changed {
				e.dirty = true
			}
		}
		states[t.group.Key] = *ts
	}
	e.mu.Lock()
	e.targets = states
	e.mu.Unlock()
}

// targetViewsLocked builds the ignition status shown on the page and read
// by the tools, from the current groups and the target states refreshTargets
// published. A group without a published state yet, as one that appeared
// during this round, waits for the next refreshTargets. Plan only changes a
// local copy: reading the status does not change the ignition plan.
// The caller holds mu.
func (e *Engine) targetViewsLocked(cfg config.Config, now time.Time) []TargetView {
	schedule := e.schedule(cfg)
	views := make([]TargetView, 0, len(e.targets))
	for _, t := range e.collectTargetsLocked(cfg) {
		state, ok := e.targets[t.group.Key]
		if !ok {
			continue
		}
		ts := &state
		view := TargetView{
			Key:                 t.group.Key,
			Label:               t.group.Label,
			Provider:            t.group.Provider,
			AuthIndex:           t.group.AuthIndex,
			Reset:               t.reset,
			Rolling:             ts.RollingReset,
			LastSuccess:         epochTime(ts.LastSuccessEpoch),
			LastAttempt:         epochTime(ts.LastAttemptEpoch),
			LastModel:           ts.LastModel,
			LastError:           ts.LastError,
			ConsecutiveFailures: ts.ConsecutiveFailures,
			CircuitReason:       ts.CircuitReason,
		}
		if until := schedule.CircuitEnd(ts); until.After(now) {
			view.CircuitUntil = until
		}
		if w, blocked := exhaustedWindow(t.group, now); blocked {
			view.BlockedWindow = quota.ShortLabel(w.Label)
			view.BlockedUntil = w.Reset
		} else if cfg.Ignition.Enabled && !e.credProblems[t.cred.AuthIndex].blocked {
			view.NextDue, _ = schedule.Plan(ts, t.reset, t.usedUp, now)
			if schedule.Timetable() {
				// The slot skipped may be closed already
				// (ClosedSlotEpoch), which must not hide why.
				open := *ts
				open.ClosedSlotEpoch = 0
				if !schedule.UsedUntil(t.usedUp, now).IsZero() && view.NextDue.After(schedule.DueAt(&open, t.reset, now)) {
					view.BlockedWindow = "5h"
					view.BlockedUntil = t.usedUp
				}
			}
		}
		views = append(views, view)
	}
	return views
}

func epochTime(epoch float64) time.Time {
	if epoch <= 0 {
		return time.Time{}
	}
	return time.Unix(0, int64(epoch*1e9)).UTC()
}

// performDue ignites every target whose due time has come.
func (e *Engine) performDue(ctx context.Context, cfg config.Config) bool {
	schedule := e.schedule(cfg)
	attempted := false
	for _, t := range e.collectTargets(cfg) {
		if ctx.Err() != nil {
			break
		}
		if schedule.Timetable() {
			// Confirming an earlier target may have applied a newer
			// reading of this one; judge it by that reading.
			live, ok := e.liveTarget(cfg, t.group.Key)
			if !ok {
				continue
			}
			t = live
		}
		now := e.now()
		// A used-up window other than the 5-hour one, such as the 7-day
		// quota, rejects every request until it resets; scheduled
		// ignition skips the target until then. A used-up 5-hour window
		// skips the timetable slots before its reset through Plan below.
		if _, blocked := exhaustedWindow(t.group, now); blocked {
			continue
		}
		// A rejected credential or a disabled account waits for a new
		// credential; see credentialBlocked.
		if e.credentialBlocked(t.cred.AuthIndex) {
			continue
		}
		due, changed := schedule.Plan(e.state.Target(t.group.Key), t.reset, t.usedUp, now)
		if changed {
			e.dirty = true
		}
		if schedule.Timetable() {
			// No early start: the request goes out at the slot plus
			// grace_seconds at the earliest, and a slot whose tolerance
			// has ended is not made up for (DueAt gives the next slot).
			if due.IsZero() || due.After(now) {
				continue
			}
			t.slotGuard = true
		} else if due.After(now.Add(250 * time.Millisecond)) {
			continue
		}
		e.igniteTarget(ctx, cfg, t, false)
		attempted = true
		if schedule.Timetable() {
			// A success ends its slot in state.json at once, so a crash
			// while a later target confirms does not repeat this slot
			// after a restart.
			e.saveState()
		}
	}
	return attempted
}

// configuredModel returns the model override for the target, if any.
func configuredModel(cfg config.Config, provider, groupLabel string) string {
	p := cfg.Provider(provider)
	for key, value := range p.Models {
		if strings.EqualFold(strings.TrimSpace(key), strings.TrimSpace(groupLabel)) && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return p.Model
}

// igniteTarget sends the ignition request, confirms it and records the
// outcome. It returns the error shown for a manual ignition.
func (e *Engine) igniteTarget(ctx context.Context, cfg config.Config, t target, manual bool) error {
	ts := e.state.Target(t.group.Key)
	schedule := e.schedule(cfg)
	start := e.now()
	ts.LastAttemptEpoch = float64(start.UnixNano()) / 1e9
	e.dirty = true
	// The fingerprint of the credential the request goes out with; a
	// rejection waits for another one. When it cannot be read, a rejection
	// keeps it unknown: the file read after the request may already hold a
	// new login the request did not use. See noteFingerprint.
	fingerprint := ""
	if !manual {
		fingerprint = e.credentialFingerprint(t.cred)
	}

	model, resp, sent, err := e.execute(ctx, cfg, t)
	if err == nil {
		err = e.confirm(ctx, cfg, t, start, resp, manual)
	}
	now := e.now()
	if err != nil && !manual && (errors.Is(err, errSlotClosed) || errors.Is(err, errQuotaUsedUp) || errors.Is(err, errAgyResetOff)) {
		e.logf("info", "%s %v", t.group.Label, err)
		return err
	}
	if err != nil {
		d := failure.Diagnose(err)
		if errors.Is(err, ignite.ErrModelList) {
			// The model list could not be read from CPA, which says nothing
			// of the account's credential or limits.
			d.Reason = ""
		}
		if manual {
			// Record the failure text so the panel keeps showing why the
			// tap failed. Only the display fields change: the automatic
			// retry, circuit and credential state stay untouched.
			// manual=1 without retry_seconds tells the page that no retry
			// follows.
			ts.LastError = truncateText(err.Error(), 500)
			ts.LastFailureEpoch = float64(now.UnixNano()) / 1e9
			e.dirty = true
			e.addEventDetail("warn", "ignite_failed", t.group.Key, t.group.Label,
				err.Error(), fmt.Sprintf("%s 手动点火失败：%v", t.group.Label, err),
				map[string]string{"manual": "1", "error": err.Error(), "summary": d.Summary})
			return err
		}
		if d.Reason == failure.ReasonAuth || d.Reason == failure.ReasonSuspended {
			// Retrying cannot help: ignition waits for a new credential or a
			// successful manual ignition.
			ignite.RecordCredentialFailure(ts, now, err, d.Summary)
			e.dirty = true
			wait := map[string]string{failure.ReasonAuth: "等待更新凭证", failure.ReasonSuspended: "账号已停用"}[d.Reason]
			params := map[string]string{"error": err.Error(), "summary": d.Summary, "reason": d.Reason}
			if t.agyReset {
				params["agy_reset"] = "1"
				if model != "" {
					params["model"] = model
				}
			}
			e.addEventDetail("error", "ignite_paused", t.group.Key, t.group.Label,
				fmt.Sprintf("暂停，%s：%s", wait, d.Summary),
				fmt.Sprintf("%s 点火失败，暂停，%s：%v", t.group.Label, wait, err),
				params)
			e.noteCredentialProblem(ctx, t.cred, t.group.Key, d, sourceIgnite, fingerprint)
			return err
		}
		if t.agyReset {
			// One announcement, one attempt: no retry, and the schedule's
			// failure counts, retry time and circuit stay as they were.
			// Only the display fields record why the attempt failed.
			ts.LastError = truncateText(err.Error(), 500)
			ts.LastFailureEpoch = float64(now.UnixNano()) / 1e9
			e.dirty = true
			params := map[string]string{"agy_reset": "1", "error": err.Error(), "summary": d.Summary}
			if model != "" {
				params["model"] = model
			}
			e.addEventDetail("warn", "ignite_failed", t.group.Key, t.group.Label,
				fmt.Sprintf("全局重置后点火失败：%v", err),
				fmt.Sprintf("%s 全局重置后点火失败：%v", t.group.Label, err),
				params)
			return err
		}
		outcome := schedule.RecordFailure(ts, now, err)
		e.dirty = true
		if outcome.CircuitOpened {
			until := outcome.Until.In(cfg.Location()).Format("01/02 15:04")
			params := map[string]string{"until": eventTime(outcome.Until), "error": err.Error(), "summary": d.Summary}
			if d.Reason != "" {
				params["reason"] = d.Reason
			}
			e.addEventDetail("error", "ignite_paused", t.group.Key, t.group.Label,
				fmt.Sprintf("暂停到 %s：%s", until, d.Summary),
				fmt.Sprintf("%s 点火失败，暂停到 %s：%v", t.group.Label, until, err), params)
			if d.Reason == failure.ReasonRateLimited && outcome.NotifyCircuit {
				e.credentialEvent(t.cred, t.group.Key, d, sourceIgnite, outcome.Until)
			}
			if outcome.NotifyCircuit && e.alerts != nil && e.alerts.Sender != nil {
				group := notifyGroup(t.cred, &t.group)
				msg := notify.CircuitMessage(e.language(), group, outcome.Until, d.Summary, cfg.Location(), e.now())
				if d.Reason == failure.ReasonRateLimited {
					msg = rateLimitedNotice(e.language(), group, d, outcome.Until, cfg.Location(), e.now())
				}
				switch sendErr := e.alerts.Sender.Send(ctx, msg); {
				case errors.Is(sendErr, notify.ErrNotConfigured):
					// Notifications are off.
				case sendErr != nil:
					e.notifyFailed(t.group.Key, msg, sendErr)
				default:
					e.notified(t.group.Key, msg)
				}
			}
		} else {
			retry := retryText(outcome.RetryIn) + "后重试"
			if outcome.Cooldown {
				retry = "CPA 冷却结束，" + retry
			}
			params := map[string]string{"retry_seconds": strconv.Itoa(int(outcome.RetryIn.Round(time.Second).Seconds())), "error": err.Error(), "summary": d.Summary}
			if outcome.Cooldown {
				params["cooldown"] = "1"
			}
			if schedule.Timetable() {
				// A retry that runs at the next slot, cut to it or past
				// this slot's sendBy, is named by that time (retry_at)
				// instead of by a delay that ends inside this slot.
				if next := schedule.DueAt(ts, t.reset, now); !next.IsZero() &&
					(outcome.NextSlot || next.After(now.Add(outcome.RetryIn+time.Second))) {
					retry = "下一个点火时刻 " + next.In(cfg.Location()).Format("01/02 15:04") + " 重试"
					params["retry_at"] = eventTime(next)
				}
			}
			e.addEventDetail("warn", "ignite_failed", t.group.Key, t.group.Label,
				fmt.Sprintf("%s：%v", retry, err),
				fmt.Sprintf("%s 点火失败，%s：%v", t.group.Label, retry, err), params)
		}
		return err
	}
	// The success counts from when the request that worked was sent, when
	// its window started, not from the end of its stream and confirmation.
	succeeded := now
	if !sent.IsZero() && sent.Before(now) {
		succeeded = sent
	}
	ignite.RecordSuccess(ts, model, succeeded)
	e.dirty = true
	e.noteCredentialOK(ctx, t.cred, sourceIgnite)
	resetText := "未知"
	params := map[string]string{"model": model}
	if t.agyReset {
		params["agy_reset"] = "1"
	}
	if group, ok := e.group(t.group.Key); ok {
		if w, ok := group.fiveHour(); ok && !w.Reset.IsZero() {
			resetText = w.Reset.In(cfg.Location()).Format("01/02 15:04:05")
			params["reset"] = eventTime(w.Reset)
		}
	}
	kind := "ignite"
	if manual {
		kind = "ignite_manual"
	}
	e.addEventDetail("info", kind, t.group.Key, t.group.Label,
		fmt.Sprintf("%s · 下次重置 %s", model, resetText),
		fmt.Sprintf("%s 点火成功（%s），下次重置 %s", t.group.Label, model, resetText), params)
	return nil
}

func (e *Engine) group(key string) (GroupView, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	group, ok := e.groups[key]
	if !ok {
		return GroupView{}, false
	}
	snapshot := *group
	snapshot.Windows = append([]WindowView(nil), group.Windows...)
	return snapshot, true
}

// checkUnlisted checks a model that is sent without a model list: a
// "<provider>/<model>" name of another provider is refused, and the model
// must count against the quota group (providers.CheckGroup). CPA model names
// are otherwise flat, so the group check is what keeps an Antigravity model
// of the other pool from igniting it.
func checkUnlisted(spec *providers.Provider, group, model string, cred *Cred) error {
	if provider, _, ok := strings.Cut(model, "/"); ok {
		if other := providers.Lookup(provider); other != nil && spec != nil &&
			other.ID != spec.ID && !strings.EqualFold(provider, cred.HostProvider) {
			return fmt.Errorf("点火模型 %s 属于 %s，不能用于该账号", model, provider)
		}
	}
	return providers.CheckGroup(spec, group, model)
}

// execute sends the ignition request with the newest candidate model. It
// tries the next candidate when CPA rejects a model for the pinned
// credential, and once per ignition when the provider refuses a model. sent
// is when the request that worked was sent, zero when none did.
//
// Without a model list, the configured model or the last working one is
// sent. Either must be of the account's provider and of the target's quota
// group (checkUnlisted): a configured model that is not returns ErrNoModel,
// as with a list, and such a last working model is not used.
func (e *Engine) execute(ctx context.Context, cfg config.Config, t target) (string, pluginapi.HostModelExecutionResponse, time.Time, error) {
	var empty pluginapi.HostModelExecutionResponse
	spec := providers.Lookup(t.group.Provider)
	override := configuredModel(cfg, t.group.Provider, t.group.SourceLabel)
	ts := e.state.Target(t.group.Key)

	available, err := e.lister.List(ctx, cfg.CPABaseURL, cfg.ModelsAPIKey)
	e.noteModels(available, err)
	var candidates []string
	switch {
	case err != nil && override != "":
		if err := checkUnlisted(spec, t.group.SourceLabel, override, t.cred); err != nil {
			return "", empty, time.Time{}, fmt.Errorf("%w: %v", ignite.ErrNoModel, err)
		}
		candidates = []string{override}
	case err != nil && ts.LastModel != "" && checkUnlisted(spec, t.group.SourceLabel, ts.LastModel, t.cred) == nil:
		// Keep igniting with the last working model while the list is unavailable.
		candidates = []string{ts.LastModel}
	case err != nil:
		return "", empty, time.Time{}, fmt.Errorf("%w：%w", ignite.ErrModelList, err)
	default:
		candidates, err = providers.Candidates(spec, t.group.SourceLabel, override, available)
		if err != nil {
			return "", empty, time.Time{}, fmt.Errorf("%w: %v", ignite.ErrNoModel, err)
		}
	}
	if override == "" {
		candidates = e.skipRefused(t.group.Key, candidates)
	}
	if len(candidates) > maxCandidates {
		candidates = candidates[:maxCandidates]
	}

	var lastErr, refusedErr error
	refused := ""
	for i, model := range candidates {
		if t.agyReset && !agyResetEnabled(e.config()) {
			// The settings are read again for every request: turning
			// the switch off while the model list is read or a
			// candidate is refused withdraws the next request. The
			// cooldown stays cleared.
			return "", empty, time.Time{}, errAgyResetOff
		}
		if t.slotGuard {
			schedule := e.schedule(cfg)
			now := e.now()
			if !schedule.InSlot(now) {
				return "", empty, time.Time{}, errSlotClosed
			}
			// A reading applied after the target was chosen, as while
			// the model list is read or a candidate is refused, may
			// show the 5-hour quota used up past this slot; the
			// request would be rejected, so it is not sent. Manual
			// ignition and reset mode carry no slot guard.
			if group, ok := e.group(t.group.Key); ok &&
				!schedule.UsedUntil(usedUpReset(group, now), now).IsZero() {
				return "", empty, time.Time{}, errQuotaUsedUp
			}
		}
		if ctx.Err() != nil || e.stopping() {
			return model, empty, time.Time{}, context.Canceled
		}
		protocol, body, err := providers.Request(spec, model)
		if err != nil {
			return "", empty, time.Time{}, err
		}
		forced := t.cred.HostProvider
		if forced == "" {
			forced = t.group.Provider
		}
		sent := e.now()
		resp, err := e.executeStream(ctx, t, pluginapi.HostModelExecutionRequest{
			EntryProtocol:  protocol,
			ExitProtocol:   protocol,
			Model:          model,
			Stream:         true,
			Body:           body,
			ForcedProvider: forced,
			AuthID:         t.cred.ID,
		}, ignitionOutputWindow)
		if err == nil {
			if refused != "" {
				e.noteRefused(t, refused, model)
			}
			return model, resp, sent, nil
		}
		if ignite.Classify(err) == ignite.Unsupported {
			lastErr = err
			continue
		}
		// CPA lists a new model for every credential of the provider, and one
		// account may not be able to use it yet. A second refusal points at
		// the request or the account, so it ends the ignition.
		if refused == "" && i < len(candidates)-1 && ignite.ModelRejected(err) {
			refused, refusedErr = model, err
			continue
		}
		if refused != "" {
			// Only the status of the refusal is added: its text could carry
			// markers that change how the final error is classified.
			status := ""
			if code := host.StatusOf(refusedErr); code != 0 {
				status = fmt.Sprintf("（状态码 %d）", code)
			}
			err = fmt.Errorf("%w；此前 %s 被上游拒绝%s", err, refused, status)
		}
		return model, resp, time.Time{}, err
	}
	if refused != "" {
		return "", empty, time.Time{}, fmt.Errorf("%w（%s 被上游拒绝：%v；最后一次：%v）", ignite.ErrNoModel, refused, refusedErr, lastErr)
	}
	return "", empty, time.Time{}, fmt.Errorf("%w（最后一次：%v）", ignite.ErrNoModel, lastErr)
}

// refusedFor is how long a model the provider refused for a quota group is
// skipped. A new model can reach accounts in stages, so it is tried again
// after a day instead of being dropped; a day keeps requests for a model the
// account cannot use rare.
const refusedFor = 24 * time.Hour

// noteRefused remembers that the provider refused model for the target while
// fallback worked, which shows the refusal concerns the model.
func (e *Engine) noteRefused(t target, model, fallback string) {
	if e.refused == nil {
		e.refused = map[string]time.Time{}
	}
	e.refused[t.group.Key+"\x00"+model] = e.now()
	hours := strconv.Itoa(int(refusedFor / time.Hour))
	e.addEventDetail("warn", "model_refused", t.group.Key, t.group.Label,
		fmt.Sprintf("%s 被上游拒绝，改用 %s，%s 小时内不再尝试", model, fallback, hours),
		fmt.Sprintf("%s 点火模型 %s 被上游拒绝，改用 %s，%s 小时内不再尝试", t.group.Label, model, fallback, hours),
		map[string]string{"model": model, "fallback": fallback, "hours": hours})
}

// skipRefused drops the candidates refused for the target within refusedFor,
// unless that leaves none, and forgets expired refusals.
func (e *Engine) skipRefused(key string, candidates []string) []string {
	now := e.now()
	for k, at := range e.refused {
		if now.Sub(at) >= refusedFor {
			delete(e.refused, k)
		}
	}
	var out []string
	for _, model := range candidates {
		if _, ok := e.refused[key+"\x00"+model]; !ok {
			out = append(out, model)
		}
	}
	if len(out) == 0 {
		return candidates
	}
	return out
}

// maybeReadModels reads the CPA model list after a start and after a change
// of the CPA address or models key, so that the settings show the next
// automatic model without waiting for an ignition. Otherwise the list is only
// read for an ignition. A failed read is retried with the next poll.
func (e *Engine) maybeReadModels(ctx context.Context, cfg config.Config, pollDue bool) {
	source := ""
	if cfg.ModelsAPIKey != "" {
		source = cfg.CPABaseURL + "\x00" + cfg.ModelsAPIKey
	}
	if source != e.modelsSource {
		// Models and errors of another CPA or key do not describe the next
		// ignition.
		e.modelsSource, e.modelsTried, e.modelsOK = source, false, false
		e.mu.Lock()
		e.nextModels, e.modelsErr = nil, ""
		e.mu.Unlock()
	}
	if source == "" || e.modelsOK || (e.modelsTried && !pollDue) {
		return
	}
	e.modelsTried = true
	available, err := e.lister.List(ctx, cfg.CPABaseURL, cfg.ModelsAPIKey)
	e.noteModels(available, err)
	e.modelsOK = err == nil
}

// noteModels records the result of reading the model list and the first
// automatic candidate of each provider. A failed read keeps the last known
// models.
func (e *Engine) noteModels(available []string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.modelsErr = err.Error()
		return
	}
	e.modelsErr = ""
	next := map[string]string{}
	for _, p := range providers.All() {
		if p.Ignition == nil {
			continue
		}
		if candidates, err := providers.Candidates(p, p.Ignition.HintGroup, "", available); err == nil {
			next[p.ID] = candidates[0]
		}
	}
	e.nextModels = next
}

func truncateText(text string, n int) string {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n])
}

// confirmed reports whether the target's 5-hour window has a fixed future
// reset observed after start.
func (e *Engine) confirmed(key string, start, now time.Time) bool {
	group, ok := e.group(key)
	if !ok {
		return false
	}
	w, ok := group.fiveHour()
	if !ok || w.ObservedAt.Before(start) || w.Reset.IsZero() || !w.Reset.After(now) {
		return false
	}
	return !e.state.Target(key).RollingReset
}

// confirm checks that the ignition started a window. Claude responses carry
// the new reset in their headers; Codex reports it through the usage record
// of the same request. When neither arrives, and for providers without quota
// in their headers, the credential is queried actively. The queries of a
// manual ignition leave the credential state alone, like its failure.
func (e *Engine) confirm(ctx context.Context, cfg config.Config, t target, start time.Time, resp pluginapi.HostModelExecutionResponse, manual bool) error {
	var groups []quota.RawGroup
	if spec := providers.Lookup(t.group.Provider); spec != nil && spec.Headers != nil {
		groups = spec.Headers(resp.Headers, e.now())
	}
	if len(groups) > 0 {
		now := e.now()
		e.passiveAt[t.cred.AuthIndex] = now
		e.notePassiveFable(t.cred, groups)
		e.applyGroups(ctx, cfg, t.cred, groups, quota.SourcePassive, now, start, true)
	}
	if e.confirmed(t.group.Key, start, e.now()) {
		return nil
	}
	for _, delay := range confirmDelays {
		if !e.waitWithUsage(ctx, delay) {
			return context.Canceled
		}
		if e.confirmed(t.group.Key, start, e.now()) {
			return nil
		}
		if err := e.queryCred(ctx, cfg, t.cred, !manual); err != nil {
			e.logf("warn", "点火确认时刷新额度失败：%s：%v", t.group.Label, err)
		}
		if e.confirmed(t.group.Key, start, e.now()) {
			return nil
		}
	}
	return ignite.ErrNotConfirmed
}

// retryText formats a retry delay in seconds below one minute, in minutes
// otherwise.
func retryText(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%d 秒", int(d.Round(time.Second).Seconds()))
	}
	return fmt.Sprintf("%d 分钟", int(d.Round(time.Minute).Minutes()))
}
