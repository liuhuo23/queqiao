package server

import (
	"context"
	"sync"
	"time"
)

// stateHub 把状态变更广播给管理台 SSE 订阅者。
//
// 订阅通道只保存一个待处理信号（容量 1）：高频变更（流量/心跳）不会堆积，
// 前端每次收到信号都会拉取最新快照，天然合并中间状态。
type stateHub struct {
	mu     sync.Mutex
	nextID int
	subs   map[int]chan struct{}
}

func newStateHub() *stateHub {
	return &stateHub{subs: map[int]chan struct{}{}}
}

func (h *stateHub) subscribe(ctx context.Context) <-chan struct{} {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	id := h.nextID
	h.nextID++
	h.subs[id] = ch
	h.mu.Unlock()

	go func() {
		<-ctx.Done()
		h.mu.Lock()
		delete(h.subs, id)
		h.mu.Unlock()
	}()
	return ch
}

func (h *stateHub) notify() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// ruleHealth 是 Agent 上报的本地服务可达性快照。
type ruleHealth struct {
	Known   bool
	Healthy bool
	Error   string
	At      time.Time
}

func (t *tunnelManager) setRuleHealth(ruleID string, healthy bool, errMsg string, known bool) {
	t.health.Store(ruleID, ruleHealth{Known: known, Healthy: healthy, Error: errMsg, At: time.Now().UTC()})
}

func (t *tunnelManager) ruleHealth(ruleID string) (ruleHealth, bool) {
	v, ok := t.health.Load(ruleID)
	if !ok {
		return ruleHealth{}, false
	}
	return v.(ruleHealth), true
}

func (t *tunnelManager) clearRuleHealth(ruleID string) {
	t.health.Delete(ruleID)
}
