package matchmaking

import (
	"container/list"
	"errors"
	"sync"
	"time"

	"github.com/catalinfl/adler"
	"github.com/google/uuid"
)

const (
	sessionKeyQueueStatus = "__matchmaking_queue_status"
	sessionKeyRoomID      = "__matchmaking_room_id"

	queueStatusLeft    = "left"
	queueStatusQueued  = "queued"
	queueStatusWaiting = "waiting"
	queueStatusPlaying = "playing"
)

// QueueState describes where a player currently is from the matchmaker's
// point of view. It is reported by Matchmaker.State so operations can tell
// whether a session is waiting in the main queue, parked in the waiting queue,
// already playing in a room, or no longer tracked by the matchmaker.
type QueueState string

const (
	// QueueStateLeft means the player is not part of any queue. This includes
	// sessions that were never queued and sessions whose disconnect cleanup ran.
	QueueStateLeft QueueState = QueueState(queueStatusLeft)
	// QueueStateQueued means the player is in the main queue.
	QueueStateQueued QueueState = QueueState(queueStatusQueued)
	// QueueStateWaiting means the player is in the waiting queue because the
	// main queue was full when they tried to join.
	QueueStateWaiting QueueState = QueueState(queueStatusWaiting)
	// QueueStatePlaying means the player was matched into a room.
	QueueStatePlaying QueueState = QueueState(queueStatusPlaying)
)

var (
	// ErrSessionNil is returned when a queue operation receives a nil session.
	//
	// The matchmaker cannot enqueue or remove a nil session because the worker
	// needs a stable pointer to track the session in its internal maps.
	ErrSessionNil = errors.New("session is nil")
	// ErrMatchmakerBusy means AddToQueue or RemoveFromQueue could not enqueue
	// a command because the shared command buffer is full. The command was not accepted.
	ErrMatchmakerBusy = errors.New("matchmaker busy")
)

type matchmakingCommandKind int8

const (
	matchmakingCommandAdd matchmakingCommandKind = iota
	matchmakingCommandRemove
	matchmakingCommandCleanup
)

type queueItem struct {
	session    *adler.Session
	enqueuedAt time.Time
}

type matchmakingCommand struct {
	kind    matchmakingCommandKind
	session *adler.Session
}

// QueueStats is a point-in-time count of players the matchmaker is tracking.
type QueueStats struct {
	MainQueue    int
	WaitingQueue int
	Playing      int
}

// Matchmaker owns the matchmaking queues and turns sessions into rooms.
//
// Public methods do not modify the queues directly. They send commands to an
// internal worker goroutine, which serializes all queue mutations. That design
// keeps queue state consistent while still letting the rest of the application
// call AddToQueue and RemoveFromQueue from request handlers, connect hooks, or
// disconnect hooks.
//
// Disconnect cleanup is registered automatically: when a session closes, the
// matchmaker removes it from the main queue and the waiting queue (or from its
// room) so a stale queue entry cannot keep a slot occupied or inflate a room.
// Cleanup is retried in the background until the session no longer appears in
// any queue, and retries never re-enqueue a player.
type Matchmaker struct {
	commands           chan matchmakingCommand
	waitQueue          *list.List
	queue              *list.List
	inWaitQueueMap     map[*adler.Session]*list.Element
	inQueueMap         map[*adler.Session]*list.Element
	adler              *adler.Adler
	maxQueue           int
	roomSize           int // Number of players per room
	minRoomSize        int // Minimum number of players until the game should start
	partialRoomTimeout time.Duration
	cleanupInterval    time.Duration

	stateMu sync.RWMutex
	states  map[*adler.Session]QueueState

	pendingMu      sync.Mutex
	pendingCleanup map[*adler.Session]struct{}
	cleanupCh      chan struct{}
}

func (m *Matchmaker) run() {
	var transitionTick <-chan time.Time
	var transitionTicker *time.Ticker

	if m.partialRoomTimeout > 0 {
		transitionTicker = time.NewTicker(matchmakingTickInterval(m.partialRoomTimeout))
		transitionTick = transitionTicker.C
		defer transitionTicker.Stop()
	}

	// Retry cleanup independently of partial-room timing so a disconnected
	// player is dropped from the queues even when partial rooms are disabled.
	cleanupTicker := time.NewTicker(m.cleanupInterval)
	defer cleanupTicker.Stop()

	for {
		select {
		case cmd := <-m.commands:
			now := time.Now()
			switch cmd.kind {
			case matchmakingCommandAdd:
				m.handleAddToQueue(cmd.session, now)
			case matchmakingCommandRemove:
				m.handleRemoveFromQueue(cmd.session, now)
			case matchmakingCommandCleanup:
				m.handleCleanupCommand(cmd.session, now)
			}

		case now := <-transitionTick:
			m.processQueueTransitions(now)

		case <-m.cleanupCh:
			m.processPendingCleanups()

		case <-cleanupTicker.C:
			m.processPendingCleanups()
		}
	}
}

// AddToQueue asks the matchmaker to place a session into the active queue.
//
// The call is non-blocking. It only enqueues a command for the worker goroutine
// and returns ErrMatchmakerBusy if the command buffer is full. When the worker
// eventually processes the request, it either places the session into the main
// queue, moves it to the waiting queue, or replies with a queue error if the
// session is already queued or already playing in a room.
func (m *Matchmaker) AddToQueue(s *adler.Session) error {
	if s == nil {
		return ErrSessionNil
	}
	select {
	case m.commands <- matchmakingCommand{
		kind:    matchmakingCommandAdd,
		session: s,
	}:
		return nil
	default:
		return ErrMatchmakerBusy
	}
}

// RemoveFromQueue enqueues removal from the main or waiting queue without blocking.
// A nil error confirms command acceptance, not completion of removal.
// It returns ErrSessionNil for a nil session or ErrMatchmakerBusy when the shared
// command buffer is full. In the latter case, no removal has been scheduled;
// callers must handle or retry the failed cleanup.
func (m *Matchmaker) RemoveFromQueue(s *adler.Session) error {
	if s == nil {
		return ErrSessionNil
	}

	select {
	case m.commands <- matchmakingCommand{
		kind:    matchmakingCommandRemove,
		session: s,
	}:
		return nil
	default:
		return ErrMatchmakerBusy
	}
}

// State reports the matchmaking state of a session. Unknown or already
// cleaned-up sessions report QueueStateLeft, so operators can confirm that a
// disconnected player is no longer holding a queue slot.
func (m *Matchmaker) State(s *adler.Session) QueueState {
	if m == nil || s == nil {
		return QueueStateLeft
	}

	m.stateMu.RLock()
	state, ok := m.states[s]
	m.stateMu.RUnlock()

	if !ok {
		return QueueStateLeft
	}

	return state
}

// QueueState is an alias for State, useful when callers prefer the state name
// over the generic method name.
func (m *Matchmaker) QueueState(s *adler.Session) QueueState {
	return m.State(s)
}

// Status is an alias for State.
func (m *Matchmaker) Status(s *adler.Session) QueueState {
	return m.State(s)
}

// MainQueueLen returns the number of players currently waiting in the main queue.
func (m *Matchmaker) MainQueueLen() int {
	return m.Stats().MainQueue
}

// WaitingQueueLen returns the number of players parked in the waiting queue.
func (m *Matchmaker) WaitingQueueLen() int {
	return m.Stats().WaitingQueue
}

// Stats returns a point-in-time count of tracked players per state.
func (m *Matchmaker) Stats() QueueStats {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()

	var stats QueueStats
	for _, state := range m.states {
		switch state {
		case QueueStateQueued:
			stats.MainQueue++
		case QueueStateWaiting:
			stats.WaitingQueue++
		case QueueStatePlaying:
			stats.Playing++
		}
	}

	return stats
}

// Snapshot returns a copy of the observable per-session state map.
func (m *Matchmaker) Snapshot() map[*adler.Session]QueueState {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()

	out := make(map[*adler.Session]QueueState, len(m.states))
	for s, state := range m.states {
		out[s] = state
	}

	return out
}

// PlayerInfo describes one tracked player for diagnostics.
type PlayerInfo struct {
	Session *adler.Session
	State   QueueState
	RoomID  string
}

// Players returns a snapshot of every player the matchmaker is currently
// tracking, including the room id for players that were matched. Players that
// were never queued or whose disconnect cleanup completed are not listed; call
// State with a specific session to confirm that it reports QueueStateLeft.
func (m *Matchmaker) Players() []PlayerInfo {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()

	out := make([]PlayerInfo, 0, len(m.states))
	for s, state := range m.states {
		info := PlayerInfo{Session: s, State: state}
		if state == QueueStatePlaying {
			info.RoomID, _ = s.GetString(sessionKeyRoomID)
		}
		out = append(out, info)
	}

	return out
}

func (m *Matchmaker) setState(s *adler.Session, state QueueState) {
	m.stateMu.Lock()
	if m.states == nil {
		m.states = make(map[*adler.Session]QueueState)
	}
	m.states[s] = state
	m.stateMu.Unlock()

	s.Set(sessionKeyQueueStatus, string(state))
}

func (m *Matchmaker) forgetState(s *adler.Session) {
	m.stateMu.Lock()
	delete(m.states, s)
	m.stateMu.Unlock()

	s.Set(sessionKeyQueueStatus, queueStatusLeft)
}

func (m *Matchmaker) handleAddToQueue(s *adler.Session, now time.Time) {
	if s == nil {
		return
	}

	// A closed session must never re-enter a queue. This also covers an Add
	// command that was buffered before the disconnect callback ran.
	if s.IsClosed() {
		m.purgeSession(s, now)
		return
	}

	if m.isPendingCleanup(s) {
		return
	}

	// Players already matched into a room are not silently ignored anymore:
	// they receive an explicit queue error and are not re-queued.
	if m.State(s) == QueueStatePlaying {
		m.sendQueueError(s, "You are already in a room")
		return
	}

	if _, exists := m.inQueueMap[s]; exists {
		m.sendQueueError(s, "You are already in a queue")
		return
	}

	if _, exists := m.inWaitQueueMap[s]; exists {
		m.sendQueueError(s, "You are already in a queue")
		return
	}

	if m.maxQueue > 0 && m.liveQueueLen() >= m.maxQueue {
		m.addToWaitingQueue(s, now)
		m.processQueueTransitions(now)
	} else {
		m.addToMainQueue(s, now)
		m.processQueueTransitions(now)
	}
}

func (m *Matchmaker) addToMainQueue(s *adler.Session, now time.Time) {
	item := &queueItem{
		session:    s,
		enqueuedAt: now,
	}

	element := m.queue.PushBack(item)
	m.inQueueMap[s] = element
	delete(m.inWaitQueueMap, s)
	m.setState(s, QueueStateQueued)
	msg := &QueueStatus{
		Payload: &QueueStatus_QueueJoined{
			QueueJoined: &QueueJoined{
				Message: "You have joined the main queue",
			},
		},
	}
	_ = s.Write(msg)
}

func (m *Matchmaker) addToWaitingQueue(s *adler.Session, now time.Time) {
	item := &queueItem{
		session:    s,
		enqueuedAt: now,
	}

	element := m.waitQueue.PushBack(item)
	m.inWaitQueueMap[s] = element
	m.setState(s, QueueStateWaiting)
	msg := &QueueStatus{
		Payload: &QueueStatus_WaitQueueJoined{
			WaitQueueJoined: &WaitQueueJoined{
				Message: "The main queue is full. You have joined the waiting queue.",
			},
		},
	}
	_ = s.Write(msg)
}

func (m *Matchmaker) sendQueueError(s *adler.Session, message string) {
	msg := &QueueStatus{
		Payload: &QueueStatus_QueueError{
			QueueError: &QueueError{
				Message: message,
			},
		},
	}
	_ = s.Write(msg)
}

func (m *Matchmaker) processQueueTransitions(now time.Time) {
	m.pruneClosedSessions()
	m.createFullRooms()
	m.promoteFromWaitingQueue(now)
	m.createFullRooms()
	m.createPartialRoomIfAllowed(now)
}

// pruneClosedSessions drops sessions whose connection already closed but whose
// cleanup command has not reached the worker yet. It keeps their queue entries
// from inflating capacity checks or counts.
func (m *Matchmaker) pruneClosedSessions() {
	for e := m.queue.Front(); e != nil; {
		next := e.Next()
		item := e.Value.(*queueItem)
		if item.session.IsClosed() {
			m.queue.Remove(e)
			delete(m.inQueueMap, item.session)
			m.forgetState(item.session)
		}
		e = next
	}

	for e := m.waitQueue.Front(); e != nil; {
		next := e.Next()
		item := e.Value.(*queueItem)
		if item.session.IsClosed() {
			m.waitQueue.Remove(e)
			delete(m.inWaitQueueMap, item.session)
			m.forgetState(item.session)
		}
		e = next
	}
}

// liveQueueLen counts main-queue entries whose session is still connected.
// Closed sessions are dropped during room creation and cleanup, so they must
// not count towards the number of players available for a room.
func (m *Matchmaker) liveQueueLen() int {
	count := 0
	for e := m.queue.Front(); e != nil; e = e.Next() {
		if !e.Value.(*queueItem).session.IsClosed() {
			count++
		}
	}

	return count
}

func (m *Matchmaker) createFullRooms() {
	for m.liveQueueLen() >= m.roomSize {
		if !m.createRoomFromQueue(m.roomSize) {
			return
		}
	}
}

func (m *Matchmaker) createPartialRoomIfAllowed(now time.Time) {
	if m.liveQueueLen() < m.minRoomSize {
		return
	}

	if m.partialRoomTimeout > 0 {
		front := m.queue.Front()
		if front == nil {
			return
		}

		item := front.Value.(*queueItem)
		if now.Sub(item.enqueuedAt) < m.partialRoomTimeout { // must stay at least partialRoomTimeout time
			return
		}
	}

	size := m.liveQueueLen()
	size = min(size, m.roomSize)
	if size < m.minRoomSize {
		return
	}
	m.createRoomFromQueue(size)
}

// createRoomFromQueue removes up to size live sessions from the front of the
// main queue and joins them into a new room. Closed sessions found at the
// front are discarded without being counted; without this filter a
// disconnected player could drive room creation and leave a room with fewer
// players than requested.
func (m *Matchmaker) createRoomFromQueue(size int) bool {
	items := make([]*queueItem, 0, size)
	for len(items) < size {
		front := m.queue.Front()
		if front == nil {
			break
		}

		item := front.Value.(*queueItem)
		m.queue.Remove(front)
		delete(m.inQueueMap, item.session)

		if item.session.IsClosed() {
			m.forgetState(item.session)
			continue
		}

		items = append(items, item)
	}

	if len(items) < size {
		// A concurrent disconnect reduced the candidates below the requested
		// room size. Put the live sessions back at the front in their original
		// order so queue ordering is preserved and no smaller room is created.
		for i := len(items) - 1; i >= 0; i-- {
			element := m.queue.PushFront(items[i])
			m.inQueueMap[items[i].session] = element
			m.setState(items[i].session, QueueStateQueued)
		}
		return false
	}

	id, err := uuid.NewV7()
	if err != nil {
		id = uuid.New() // CAREFUL! Generating UUIDv4 instead of UUIDv7 could cause issues
	}

	roomID := "room_" + id.String()
	room := m.adler.NewRoom(roomID)

	for _, item := range items {
		room.Join(item.session)
		m.setState(item.session, QueueStatePlaying)
		item.session.Set(sessionKeyRoomID, roomID)
	}

	msg := &QueueStatus{
		Payload: &QueueStatus_MatchFound{
			MatchFound: &MatchFound{
				RoomId:  roomID,
				Players: int32(len(items)),
			},
		},
	}
	room.BroadcastAny(msg)
	return true
}

func (m *Matchmaker) promoteFromWaitingQueue(now time.Time) {
	// Free main-queue capacity is computed once and decremented per promotion,
	// so the loop stays O(waitQueue) even for large queues.
	capacity := -1 // unlimited
	if m.maxQueue > 0 {
		capacity = m.maxQueue - m.liveQueueLen()
	}

	for capacity != 0 && m.waitQueue.Len() > 0 {
		front := m.waitQueue.Front()
		if front == nil {
			break
		}

		item := front.Value.(*queueItem)
		session := item.session

		m.waitQueue.Remove(front)
		delete(m.inWaitQueueMap, session)

		if session.IsClosed() {
			// Dropping a disconnected waiter does not consume a main-queue
			// slot, so promotion continues to the next live waiter.
			m.forgetState(session)
			continue
		}

		newItem := &queueItem{
			session:    session,
			enqueuedAt: now, // changing the current enqueue time from waiting queue to normal queue
		}

		element := m.queue.PushBack(newItem)
		m.inQueueMap[session] = element

		m.setState(session, QueueStateQueued)

		if capacity > 0 {
			capacity--
		}

		msg := &QueueStatus{
			Payload: &QueueStatus_PromotedToQueue{
				PromotedToQueue: &PromotedToQueue{
					Message: "A spot opened up. You are now in the main queue",
				},
			},
		}
		_ = session.Write(msg)
	}
}

func (m *Matchmaker) handleRemoveFromQueue(s *adler.Session, now time.Time) {
	if s == nil {
		return
	}

	if element, exists := m.inQueueMap[s]; exists {
		m.queue.Remove(element)
		delete(m.inQueueMap, s)

		m.forgetState(s)
		m.processQueueTransitions(now)
		return
	}

	if element, exists := m.inWaitQueueMap[s]; exists {
		m.waitQueue.Remove(element)
		delete(m.inWaitQueueMap, s)
		m.forgetState(s)
		return
	}

	// Repeated removal is a no-op: no duplicate event is emitted.
}

// handleDisconnect is registered with the Adler server and runs after the
// connection is closed and after Adler has removed the session from any room.
//
// It first tries to schedule a cleanup command on the shared channel. When the
// channel is full, the removal is NOT treated as done: the session is recorded
// as pending and retried by the worker until it no longer appears in any queue.
func (m *Matchmaker) handleDisconnect(s *adler.Session) {
	if m == nil || s == nil {
		return
	}

	select {
	case m.commands <- matchmakingCommand{
		kind:    matchmakingCommandCleanup,
		session: s,
	}:
		return
	default:
		m.markPendingCleanup(s)
	}
}

func (m *Matchmaker) markPendingCleanup(s *adler.Session) {
	m.pendingMu.Lock()
	if m.pendingCleanup == nil {
		m.pendingCleanup = make(map[*adler.Session]struct{})
	}
	m.pendingCleanup[s] = struct{}{}
	m.pendingMu.Unlock()

	// Wake the worker immediately when possible; the periodic retry ticker
	// covers the case where this signal cannot be delivered.
	select {
	case m.cleanupCh <- struct{}{}:
	default:
	}
}

func (m *Matchmaker) isPendingCleanup(s *adler.Session) bool {
	m.pendingMu.Lock()
	_, ok := m.pendingCleanup[s]
	m.pendingMu.Unlock()

	return ok
}

func (m *Matchmaker) handleCleanupCommand(s *adler.Session, now time.Time) {
	// Drop this session from any pending retry set before purging; purging is
	// idempotent, so a duplicate cleanup command cannot create or restore a
	// queue entry.
	m.pendingMu.Lock()
	delete(m.pendingCleanup, s)
	m.pendingMu.Unlock()

	m.purgeSession(s, now)
}

// processPendingCleanups retries cleanup that could not be scheduled when the
// command channel was full. It runs on the worker goroutine, which owns the
// queues, so it can purge directly instead of re-entering the command channel.
// Purging only removes state and never re-enqueues a player, so retries cannot
// pull a promoted or roomed player back into a queue.
func (m *Matchmaker) processPendingCleanups() {
	m.pendingMu.Lock()
	sessions := make([]*adler.Session, 0, len(m.pendingCleanup))
	for s := range m.pendingCleanup {
		sessions = append(sessions, s)
	}
	m.pendingMu.Unlock()

	if len(sessions) == 0 {
		return
	}

	now := time.Now()
	for _, s := range sessions {
		m.pendingMu.Lock()
		delete(m.pendingCleanup, s)
		m.pendingMu.Unlock()

		m.purgeSession(s, now)
	}
}

// purgeSession removes a session from every queue. It never adds a session
// back, so retries cannot pull a promoted or roomed player back into the queue.
func (m *Matchmaker) purgeSession(s *adler.Session, now time.Time) {
	if s == nil {
		return
	}

	removedFromMain := false
	if element, exists := m.inQueueMap[s]; exists {
		m.queue.Remove(element)
		delete(m.inQueueMap, s)
		removedFromMain = true
	}

	if element, exists := m.inWaitQueueMap[s]; exists {
		m.waitQueue.Remove(element)
		delete(m.inWaitQueueMap, s)
	}

	// A session can still be a room member when cleanup runs before Adler's
	// room leave (or when close was forced). Dropping it here prevents ghost
	// occupancy; Room.Leave is a no-op when the session already left.
	if s.IsClosed() {
		if room := s.Room(); room != nil {
			room.Leave(s)
		}
	}

	m.forgetState(s)

	if removedFromMain {
		m.processQueueTransitions(now)
	}
}

func clampTime(v, min, max time.Duration) time.Duration {
	if v <= min {
		return min
	}

	if v >= max {
		return max
	}

	return v
}

func matchmakingTickInterval(timeout time.Duration) time.Duration {
	return clampTime(timeout, 10*time.Millisecond, 1*time.Second)
}
