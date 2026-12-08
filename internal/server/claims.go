package server

import (
	"strings"

	"github.com/Yorha9e/qaq-agent/internal/config"
	"github.com/Yorha9e/qaq-agent/internal/model"
)

// Claims 是 Bearer token 解析出的身份声明（对应设计 §3.5）。
// 可见性谓词单一定义、服务端硬执行；与 credit 软评分正交。
type Claims struct {
	Identity string
	Projects []string
	Orgs     []string
	// Global 显式允许写 global 层（默认否）——全局基座写入必须显式授权。
	Global bool
	// All 内部全权（seed/维护路径），绕过可见性与写门槛。
	All bool
}

// SystemClaims 是服务端内部路径（seed/重建索引）用的全权 claims。
func SystemClaims() Claims {
	return Claims{Identity: "system", Global: true, All: true}
}

func (c Claims) hasProject(p string) bool {
	for _, x := range c.Projects {
		if x == p {
			return true
		}
	}
	return false
}

func (c Claims) hasOrg(o string) bool {
	for _, x := range c.Orgs {
		if x == o {
			return true
		}
	}
	return false
}

// CanSee 可见性谓词：global 全员可见；project:X 需在 projects；org:D 需在 orgs。
func (c Claims) CanSee(scope, projectID string) bool {
	if c.All {
		return true
	}
	switch {
	case scope == "" || scope == model.ScopeGlobal:
		return true
	case strings.HasPrefix(scope, model.ScopeProjPfx):
		return c.hasProject(strings.TrimPrefix(scope, model.ScopeProjPfx))
	case strings.HasPrefix(scope, model.ScopeOrgPfx):
		return c.hasOrg(strings.TrimPrefix(scope, model.ScopeOrgPfx))
	default:
		// 兜底：按 project_id 判
		return projectID == "" || c.hasProject(projectID)
	}
}

// CanWrite 写路径（entries upsert/edit）门槛：至少能看见该项目。
// 演示期不细分读写 ACL（条目级 ACL = 演进）。
func (c Claims) CanWrite(projectID string) bool {
	return c.CanWriteScope(scopeForProject(projectID), projectID)
}

// CanWriteScope 写门槛：项目层=可见即可写；global 层必须显式授权（Global=true）。
func (c Claims) CanWriteScope(scope, projectID string) bool {
	if c.All {
		return true
	}
	if scope == "" || scope == model.ScopeGlobal {
		return c.Global
	}
	return c.CanSee(scope, projectID)
}

// CanWriteAnyScope 报告该身份是否在**至少一个**已授权 scope 具备写权限。
//
// 用途：scope-less（legacy）反馈没有 target scope 可校验，只能退化为
// 「至少有一个已授权 scope」——否则任何有效 token 都能往事件链写反馈。
func (c Claims) CanWriteAnyScope() bool {
	if c.All || c.Global {
		return true
	}
	return len(c.Projects) > 0 || len(c.Orgs) > 0
}

// CanSeeAnyScope 报告该身份是否至少能看到一个受治理的 scope 面。
//
// 用途：legacy 反馈里的 gap 只登记不改变状态，门槛是可见性而非写权限。
func (c Claims) CanSeeAnyScope() bool {
	if c.All || c.Global {
		return true
	}
	return len(c.Projects) > 0 || len(c.Orgs) > 0
}

func scopeForProject(projectID string) string {
	if projectID == "" {
		return model.ScopeGlobal
	}
	return model.ScopeProjPfx + projectID
}

// TokenIndex 是 token→claims 的查找表。
type TokenIndex struct {
	byToken map[string]Claims
}

// NewTokenIndex 建表。
func NewTokenIndex(tokens []config.TokenConfig) *TokenIndex {
	idx := &TokenIndex{byToken: map[string]Claims{}}
	for _, t := range tokens {
		idx.byToken[t.Token] = Claims{
			Identity: t.Identity, Projects: t.Projects, Orgs: t.Orgs, Global: t.Global,
		}
	}
	return idx
}

// Lookup 查 token；不存在返回 (Claims{}, false)。
func (ti *TokenIndex) Lookup(token string) (Claims, bool) {
	c, ok := ti.byToken[token]
	return c, ok
}
