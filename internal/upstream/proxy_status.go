package upstream

import (
	"sort"
	"strings"
)

// ProxyAccountStatus 是单个身份的出口观测快照。
//
// 全部字段来自本地缓存：出口 IP 只在别处探测过才有值，冷却到期时刻过期即
// 视为零。面板想「看看现在出口是什么」时不该顺带把整池代理打一遍。
type ProxyAccountStatus struct {
	UID      string `json:"uid"`
	Source   string `json:"source"`
	EgressIP string `json:"egress_ip"`
	// EgressCheckedAt 是上次探测成功的时刻（unix 秒），未探测过为 0。
	EgressCheckedAt int64 `json:"egress_checked_at"`
	// FailCooldownTill 是「代理失败冷却」到期时刻（unix 秒），不在冷却里为 0。
	FailCooldownTill int64 `json:"fail_cooldown_till"`
}

// ProxyStatus 是代理子系统的只读快照。
type ProxyStatus struct {
	Enabled bool `json:"enabled"`
	// Scope 是配置原值（可能为空/未知），ScopeEffective 是归一后的档位。
	Scope          string `json:"scope"`
	ScopeEffective string `json:"scope_effective"`
	// Template 是脱敏后的模板（密码替换成 ***，{account} 保留）。
	Template string `json:"template"`
	// LoginIdentity 是 scope=all 下无账号请求所用的固定身份，便于对日志。
	LoginIdentity string `json:"login_identity"`
	// DegradedTill 是池级降级到期时刻（unix 秒），未降级为 0。
	DegradedTill int64                `json:"degraded_till"`
	Accounts     []ProxyAccountStatus `json:"accounts"`
}

// ProxyStatus 返回代理出口的只读快照。
//
// uids 为空表示「池内全部身份」——proxyManager 不认识账号池，能给出的就是
// 它见过的身份（探测过出口的 + 失败过的），这正是排障时想知道的那批。
//
// 这个函数**绝不发网络请求**：面板一刷新就打一发出口探测，等于把 11 条隧道
// 各撞一遍，还会把 TTL 里的缓存算成「刚测过」。要刷新出口请显式调 EgressIP。
func (c *Client) ProxyStatus(uids []string) ProxyStatus {
	if c == nil || c.proxy == nil {
		return ProxyStatus{LoginIdentity: loginIdentity, Accounts: []ProxyAccountStatus{}}
	}
	m := c.proxy
	st := ProxyStatus{LoginIdentity: loginIdentity, Accounts: []ProxyAccountStatus{}}
	st.Enabled = m.usable()

	m.mu.RLock()
	cfg := m.cfg
	m.mu.RUnlock()

	st.Scope = cfg.Scope
	st.ScopeEffective = cfg.scopeMode()
	st.Template = redactProxyTemplate(cfg.Template)
	if until := m.degradedUntil(); !until.IsZero() {
		st.DegradedTill = until.Unix()
	}

	ids := identityList(uids)
	if len(ids) == 0 {
		ids = m.knownIdentities()
	}
	for _, uid := range ids {
		item := ProxyAccountStatus{
			UID:      uid,
			Source:   m.sourceOf(uid),
			EgressIP: m.cachedEgress(uid),
		}
		m.mu.RLock()
		if e, ok := m.egress[uid]; ok && !e.at.IsZero() {
			item.EgressCheckedAt = e.at.Unix()
		}
		m.mu.RUnlock()
		if until := m.failCooldownUntil(uid); !until.IsZero() {
			item.FailCooldownTill = until.Unix()
		}
		st.Accounts = append(st.Accounts, item)
	}
	return st
}

// knownIdentities 返回代理子系统见过的全部身份（探测过的与失败过的并集）。
func (m *proxyManager) knownIdentities() []string {
	seen := map[string]bool{}
	m.mu.RLock()
	for uid := range m.egress {
		if uid != "" {
			seen[uid] = true
		}
	}
	m.mu.RUnlock()
	m.failMu.Lock()
	for uid := range m.failedAt {
		if uid != "" {
			seen[uid] = true
		}
	}
	m.failMu.Unlock()
	out := make([]string, 0, len(seen))
	for uid := range seen {
		out = append(out, uid)
	}
	sort.Strings(out)
	return out
}

// identityList 清洗调用方给的 uid 列表：去空白、去重、丢空串，保持输入顺序。
func identityList(uids []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(uids))
	for _, uid := range uids {
		uid = strings.TrimSpace(uid)
		if uid == "" || seen[uid] {
			continue
		}
		seen[uid] = true
		out = append(out, uid)
	}
	return out
}

// redactProxyTemplate 把模板里的密码换成 ***，保留 {account} 与整体结构。
//
// 不逐字返回配置原文：模板里带代理供应商的密码，而 ProxyStatus 是会给面板
// 与日志复用的结构。也不走 url.UserPassword 重建——它会把 *** 百分号转义成
// %2A%2A%2A，看起来像另一个密码。
func redactProxyTemplate(tpl string) string {
	tpl = strings.TrimSpace(tpl)
	if tpl == "" {
		return ""
	}
	schemeEnd := strings.Index(tpl, "://")
	if schemeEnd < 0 {
		return tpl
	}
	credStart := schemeEnd + 3
	at := strings.LastIndex(tpl, "@")
	if at <= credStart {
		// 没有 userinfo（如 socks5://host:port）或形状异常：原样返回。
		return tpl
	}
	cred := tpl[credStart:at]
	colon := strings.Index(cred, ":")
	if colon < 0 {
		return tpl
	}
	return tpl[:credStart] + cred[:colon] + ":***" + tpl[at:]
}
