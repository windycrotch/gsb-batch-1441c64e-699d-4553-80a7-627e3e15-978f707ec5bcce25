package session

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

var ErrCapacity = errors.New("session capacity reached")

type Session struct {
	ID       string
	Created  time.Time
	Touched  time.Time
	ClientIP string
}

// Snapshot 是某一时刻的会话名额快照，所有字段在同一把锁内读出，
// 因此在线数、剩余名额与累计计数彼此自洽：online + remaining == max。
type Snapshot struct {
	Online    int   `json:"online"`
	Max       int   `json:"max"`
	Remaining int   `json:"remaining"`
	Accepted  int64 `json:"accepted_total"`
	Released  int64 `json:"released_total"`
}

type Manager struct {
	mu       sync.RWMutex
	max      int
	sessions map[string]Session
	// accepted 累计接纳成功次数；released 累计真实归还次数。
	// 所有计数与 sessions 的变更都在 mu 写锁内完成，快照读锁即可拿到一致视图。
	accepted int64
	released int64
}

func NewManager(max int) *Manager {
	if max < 1 {
		max = 1
	}
	return &Manager{max: max, sessions: make(map[string]Session, max)}
}

// New 在名额未满时接纳一条连接并占用一个名额；达到上限返回 ErrCapacity，
// 此时不增加在线数，也不增加累计接纳次数。
func (m *Manager) New(clientIP string) (Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.sessions) >= m.max {
		return Session{}, ErrCapacity
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return Session{}, err
	}
	now := time.Now().UTC()
	s := Session{ID: hex.EncodeToString(raw[:]), Created: now, Touched: now, ClientIP: clientIP}
	m.sessions[s.ID] = s
	m.accepted++
	return s, nil
}

func (m *Manager) Touch(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return false
	}
	s.Touched = time.Now().UTC()
	m.sessions[id] = s
	return true
}

// Remove 归还一个名额。只有会话确实存在时才删除并计入累计归还；
// 同一会话标识的清理与断开先后到达时，第二次 Remove 不再计数，
// 重复归还不会把剩余名额或累计归还数算错。
func (m *Manager) Remove(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.removeLocked(id)
}

// removeLocked 是唯一的删除入口，保证任何终止路径的归还口径一致且只计一次。
// 调用方必须持有 m.mu 写锁。
func (m *Manager) removeLocked(id string) bool {
	if _, ok := m.sessions[id]; !ok {
		return false
	}
	delete(m.sessions, id)
	m.released++
	return true
}

func (m *Manager) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.sessions)
}

// Snapshot 返回当前名额占用的一致快照。在线数不可能为负或超过上限，
// remaining 恒等于 max-online；接纳/归还为进程启动以来的累计值。
func (m *Manager) Snapshot() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	online := len(m.sessions)
	return Snapshot{
		Online:    online,
		Max:       m.max,
		Remaining: m.max - online,
		Accepted:  m.accepted,
		Released:  m.released,
	}
}

// ExpireIdle 清理管理接口遗留的会话；TCP 会话仍在连接结束时主动删除。
// 每个被真实清理的会话都走统一删除口径，名额与累计归还数一起回收。
func (m *Manager) ExpireIdle(before time.Time) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	removed := 0
	for id, s := range m.sessions {
		if s.Touched.Before(before) {
			if m.removeLocked(id) {
				removed++
			}
		}
	}
	return removed
}
