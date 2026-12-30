package engine

import (
	"strings"
	"time"
)

// CPA 暂时没有列出凭证时仍保留通知基线、点火保护和套餐。只用成功读到的
// 原始凭证列表判断缺席：在 CPA 中停用凭证、关闭监控或服务都不算删除，
// 只有列表里连续 absentRetention 没有该 auth index 才清理其状态。
const absentRetention = 40 * 24 * time.Hour

// 组键为 provider:authIndex:provider:group，authIndex 也可能含冒号。
// 无法判断归属的旧键不参与清理。
func groupAuthIndex(key string) string {
	provider, rest, ok := strings.Cut(key, ":")
	if ok && provider != "" {
		if i := strings.LastIndex(rest, ":"+provider+":"); i > 0 {
			return rest[:i]
		}
	}
	return ""
}

// retireAbsent 由 loadCreds 在成功读到凭证列表后调用，present 是原始列表
// 中的 auth index 集合。调用方持有 mu。
func (e *Engine) retireAbsent(present map[string]bool) {
	st := e.state
	if st == nil {
		return
	}
	now := e.now()
	expired := map[string]bool{}
	for authIndex, since := range st.AbsentSince {
		switch {
		case present[authIndex] || since > now.Unix():
			delete(st.AbsentSince, authIndex)
			e.dirty = true
		case now.Sub(time.Unix(since, 0)) >= absentRetention:
			expired[authIndex] = true
		}
	}
	mark := func(authIndex string) {
		if authIndex == "" || present[authIndex] {
			return
		}
		if _, ok := st.AbsentSince[authIndex]; ok {
			return
		}
		if st.AbsentSince == nil {
			st.AbsentSince = map[string]int64{}
		}
		st.AbsentSince[authIndex] = now.Unix()
		e.dirty = true
	}
	for authIndex := range st.Plans {
		mark(authIndex)
	}
	for authIndex := range st.Credentials {
		mark(authIndex)
	}
	for authIndex := range st.CooldownNotices {
		mark(authIndex)
	}
	for authIndex := range st.StaleNotices {
		mark(authIndex)
	}
	for key := range st.Groups {
		authIndex := groupAuthIndex(key)
		mark(authIndex)
		if expired[authIndex] {
			delete(st.Groups, key)
			e.forgetGroupSamples(key)
		}
	}
	for key := range st.Scheduler {
		authIndex := groupAuthIndex(key)
		mark(authIndex)
		if expired[authIndex] {
			delete(st.Scheduler, key)
			e.forgetGroupSamples(key)
		}
	}
	for authIndex := range expired {
		delete(st.AbsentSince, authIndex)
		delete(st.Plans, authIndex)
		delete(st.Credentials, authIndex)
		delete(st.CooldownNotices, authIndex)
		delete(st.StaleNotices, authIndex)
		delete(e.credProblems, authIndex)
		delete(e.plans, authIndex)
		delete(e.credNoticeTried, authIndex)
		delete(e.passiveAt, authIndex)
		delete(e.activeAt, authIndex)
		delete(e.probed, authIndex)
		delete(e.fableSeen, authIndex)
		e.dirty = true
	}
}

// forgetGroupSamples drops the in-memory sample and refusal marks of a
// retired group. The caller holds mu.
func (e *Engine) forgetGroupSamples(key string) {
	for sampleKey := range e.lastSample {
		if strings.HasPrefix(sampleKey, key+"|") {
			delete(e.lastSample, sampleKey)
		}
	}
	for sampleKey := range e.pendingSamp {
		if strings.HasPrefix(sampleKey, key+"|") {
			delete(e.pendingSamp, sampleKey)
		}
	}
	for refusedKey := range e.refused {
		if strings.HasPrefix(refusedKey, key+"\x00") {
			delete(e.refused, refusedKey)
		}
	}
}
