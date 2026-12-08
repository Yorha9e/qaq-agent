package feishu

import (
	"sync"
)

// Bindings 管理 群(chat_id) → 项目域(project_id) 绑定（P0 归属来源之一）。
// 来源：config [feishu.chat_bindings] 静态映射 + 运行期动态记录（首见未绑定
// chat_id 记日志待绑定；也可由交互显式确认后沉淀）。
type Bindings struct {
	mu        sync.RWMutex
	static    map[string]string   // config 映射（只读）
	dynamic   map[string]string   // 运行期确认/登记的绑定
	unbound   map[string]bool     // 首见但未绑定（已记过日志）的 chat_id
	onUnbound func(chatID string) // 首见未绑定回调（记日志待绑定）
}

// NewBindings 建绑定器。static 为 config 映射；onUnbound 首见未绑定回调（可空）。
func NewBindings(static map[string]string, onUnbound func(chatID string)) *Bindings {
	b := &Bindings{
		static:    map[string]string{},
		dynamic:   map[string]string{},
		unbound:   map[string]bool{},
		onUnbound: onUnbound,
	}
	for k, v := range static {
		if k != "" && v != "" {
			b.static[k] = v
		}
	}
	return b
}

// Resolve 取 chat_id 绑定的项目域（无则空串）。首见未绑定触发一次 onUnbound 回调。
func (b *Bindings) Resolve(chatID string) string {
	if chatID == "" {
		return ""
	}
	b.mu.RLock()
	p, ok := b.dynamic[chatID]
	if !ok {
		p, ok = b.static[chatID]
	}
	already := b.unbound[chatID]
	b.mu.RUnlock()
	if ok && p != "" {
		return p
	}
	// 未绑定：首见记一次日志待绑定
	b.mu.Lock()
	if !b.unbound[chatID] {
		b.unbound[chatID] = true
		cb := b.onUnbound
		b.mu.Unlock()
		if cb != nil {
			cb(chatID)
		}
	} else {
		b.mu.Unlock()
	}
	_ = already
	return ""
}

// Set 运行期登记/确认一个绑定（交互显式选择项目后沉淀）。
func (b *Bindings) Set(chatID, project string) {
	if chatID == "" || project == "" {
		return
	}
	b.mu.Lock()
	b.dynamic[chatID] = project
	delete(b.unbound, chatID)
	b.mu.Unlock()
}

// All 返回当前全部生效绑定（static 被 dynamic 覆盖），供观测/导出。
func (b *Bindings) All() map[string]string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := map[string]string{}
	for k, v := range b.static {
		out[k] = v
	}
	for k, v := range b.dynamic {
		out[k] = v
	}
	return out
}

// PendingUnbound 返回已记日志待绑定的 chat_id 列表。
func (b *Bindings) PendingUnbound() []string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]string, 0, len(b.unbound))
	for k := range b.unbound {
		out = append(out, k)
	}
	return out
}
