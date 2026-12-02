package protocol

import (
	"sync"
	"time"
)

const (
	DefaultVaultCapacity = 512
	DefaultVaultTTL      = 30 * time.Minute
)

type vaultNode struct {
	key       string
	reasoning string
	expiresAt time.Time
	prev      *vaultNode
	next      *vaultNode
}

// ReasoningVault is a concurrency-safe, bounded in-memory LRU + TTL store
// mapping tool_call_id -> reasoning_content across multi-turn agent loops.
// It never writes to disk.
type ReasoningVault struct {
	mu       sync.Mutex
	capacity int
	ttl      time.Duration
	items    map[string]*vaultNode
	head     *vaultNode // most recently used
	tail     *vaultNode // least recently used
	nowFunc  func() time.Time
}

// NewReasoningVault creates an in-memory ReasoningVault with bounded LRU capacity and TTL.
// Defaults to capacity 512 and TTL 30m when <= 0.
func NewReasoningVault(capacity int, ttl time.Duration) *ReasoningVault {
	if capacity <= 0 {
		capacity = DefaultVaultCapacity
	}
	if ttl <= 0 {
		ttl = DefaultVaultTTL
	}
	return &ReasoningVault{
		capacity: capacity,
		ttl:      ttl,
		items:    make(map[string]*vaultNode, min(capacity, 64)),
		nowFunc:  time.Now,
	}
}

func (v *ReasoningVault) now() time.Time {
	if v.nowFunc != nil {
		return v.nowFunc()
	}
	return time.Now()
}

// Store saves or updates the reasoning text associated with toolCallID.
func (v *ReasoningVault) Store(toolCallID, reasoning string) {
	if v == nil || toolCallID == "" || reasoning == "" {
		return
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	now := v.now()
	exp := now.Add(v.ttl)

	if node, exists := v.items[toolCallID]; exists {
		node.reasoning = reasoning
		node.expiresAt = exp
		v.moveToFrontLocked(node)
		return
	}

	if len(v.items) >= v.capacity {
		v.evictExpiredLocked(now)
	}
	for len(v.items) >= v.capacity && v.tail != nil {
		v.removeNodeLocked(v.tail)
	}

	node := &vaultNode{
		key:       toolCallID,
		reasoning: reasoning,
		expiresAt: exp,
	}
	v.items[toolCallID] = node
	v.pushFrontLocked(node)
}

// Lookup retrieves the reasoning text for toolCallID if present and not expired,
// promoting the entry to most-recently-used.
func (v *ReasoningVault) Lookup(toolCallID string) (string, bool) {
	if v == nil || toolCallID == "" {
		return "", false
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	node, exists := v.items[toolCallID]
	if !exists {
		return "", false
	}
	if v.now().After(node.expiresAt) {
		v.removeNodeLocked(node)
		return "", false
	}
	v.moveToFrontLocked(node)
	return node.reasoning, true
}

// Size returns the number of live (non-expired) entries currently stored in the vault.
func (v *ReasoningVault) Size() int {
	if v == nil {
		return 0
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	v.evictExpiredLocked(v.now())
	return len(v.items)
}

func (v *ReasoningVault) evictExpiredLocked(now time.Time) {
	for cur := v.tail; cur != nil; {
		prev := cur.prev
		if now.After(cur.expiresAt) {
			v.removeNodeLocked(cur)
		}
		cur = prev
	}
}

func (v *ReasoningVault) pushFrontLocked(n *vaultNode) {
	n.prev = nil
	n.next = v.head
	if v.head != nil {
		v.head.prev = n
	}
	v.head = n
	if v.tail == nil {
		v.tail = n
	}
}

func (v *ReasoningVault) moveToFrontLocked(n *vaultNode) {
	if v.head == n {
		return
	}
	v.unlinkLocked(n)
	v.pushFrontLocked(n)
}

func (v *ReasoningVault) removeNodeLocked(n *vaultNode) {
	v.unlinkLocked(n)
	delete(v.items, n.key)
}

func (v *ReasoningVault) unlinkLocked(n *vaultNode) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		v.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		v.tail = n.prev
	}
	n.prev = nil
	n.next = nil
}
