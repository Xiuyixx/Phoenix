// Package store persists Phoenix state and quota history in the plugin
// data directory.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// WindowState is the notification baseline of one quota window.
type WindowState struct {
	Severity         string  `json:"severity,omitempty"`
	NotifiedSeverity string  `json:"notified_severity,omitempty"`
	Remaining        float64 `json:"remaining"`
	Reset            string  `json:"reset,omitempty"`
	LastSeen         int64   `json:"last_seen,omitempty"`
	// ResetNotices maps a reminder lead, the hours before the reset written
	// by ReminderKey, to the reset time of the cycle whose reset reminder
	// for that lead was sent.
	ResetNotices map[string]string `json:"reset_notices,omitempty"`
	// Exhausted is set when the window was seen used up in its current cycle.
	Exhausted bool `json:"exhausted,omitempty"`
	// Long is set once the window was seen more than a day before its
	// reset, which makes a window of unknown kind count as a 7-day window.
	Long bool `json:"long,omitempty"`
	// CycleReset, CycleRemaining and CycleSeen are the last reading taken
	// before the reset time it reported, kept to tell what was left when
	// that cycle ended.
	CycleReset     string  `json:"cycle_reset,omitempty"`
	CycleRemaining float64 `json:"cycle_remaining,omitempty"`
	CycleSeen      int64   `json:"cycle_seen,omitempty"`
	// EndedReset is the reset time of the last cycle that ended. Readings
	// that still report it arrive late and are ignored.
	EndedReset string `json:"ended_reset,omitempty"`
	// BounceSince and BounceReadings count the readings in a row that report
	// EndedReset as a future reset, from when the first one was seen, in Unix
	// seconds; see notify.Bounced.
	BounceSince    int64 `json:"bounce_since,omitempty"`
	BounceReadings int   `json:"bounce_readings,omitempty"`
	// PendingRecovery is a recovery notification not delivered yet.
	PendingRecovery *PendingRecovery `json:"pending_recovery,omitempty"`
	// Undelivered holds the threshold alerts of the current cycle delivered
	// only in part, by severity.
	Undelivered map[string]Delivery `json:"undelivered,omitempty"`
	// UndeliveredReminders holds the reset reminders delivered only in part,
	// by the ReminderKey of the lead, as in TotalMember. Each counts for the
	// cycle of its reset alone.
	UndeliveredReminders map[string]TotalReminderDelivery `json:"undelivered_reminders,omitempty"`
	// Rebase 表示套餐变化或主动查询确认窗口缺席；窗口返回后的首次读数
	// 只记录新基线。窗口是否允许被动更新由 GroupState.ActiveWindows 决定。
	Rebase bool `json:"rebase,omitempty"`
}

// Delivery tells which halves of a notification's delivery are done while
// the other one is still retried: a push channel accepted it, or the MCP
// inbox holds it. The finished half is not repeated.
type Delivery struct {
	Pushed bool `json:"pushed,omitempty"`
	Queued bool `json:"queued,omitempty"`
}

// ReminderKey returns the ResetNotices key of a reminder sent hours before
// the reset, such as "24" or "0.5".
func ReminderKey(hours float64) string {
	return strconv.FormatFloat(hours, 'f', -1, 64)
}

// UnmarshalJSON reads a window state. The reset_notice_1h_for and
// reset_notice_1d_for keys of older states hold the reminders sent 1 and 24
// hours before a reset; they are read into ResetNotices, so that a reminder
// already sent is not sent again.
func (ws *WindowState) UnmarshalJSON(data []byte) error {
	type plain WindowState
	var aux struct {
		*plain
		Notice1hFor string `json:"reset_notice_1h_for"`
		Notice1dFor string `json:"reset_notice_1d_for"`
	}
	aux.plain = (*plain)(ws)
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	for key, reset := range map[string]string{ReminderKey(1): aux.Notice1hFor, ReminderKey(24): aux.Notice1dFor} {
		if reset == "" || ws.ResetNotices[key] != "" {
			continue
		}
		if ws.ResetNotices == nil {
			ws.ResetNotices = map[string]string{}
		}
		ws.ResetNotices[key] = reset
	}
	return nil
}

// PendingRecovery is a detected reset of one window, kept until its
// notification is delivered.
type PendingRecovery struct {
	// At is when the reset was detected, in Unix seconds.
	At int64 `json:"at"`
	// Previous is the last remaining percentage of the ended cycle, or nil
	// when no reading close enough to the reset exists.
	Previous *float64 `json:"previous,omitempty"`
	// Exhausted is set when the ended cycle was used up.
	Exhausted bool `json:"exhausted,omitempty"`
	// Delivery is what is done of its notification.
	Delivery Delivery `json:"delivery,omitzero"`
}

// GroupState holds the notification baselines of one quota group.
type GroupState struct {
	// ActiveWindows 保存最近一次成功主动查询确认的窗口；nil 表示尚未确认。
	ActiveWindows []string `json:"active_windows"`
	// LegacyUnconfirmed 限制磁盘中已有但缺少可靠主动确认信息的组；不持久化。
	LegacyUnconfirmed bool   `json:"-"`
	Label             string `json:"label,omitempty"`
	// LastSeen is the last successful quota reading of the group, in Unix
	// seconds. A reading refreshes it even when the group's alerts wait
	// for a plan recheck, so it measures the data, not the notifications.
	LastSeen int64                   `json:"last_seen,omitempty"`
	Windows  map[string]*WindowState `json:"windows"`
}

// Observation is the last observed 5-hour reset of an ignition target.
type Observation struct {
	SeenEpoch  float64  `json:"seen_epoch"`
	ResetEpoch *float64 `json:"reset_epoch,omitempty"`
}

// TargetState is the ignition schedule and failure protection state of one
// ignition target.
type TargetState struct {
	RollingReset              bool         `json:"rolling_reset,omitempty"`
	ResetObservation          *Observation `json:"reset_observation,omitempty"`
	LastSuccessEpoch          float64      `json:"last_success_epoch,omitempty"`
	LastAttemptEpoch          float64      `json:"last_attempt_epoch,omitempty"`
	LastModel                 string       `json:"last_model,omitempty"`
	LastError                 string       `json:"last_error,omitempty"`
	LastFailureEpoch          float64      `json:"last_failure_epoch,omitempty"`
	ConsecutiveFailures       int          `json:"consecutive_failures,omitempty"`
	RetryAtEpoch              float64      `json:"retry_at_epoch,omitempty"`
	CircuitOpenUntilEpoch     float64      `json:"circuit_open_until_epoch,omitempty"`
	CircuitReason             string       `json:"circuit_reason,omitempty"`
	CircuitNotifiedUntilEpoch float64      `json:"circuit_notified_until_epoch,omitempty"`
	// PlanSlotEpoch and PlanDueEpoch are the timetable slot an automatic
	// ignition is planned in and the time planned for it
	// (ignite.Schedule.Plan), which a later reading may move later within
	// the slot but not earlier. ClosedSlotEpoch is a slot given up for the
	// target: a retry or hold ended after its send-by time, so the target
	// waits for the next slot even when the hold is over within the slot's
	// tolerance. Only timetable mode writes these.
	PlanSlotEpoch   float64 `json:"plan_slot_epoch,omitempty"`
	PlanDueEpoch    float64 `json:"plan_due_epoch,omitempty"`
	ClosedSlotEpoch float64 `json:"closed_slot_epoch,omitempty"`
}

// SentEvent is the last notification sent for one scheduled reset.
type SentEvent struct {
	Key string `json:"key"`
	// AnnouncedAt is the announcedAt of the sent post, in Unix seconds.
	AnnouncedAt int64 `json:"announced_at,omitempty"`
	// Content is the notification body in UTC and English without the plans
	// and models, which Key holds, used to tell whether a later post changes
	// anything.
	Content string `json:"content"`
}

// ResetFeedState deduplicates the records of one site that publishes reset
// signals.
type ResetFeedState struct {
	Initialized bool     `json:"initialized,omitempty"`
	SeenKeys    []string `json:"seen_keys,omitempty"`
	// SentEvents lists the scheduled resets already notified, newest first.
	SentEvents []SentEvent `json:"sent_events,omitempty"`
	// Undelivered holds the records delivered only in part, by what their
	// notification says.
	Undelivered    map[string]Delivery `json:"undelivered,omitempty"`
	LastCheckEpoch int64               `json:"last_check_epoch,omitempty"`
}

// AgyIgnitionState records the Antigravity global resets already claimed
// for the one-shot cooldown clearing and ignition of ignition.agy_reset,
// before any of them is acted on. After is the baseline of the first
// successful read (or of the last eviction of Seen): announcements at or
// before it are never acted on, so enabling the switch does not replay an
// old reset. Seen also covers a correction to an announcement that
// changes its time.
type AgyIgnitionState struct {
	After time.Time `json:"after"`
	Seen  []string  `json:"seen,omitempty"`
}

// State is the content of state.json.
type State struct {
	// AbsentSince 记录自哪次成功列出凭证起 CPA 列表不再包含该 auth index
	// （Unix 秒），见 engine 的 retireAbsent。
	AbsentSince map[string]int64        `json:"absent_since,omitempty"`
	Version     int                     `json:"version"`
	Groups      map[string]*GroupState  `json:"groups"`
	Scheduler   map[string]*TargetState `json:"scheduler"`
	// Totals maps "<provider>|<quota group>|<window ID>" to the baseline of
	// the total of that window over several accounts.
	Totals map[string]*TotalState `json:"totals,omitempty"`
	// CodexReset is of Did Codex Reset, AgyReset of Agy Reset.
	CodexReset *ResetFeedState `json:"codex_reset_updates,omitempty"`
	AgyReset   *ResetFeedState `json:"agy_reset_updates,omitempty"`
	// AgyIgnition claims the global resets of ignition.agy_reset; absent
	// in a state.json from before the switch existed, which then starts
	// from a fresh baseline instead of replaying old announcements.
	AgyIgnition *AgyIgnitionState `json:"agy_reset_ignition,omitempty"`
	// CooldownNotices maps an auth index to the end of the stale CPA
	// cooldown that was already notified, in Unix seconds.
	CooldownNotices map[string]int64 `json:"cooldown_notices,omitempty"`
	// StaleNotices maps an auth index to the last_seen of the quota data
	// its stale-data notification was sent for, in Unix seconds. A new
	// reading clears it, so a later stale episode notifies again.
	StaleNotices map[string]int64 `json:"stale_notices,omitempty"`
	// Language is the notification language, the Management Center language
	// last reported by the management page.
	Language string `json:"language,omitempty"`
	// Plans maps an auth index to the plan last read for the account.
	Plans map[string]*PlanState `json:"plans,omitempty"`
	// Credentials maps an auth index to the credential problem of the
	// account, see CredentialState.
	Credentials map[string]*CredentialState `json:"credentials,omitempty"`
}

// CredentialState is a credential problem of one account: the provider
// rejected the credential (reason "auth") or disabled the account
// ("suspended"). Ignition stays paused while it lasts, and it is notified
// once. See internal/engine/credential.go.
type CredentialState struct {
	// Reason is "auth" or "suspended", empty when the account has no
	// problem.
	Reason    string `json:"reason,omitempty"`
	Status    string `json:"status,omitempty"`
	Code      string `json:"code,omitempty"`
	Summary   string `json:"summary,omitempty"`
	AppealURL string `json:"appeal_url,omitempty"`
	// Source is "ignite" or "query", whichever found the problem, and
	// Group the quota group key of its event, which its notification
	// carries too.
	Source string `json:"source,omitempty"`
	Group  string `json:"group,omitempty"`
	// Since is when the problem was found, in Unix seconds.
	Since int64 `json:"since,omitempty"`
	// Fingerprint identifies the credential the problem was found with; a
	// different one, after logging in again, lets ignition try again.
	Fingerprint string `json:"fingerprint,omitempty"`
	// Changed is set when the credential differs from Fingerprint.
	Changed bool `json:"changed,omitempty"`
	// Ignited is set when an ignition failed with a problem of this
	// credential, also one a query found first. Only a successful ignition
	// ends such a problem, not a working query; a problem of another reason
	// that replaces it keeps the flag until the credential changes.
	Ignited bool `json:"ignited,omitempty"`
	// Notice is the notification still to send: "problem" or "restored",
	// empty when there is none. NoticeAt is when it became due, and
	// Notified tells whether the problem notification was delivered.
	Notice   string `json:"notice,omitempty"`
	NoticeAt int64  `json:"notice_at,omitempty"`
	Notified bool   `json:"notified,omitempty"`
	// QueryFingerprint, QueryReason, QuerySince and QueryCount count the
	// quota queries in a row that failed with a credential problem not
	// confirmed yet, for one credential: another login starts the count
	// again.
	QueryFingerprint string `json:"query_fingerprint,omitempty"`
	QueryReason      string `json:"query_reason,omitempty"`
	QuerySince       int64  `json:"query_since,omitempty"`
	QueryCount       int    `json:"query_count,omitempty"`
}

// Credential returns the credential state of authIndex, creating it when
// missing.
func (s *State) Credential(authIndex string) *CredentialState {
	if s.Credentials == nil {
		s.Credentials = map[string]*CredentialState{}
	}
	c, ok := s.Credentials[authIndex]
	if !ok || c == nil {
		c = &CredentialState{}
		s.Credentials[authIndex] = c
	}
	return c
}

// PlanState is the raw plan value of one account, see providers.PlanOf.
type PlanState struct {
	Plan string `json:"plan,omitempty"`
	// Checked is when the plan was last requested on its own, in Unix
	// seconds, for providers whose usage response does not state it. A
	// failed recheck is kept earlier than it was sent, so that the next
	// request follows sooner than a day later.
	Checked int64 `json:"checked,omitempty"`
	// Windows lists the quota windows of the last active query.
	Windows string `json:"windows,omitempty"`
	// RecheckUntil is when the plan stops being requested with every active
	// query after the windows changed, in Unix seconds.
	RecheckUntil int64 `json:"recheck_until,omitempty"`
	// Notice is a plan change notification not delivered yet.
	Notice *PlanNotice `json:"notice,omitempty"`
}

// PlanNotice is a plan change, kept until its notification is delivered.
type PlanNotice struct {
	From string `json:"from"`
	To   string `json:"to"`
	// At is when the change was seen, in Unix seconds.
	At int64 `json:"at"`
}

// PlanFor returns the plan state of authIndex, creating it when missing.
func (s *State) PlanFor(authIndex string) *PlanState {
	if s.Plans == nil {
		s.Plans = map[string]*PlanState{}
	}
	plan, ok := s.Plans[authIndex]
	if !ok || plan == nil {
		plan = &PlanState{}
		s.Plans[authIndex] = plan
	}
	return plan
}

// CooldownNotice records that the stale cooldown of authIndex ending at
// until was notified.
func (s *State) CooldownNotice(authIndex string, until int64) {
	if s.CooldownNotices == nil {
		s.CooldownNotices = map[string]int64{}
	}
	s.CooldownNotices[authIndex] = until
}

// StaleNotice records that the stale-data notification of authIndex was
// sent for the quota data last seen at lastSeen.
func (s *State) StaleNotice(authIndex string, lastSeen int64) {
	if s.StaleNotices == nil {
		s.StaleNotices = map[string]int64{}
	}
	s.StaleNotices[authIndex] = lastSeen
}

// NewState returns an empty state.
func NewState() *State {
	return &State{
		Version:   1,
		Groups:    map[string]*GroupState{},
		Scheduler: map[string]*TargetState{},
	}
}

func (s *State) ensure() {
	if s.Version == 0 {
		s.Version = 1
	}
	if s.Groups == nil {
		s.Groups = map[string]*GroupState{}
	}
	if s.Scheduler == nil {
		s.Scheduler = map[string]*TargetState{}
	}
	for key, group := range s.Groups {
		if group == nil {
			s.Groups[key] = &GroupState{Windows: map[string]*WindowState{}}
		} else if group.Windows == nil {
			group.Windows = map[string]*WindowState{}
		}
	}
}

// Group returns the state of group key, creating it when missing.
func (s *State) Group(key string) *GroupState {
	s.ensure()
	group, ok := s.Groups[key]
	if !ok {
		group = &GroupState{Windows: map[string]*WindowState{}}
		s.Groups[key] = group
	}
	return group
}

// Target returns the state of ignition target id, creating it when missing.
func (s *State) Target(id string) *TargetState {
	s.ensure()
	target, ok := s.Scheduler[id]
	if !ok || target == nil {
		target = &TargetState{}
		s.Scheduler[id] = target
	}
	return target
}

// StateFile reads and writes state.json. Writes go to a synced temporary
// file with a random name that replaces the old file, so a crash never
// leaves a partly written state.
type StateFile struct {
	Path string
	mu   sync.Mutex
}

// renameFile is os.Rename; tests replace it to make moving a corrupt file
// fail.
var renameFile = os.Rename

// Load reads the state. A missing file yields an empty state and fresh=true.
// A file that cannot be read yields a nil state and an error wrapping
// ErrStateUnreadable: the caller must not save over it. A file that cannot
// be parsed is renamed aside to <path>.corrupt-<time> and yields an empty
// state, fresh=true and an error wrapping ErrStateCorrupt that names the
// copy; when the rename fails the file is left in place and the error wraps
// ErrStateUnreadable instead.
func (f *StateFile) Load() (state *State, fresh bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := os.ReadFile(f.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return NewState(), true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读取状态文件失败: %w: %w", ErrStateUnreadable, err)
	}
	state = NewState()
	if err := json.Unmarshal(raw, state); err != nil {
		backup := f.Path + ".corrupt-" + time.Now().Format("20060102-150405.999999999")
		if renameErr := renameFile(f.Path, backup); renameErr != nil {
			return nil, false, fmt.Errorf("状态文件无法解析（%v），改名为 %s 也失败: %w: %w", err, backup, ErrStateUnreadable, renameErr)
		}
		return NewState(), true, fmt.Errorf("状态文件无法解析，原文件已改名为 %s，已重建: %w: %w", backup, ErrStateCorrupt, err)
	}
	state.ensure()
	state.restoreActiveWindows()
	return state, false, nil
}

// restoreActiveWindows 只信任成功主动查询写入的非空 plans.windows。
// 通知基线、Rebase 和点火观测都不能证明当前窗口仍然存在。
func (s *State) restoreActiveWindows() {
	for key, group := range s.Groups {
		if group.ActiveWindows != nil {
			continue
		}
		group.LegacyUnconfirmed = true
		parts := strings.SplitN(key, ":", 3)
		if len(parts) != 3 {
			continue
		}
		plan := s.Plans[parts[1]]
		if plan == nil || plan.Windows == "" {
			continue
		}
		windows := []string{}
		valid := true
		for _, entry := range strings.Split(plan.Windows, "\n") {
			name, id, ok := strings.Cut(entry, "|")
			if !ok || name == "" || id == "" || strings.Contains(id, "|") {
				valid = false
				break
			}
			if name == parts[2] {
				windows = append(windows, id)
			}
		}
		if valid {
			group.ActiveWindows = windows
			group.LegacyUnconfirmed = false
			for id, ws := range group.Windows {
				if ws != nil && !slices.Contains(windows, id) {
					ws.Rebase = true
				}
			}
		}
	}
}

// Save writes state atomically: a temporary file with a random name in the
// same directory, synced to disk, then renamed over the old file.
func (f *StateFile) Save(state *State) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(f.Path, ".state-*.json", raw)
}

// writeFileAtomic replaces the file at path with raw, by way of a synced
// temporary file in the same directory named after pattern.
func writeFileAtomic(path, pattern string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
