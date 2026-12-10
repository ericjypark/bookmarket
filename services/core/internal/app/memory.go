package app

import (
	"sync"
	"time"
)

// ttlStore is a tiny in-process replacement for the Redis operational state
// (rate limits, OAuth state, idempotency records, hot public profile reads).
// Everything in it is TTL-bound and safe to lose on restart, exactly like the
// Redis keys it replaces. It assumes a single API replica.
type ttlStore struct {
	mu    sync.Mutex
	items map[string]ttlItem
}

type ttlItem struct {
	value   any
	count   int64
	expires time.Time
}

func newTTLStore() *ttlStore {
	return &ttlStore{items: make(map[string]ttlItem)}
}

func (s *ttlStore) get(key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(item.expires) {
		delete(s.items, key)
		return nil, false
	}
	return item.value, true
}

func (s *ttlStore) set(key string, value any, ttl time.Duration) {
	s.mu.Lock()
	s.items[key] = ttlItem{value: value, expires: time.Now().Add(ttl)}
	s.mu.Unlock()
}

func (s *ttlStore) setIfAbsent(key string, value any, ttl time.Duration) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item, ok := s.items[key]; ok && time.Now().Before(item.expires) {
		return false
	}
	s.items[key] = ttlItem{value: value, expires: time.Now().Add(ttl)}
	return true
}

// take returns and deletes the value atomically (one-time OAuth state).
func (s *ttlStore) take(key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[key]
	if !ok {
		return nil, false
	}
	delete(s.items, key)
	if time.Now().After(item.expires) {
		return nil, false
	}
	return item.value, true
}

func (s *ttlStore) delete(key string) {
	s.mu.Lock()
	delete(s.items, key)
	s.mu.Unlock()
}

// increment implements a fixed-window counter; returns the new count and
// the remaining window.
func (s *ttlStore) increment(key string, window time.Duration) (int64, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	item, ok := s.items[key]
	if !ok || now.After(item.expires) {
		item = ttlItem{expires: now.Add(window)}
	}
	item.count++
	s.items[key] = item
	return item.count, item.expires.Sub(now)
}

func (s *ttlStore) clear() {
	s.mu.Lock()
	s.items = make(map[string]ttlItem)
	s.mu.Unlock()
}

func (s *ttlStore) sweep() {
	s.mu.Lock()
	now := time.Now()
	for k, v := range s.items {
		if now.After(v.expires) {
			delete(s.items, k)
		}
	}
	s.mu.Unlock()
}

func (s *ttlStore) runSweeper(stop <-chan struct{}) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			s.sweep()
		}
	}
}
