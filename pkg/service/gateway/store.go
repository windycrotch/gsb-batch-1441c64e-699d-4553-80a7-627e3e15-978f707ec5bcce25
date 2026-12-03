package service

import (
	"sync"

	msgTY "github.com/mycontroller-org/server/v2/pkg/types/message"
)

// gatewayInstance is the running gateway behind the lifecycle manager.
// *gwProvider.Service implements it; tests supply lightweight fakes that use
// locally constructed gateway configuration without any real hardware.
type gatewayInstance interface {
	Start() error
	Stop() error

	GetGatewaySleepingQueue() map[string][]msgTY.Message
	GetNodeSleepingQueue(nodeID string) []msgTY.Message
	ClearGatewaySleepingQueue()
	ClearNodeSleepingQueue(nodeID string)
}

// Store is the "running table" of gateways currently registered with this
// gateway service.
//
// Invariants maintained by the lifecycle chain:
//   - an entry is added only after the instance has started successfully;
//   - an entry is removed only after the instance has exited successfully;
//   - a failed stop keeps the entry so a later stop request can retry.
//
// stopped tracks gateway ids that this service managed and has explicitly
// stopped successfully. It lets the sleeping-queue query channel answer with
// an empty queue for a gateway this service owns even though it is no longer
// in the running table, while remaining silent for ids it never managed
// (relevant in filter-sharded deployments where another shard owns the id).
type Store struct {
	services map[string]gatewayInstance
	stopped  map[string]struct{}
	mutex    sync.Mutex
}

// Add a service to the running table. A successful (re)start clears any
// previous stopped marker for the id.
func (s *Store) Add(id string, service gatewayInstance) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.services[id] = service
	delete(s.stopped, id)
}

// Remove a service from the running table and mark the id as explicitly
// stopped by this service.
func (s *Store) Remove(id string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	delete(s.services, id)
	if s.stopped == nil {
		s.stopped = make(map[string]struct{})
	}
	s.stopped[id] = struct{}{}
}

// GetByID returns the running service by id, or nil when the gateway is not
// in the running table.
func (s *Store) Get(id string) gatewayInstance {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if service, found := s.services[id]; found {
		return service
	}
	return nil
}

// IsStoppedByThisService reports whether the id was successfully stopped by
// this service and is not currently running.
func (s *Store) IsStoppedByThisService(id string) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	_, running := s.services[id]
	if running {
		return false
	}
	_, stopped := s.stopped[id]
	return stopped
}

// ListIDs returns a snapshot of the gateway ids currently in the running table.
func (s *Store) ListIDs() []string {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	ids := make([]string, 0, len(s.services))
	for id := range s.services {
		ids = append(ids, id)
	}
	return ids
}
