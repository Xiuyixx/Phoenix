package notify

import (
	"fmt"
	"strings"
	"time"
)

// Notification languages. The management page reports the language of the
// Management Center, and notifications use the last one reported; Chinese
// is used until a page has reported one.
const (
	LangZH = "zh"
	LangEN = "en"
)

// NormalizeLang maps a Management Center language such as "zh-CN" or "en"
// to a notification language. Chinese variants map to Chinese and every
// other language to English, the languages the texts exist in.
func NormalizeLang(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" || strings.HasPrefix(value, "zh") {
		return LangZH
	}
	return LangEN
}

// weekdays holds the short weekday names per language, Sunday first, as
// the page shows them.
var weekdays = map[string][7]string{
	LangZH: {"周日", "周一", "周二", "周三", "周四", "周五", "周六"},
	LangEN: {"Sun", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat"},
}

// FormatTime formats t in loc as every notification shows a date and
// time: month/day, weekday and time, such as "11/23 周一 03:00" or
// "11/23 Mon 03:00", the way the page shows them. A language without
// weekday names uses Chinese, like T.
func FormatTime(t time.Time, loc *time.Location, lang string) string {
	names, ok := weekdays[lang]
	if !ok {
		names = weekdays[LangZH]
	}
	local := t.In(loc)
	return local.Format("01/02") + " " + names[local.Weekday()] + " " + local.Format("15:04")
}

// texts holds every notification text per language. A new language adds a
// column here and a dictionary on the page.
var texts = map[string]map[string]string{
	LangZH: {
		"due":                  "可刷新",
		"window_line":          "%s：%s",
		"window_line_reset":    "%s：%s | %s | %s",
		"recovered":            "✅ %s · %s 已恢复",
		"previous_cycle":       "上周期剩余：%s",
		"reset_reminder":       "⏰ %s · %s 重置提醒",
		"cooldown_title":       "⚠️ %s 额度已恢复，CPA 仍在冷却",
		"cooldown_body":        "CPA 把这个账号冷却到 %s，期间的请求和点火都会被拒绝。在 CPA 管理中心清除这个账号的冷却后恢复。",
		"circuit_title":        "⚠️ %s 点火已暂停",
		"circuit_body":         "连续或高风险错误触发保护，停止自动重试到 %s。\n%s",
		"stale_title":          "⚠️ %s 额度数据已过期",
		"stale_body":           "额度查询连续失败，数据停留在 %s，请检查账号。",
		"plan_title":           "🎫 %s · 套餐 %s → %s",
		"plan_body":            "这个账号的额度提醒按新套餐的额度重新开始。",
		"credential_title":     "🔑 %s 凭证失效",
		"credential_fix":       "重新登录或更新凭证后自动恢复。",
		"suspended_title":      "⛔ %s 账号已停用",
		"suspended_reason":     "账号已被停用，需要申诉",
		"rate_limited_title":   "⏳ %s 被限流",
		"rate_limited_until":   "自动点火暂停到 %s。",
		"credential_ok_title":  "✅ %s 凭证已恢复",
		"credential_ok_query":  "额度查询恢复正常。",
		"credential_ok_ignite": "点火成功，自动点火已恢复。",
		"line_source":          "来源：%s",
		"line_appeal":          "申诉：%s",
		"source_ignite":        "点火",
		"source_query":         "额度查询",
		"test_title":           "🧪 Phoenix 测试推送",
		"test_body":            "Telegram 通知配置测试成功。",
		"reset_global":         "全局重置",
		"reset_five_hour":      "5 小时额度",
		"reset_weekly":         "周额度",
		"reset_banked":         "重置卡",
		"reset_both":           "全局重置 + 重置卡",
		"reset_other":          "重置",
		"plans_all":            "全部套餐",
		"models_all":           "全部模型",
		"models_third_party":   "第三方模型",
		"reset_scheduled":      "📅 %s %s已排期",
		"reset_rescheduled":    "📅 %s %s排期更新",
		"reset_done":           "✅ %s %s已完成",
		"reset_credited":       "✅ %s %s已到账",
		"line_expected":        "预计：%s",
		"schedule_range":       "%s～%s",
		"schedule_before":      "%s 前",
		"line_time":            "时间：%s",
		"line_confidence":      "置信度：%s",
		"line_scope":           "范围：%s",
		"line_models":          "模型：%s",
		"reset_signal":         "%s 发布了新的重置信号",
		"total_label":          "%s 合计",
		"total_recovered":      "✅ %s · %s 已恢复到 %s",
		"total_reminder_part":  "⏰ %s · %s 部分账号即将重置",
		"total_reminder_all":   "⏰ %s · %s 各账号即将重置",
		"total_remaining":      "合计剩余：%s（%d 个账号加权平均）",
		"total_previous":       "恢复前合计剩余：%s",
		"total_next":           "下一个账号重置：%s | %s",
		"total_due_part":       "%d 个账号中有 %d 个即将重置，合计只恢复一部分：",
		"total_due_all":        "%d 个账号各自的重置时间：",
		"total_due":            "%s | %s",
		"forecast":             "预计恢复（期间没有新用量时）：",
		"forecast_one":         "%s 预计恢复：%s",
		"forecast_step":        "%s（%s）到 %s",
		"forecast_more":        "之后还有 %d 个恢复阶段",
		"forecast_part":        "部分账号的恢复时间未知，未计入",
		"forecast_unknown":     "预计恢复时间未知",
		"forecast_one_unknown": "%s 预计恢复时间未知",
		"wait":                 "%s后",
		"wait_days":            "%d 天",
		"wait_hours":           "%d 小时",
		"wait_minutes":         "%d 分钟",
	},
	LangEN: {
		"due":                  "due",
		"window_line":          "%s: %s",
		"window_line_reset":    "%s: %s | %s | %s",
		"recovered":            "✅ %s · %s recovered",
		"previous_cycle":       "Left last cycle: %s",
		"reset_reminder":       "⏰ %s · %s resets soon",
		"cooldown_title":       "⚠️ %s quota is back, CPA still cooling down",
		"cooldown_body":        "CPA cools this account down until %s and rejects requests and ignition until then. Clear the cooldown of this account in the CPA Management Center.",
		"circuit_title":        "⚠️ %s ignition paused",
		"circuit_body":         "Repeated or high-risk errors tripped the protection; automatic retries stop until %s.\n%s",
		"stale_title":          "⚠️ %s quota data is stale",
		"stale_body":           "Quota queries keep failing; the data is from %s. Check the account.",
		"plan_title":           "🎫 %s · plan %s → %s",
		"plan_body":            "Quota alerts of this account start over with the quota of the new plan.",
		"credential_title":     "🔑 %s credential invalid",
		"credential_fix":       "Monitoring and ignition resume after you log in again or update the credential.",
		"suspended_title":      "⛔ %s account suspended",
		"suspended_reason":     "the account was suspended; an appeal is required",
		"rate_limited_title":   "⏳ %s rate limited",
		"rate_limited_until":   "Automatic ignition paused until %s.",
		"credential_ok_title":  "✅ %s credential works again",
		"credential_ok_query":  "Quota queries work again.",
		"credential_ok_ignite": "Ignition succeeded; automatic ignition resumed.",
		"line_source":          "Source: %s",
		"line_appeal":          "Appeal: %s",
		"source_ignite":        "ignition",
		"source_query":         "quota query",
		"test_title":           "🧪 Phoenix test notification",
		"test_body":            "Telegram notifications are set up correctly.",
		"reset_global":         "global reset",
		"reset_five_hour":      "5-hour quota",
		"reset_weekly":         "weekly quota",
		"reset_banked":         "reset card",
		"reset_both":           "global reset + reset card",
		"reset_other":          "reset",
		"plans_all":            "all plans",
		"models_all":           "all models",
		"models_third_party":   "third-party models",
		"reset_scheduled":      "📅 %s %s scheduled",
		"reset_rescheduled":    "📅 %s %s schedule updated",
		"reset_done":           "✅ %s %s done",
		"reset_credited":       "✅ %s %s credited",
		"line_expected":        "Expected: %s",
		"schedule_range":       "%s–%s",
		"schedule_before":      "by %s",
		"line_time":            "Time: %s",
		"line_confidence":      "Confidence: %s",
		"line_scope":           "Plans: %s",
		"line_models":          "Models: %s",
		"reset_signal":         "%s published a new reset signal",
		"total_label":          "%s total",
		"total_recovered":      "✅ %s · %s recovered to %s",
		"total_reminder_part":  "⏰ %s · %s resets soon for some accounts",
		"total_reminder_all":   "⏰ %s · %s resets soon for each account",
		"total_remaining":      "Total remaining: %s (weighted average of %d accounts)",
		"total_previous":       "Total before the recovery: %s",
		"total_next":           "Next account reset: %s | %s",
		"total_due_part":       "%[2]d of %[1]d accounts reset soon; the total recovers only in part:",
		"total_due_all":        "Reset times of the %d accounts:",
		"total_due":            "%s | %s",
		"forecast":             "Expected recovery, without new use:",
		"forecast_one":         "%s expected recovery: %s",
		"forecast_step":        "%s (%s) to %s",
		"forecast_more":        "%d more steps follow",
		"forecast_part":        "The recovery of some accounts is not known and not counted",
		"forecast_unknown":     "Expected recovery: unknown",
		"forecast_one_unknown": "%s expected recovery: unknown",
		"wait":                 "in %s",
		"wait_days":            "%dd",
		"wait_hours":           "%dh",
		"wait_minutes":         "%dm",
	},
}

// T returns the text for key in lang, formatted with args.
func T(lang, key string, args ...any) string {
	table, ok := texts[lang]
	if !ok {
		table = texts[LangZH]
	}
	format, ok := table[key]
	if !ok {
		format = texts[LangZH][key]
	}
	if len(args) == 0 {
		return format
	}
	return fmt.Sprintf(format, args...)
}
