package yandex

import (
	"fmt"
	"time"
)

const (
	// пауза после отказа всех размещений, удваивается до backoffMax;
	// backoffMax же — сколько ждём исхода пробного инстанса
	backoffMin = 10 * time.Second
	backoffMax = 5 * time.Minute
)

// admit решает, сколько инстансов можно запросить сейчас: во время паузы —
// ни одного, после неё — один пробный, пока какой-нибудь инстанс не поднимется.
func (g *InstanceGroup) admit(delta int) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.failures == 0 {
		return delta, nil
	}

	now := g.now()
	if now.Before(g.retryAt) {
		return 0, fmt.Errorf("backing off after %d failed attempts, next attempt in %s: %w",
			g.failures, g.retryAt.Sub(now).Round(time.Second), g.lastErr)
	}
	if now.Before(g.probeUntil) {
		return 0, nil
	}

	g.probeUntil = now.Add(backoffMax)
	g.log.Info("requesting a probe instance after failures", "failures", g.failures)
	return 1, nil
}

// fail считает отказ и откладывает следующую попытку. Отказы внутри уже идущей
// паузы не считаются: пачка инстансов, упавших разом, — один отказ.
func (g *InstanceGroup) fail(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	if now.Before(g.retryAt) {
		return
	}

	g.failures++
	// сдвиг ограничен, чтобы не переполнить Duration
	delay := min(backoffMin<<min(g.failures-1, 8), backoffMax)
	g.retryAt = now.Add(delay)
	g.probeUntil = time.Time{}
	g.lastErr = err

	g.log.Warn("instance creation failed, backing off", "failures", g.failures, "for", delay, "error", err)
}

// tryNextPlacement — после отказа одного размещения: если есть другое, которое
// недавно не отказывало, пауза не нужна, и следующий Increase идёт сразу туда,
// не дожидаясь исхода прежнего пробного инстанса.
func (g *InstanceGroup) tryNextPlacement() bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	now := g.now()
	for _, p := range g.placements {
		if !now.Before(g.exhaustedUntil[p]) {
			g.probeUntil = time.Time{}
			return true
		}
	}
	return false
}

// endPause обрывает паузу; failures остаётся, так что следующий запрос — один
// пробный инстанс. Вызывать под g.mu.
func (g *InstanceGroup) endPause() {
	if g.now().Before(g.retryAt) {
		g.log.Info("deleted instance is gone, ending the pause early", "failures", g.failures)
		g.retryAt = time.Time{}
	}
}

// succeed снимает бэкоф: инстанс поднялся, облако снова выдаёт машины.
func (g *InstanceGroup) succeed() {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.failures > 0 {
		g.log.Info("instance created, backoff reset", "failures", g.failures)
	}
	g.failures = 0
	g.retryAt = time.Time{}
	g.probeUntil = time.Time{}
	g.lastErr = nil
}
