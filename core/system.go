package core

import (
	"context"
	"errors"
	"sync"

	"github.com/pojol/braid/lib/pubsub"
	"github.com/pojol/braid/router/msg"
)

type CreateFunc func(IActorBuilder) IActor

var ErrActorRegisterRepeat = errors.New("[braid.system] register actor repeat")

// ErrActorClosed is returned when a message is rejected because the target actor
// has already entered the exiting state. A rejected message is never counted as
// an in-flight task, so the caller's wait group is not leaked.
var ErrActorClosed = errors.New("[braid.actor] actor is closed")

// ErrNodeExiting is returned to a remote caller whose routing request arrived
// while the target node was already draining. It is deliberately distinguishable
// from a connection error: the node still exists, it is just no longer accepting
// new calls.
var ErrNodeExiting = errors.New("[braid.system] node is exiting, not accepting new calls")

// ErrNodeDrainTimeout is returned to an in-flight caller whose call could not
// complete inside the node's drain window. The node still cleans up and exits.
var ErrNodeDrainTimeout = errors.New("[braid.system] node drain timeout, in-flight call aborted")

// NodeState describes the shutdown lifecycle of a node.
type NodeState int32

const (
	// NodeStateRunning means the node accepts new remote routing requests.
	NodeStateRunning NodeState = iota

	// NodeStateExiting means the node has received an exit request: new remote
	// routing requests are rejected with a recognizable error, while calls that
	// were already accepted are allowed to finish during the drain window.
	NodeStateExiting

	// NodeStateExited means the drain, local actor shutdown and address book
	// cleanup have all completed.
	NodeStateExited
)

func (s NodeState) String() string {
	switch s {
	case NodeStateRunning:
		return "running"
	case NodeStateExiting:
		return "exiting"
	case NodeStateExited:
		return "exited"
	default:
		return "unknown"
	}
}

// NodeStatus is a point-in-time view of the node shutdown lifecycle.
type NodeStatus struct {
	State NodeState

	// InFlight is the number of accepted remote routing requests that have not
	// completed yet.
	InFlight int

	// DrainTimedOut reports whether the drain window expired and remaining
	// in-flight calls were failed with a timeout error.
	DrainTimedOut bool

	// AddressBookCleanPending reports whether the address book cleanup failed
	// and its records may still be stale. CleanupAddressBook can be called to
	// retry it.
	AddressBookCleanPending bool
}

type ISystem interface {
	Register(context.Context, IActorBuilder) (IActor, error)
	Unregister(id, ty string) error

	Actors() []IActor

	FindActor(ctx context.Context, id string) (IActor, error)

	// Call sends an event to another actor
	// Synchronous call semantics (actual implementation is asynchronous, each call is in a separate goroutine)
	Call(idOrSymbol, actorType, event string, mw *msg.Wrapper) error

	// Send sends an event to another actor
	// Asynchronous call semantics, does not block the current goroutine, used for long-running RPC calls
	Send(idOrSymbol, actorType, event string, mw *msg.Wrapper) error

	// Pub semantics for pubsub, used to publish messages to an actor's message cache queue
	Pub(topic string, event string, body []byte) error

	// Sub listens to messages in a channel within a specific topic
	//  opts can be used to set initial values on first listen, such as setting the TTL for messages in this topic
	Sub(topic string, channel string, opts ...pubsub.TopicOption) (*pubsub.Channel, error)

	// Loader returns the actor loader
	Loader(string) IActorBuilder

	// AddressBook returns the node's address book.
	AddressBook() IAddressBook

	// Route handles a remote routing request that arrived at this node's
	// acceptor. It returns ErrNodeExiting when the node has already entered the
	// exiting state (the request is not silently dropped and does not return an
	// empty response), and ErrNodeDrainTimeout when the accepted call did not
	// finish inside the node's drain window.
	Route(ctx context.Context, mw *msg.Wrapper) (*msg.Wrapper, error)

	// State returns the current shutdown lifecycle state of the node.
	State() NodeState

	// Status returns a consistent snapshot of the shutdown lifecycle, including
	// the number of accepted-but-unfinished calls.
	Status() NodeStatus

	// CleanupAddressBook removes this node's records from the address book.
	// It is safe to call after Exit to retry a failed cleanup.
	CleanupAddressBook(ctx context.Context) error

	// Exit initiates a graceful shutdown of the node and registers completion
	// bookkeeping on wait. The shutdown sequence is:
	//
	//  1. enter the exiting state, so new remote routing is rejected with
	//     ErrNodeExiting while already-accepted calls keep running;
	//  2. wait for in-flight calls to finish, bounded by the node's drain
	//     timeout (calls still running at the deadline fail with
	//     ErrNodeDrainTimeout);
	//  3. stop the listener;
	//  4. exit local actors;
	//  5. remove the node's address book records, retrying on failure.
	//
	// Exit is idempotent and safe to call concurrently.
	Exit(*sync.WaitGroup)
}

// chlidren ...
