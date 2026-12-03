package node

import (
	context "context"
	"errors"
	fmt "fmt"
	"runtime"
	"strconv"

	"github.com/opentracing/opentracing-go"
	"github.com/pojol/braid/core"
	"github.com/pojol/braid/lib/grpc"
	"github.com/pojol/braid/lib/log"
	"github.com/pojol/braid/lib/span"
	"github.com/pojol/braid/lib/tracer"
	"github.com/pojol/braid/lib/warpwaitgroup"
	"github.com/pojol/braid/router"
	"github.com/pojol/braid/router/msg"

	realgrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	grpc_recovery "github.com/grpc-ecosystem/go-grpc-middleware/recovery"
)

type Acceptor struct {
	server *grpc.Server
}

type listen struct {
	router.AcceptorServer
	sys core.ISystem
}

// Stack returns a formatted stack trace of the goroutine that calls it.
// It calls runtime.Stack with a large enough buffer to capture the entire trace.
// If all is true, Stack formats stack traces of all other goroutines
// into buf after the trace for the current goroutine.
func stack(all bool) []byte {
	buf := make([]byte, 1024)
	for {
		n := runtime.Stack(buf, all)
		if n < len(buf) {
			return buf[:n]
		}
		buf = make([]byte, 2*len(buf))
	}
}

func recoverHandler(r interface{}) error {
	err, ok := r.(error)
	if !ok {
		err = fmt.Errorf("%v", r)
	}
	buf := stack(false)
	fmt.Println(fmt.Errorf("PANIC: %v\n%s", err, buf).Error())
	return fmt.Errorf("[GRPC-SERVER RECOVER] err: %v stack: %s", err, buf)
}

func NewAcceptor(sys core.ISystem, port int, trac tracer.ITracer) (*Acceptor, error) {

	var unaryInterceptors []realgrpc.UnaryServerInterceptor

	unaryInterceptors = append(unaryInterceptors,
		grpc_recovery.UnaryServerInterceptor(grpc_recovery.WithRecoveryHandler(recoverHandler)))

	if trac != nil && trac.GetTracing() != nil {
		unaryInterceptors = append(unaryInterceptors,
			span.ServerInterceptor(trac.GetTracing().(opentracing.Tracer)))
	}

	a := &Acceptor{
		server: grpc.BuildServerWithOption(
			grpc.WithServerListen(":"+strconv.Itoa(port)),
			grpc.WithServerGracefulStop(),
			grpc.ServerRegisterHandler(func(s *realgrpc.Server) {
				router.RegisterAcceptorServer(s, &listen{sys: sys})
			}),
			grpc.ServerAppendUnaryInterceptors(unaryInterceptors...),
		),
	}

	err := a.server.Init()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize acceptor server: %v", err)
	}

	return a, nil
}

func (acceptor *Acceptor) Exit() {
	acceptor.server.Close()
}

// acceptor routing
func (s *listen) Routing(ctx context.Context, req *router.RouteReq) (*router.RouteRes, error) {
	// Isolate the inbound call from any wait group carried by the transport
	// context: the routing request owns its own in-flight bookkeeping.
	ctx = context.WithValue(ctx, msg.WaitGroupKey{}, &warpwaitgroup.WrapWaitGroup{})

	routermsg := msg.NewBuilder(ctx).Build()
	routermsg.Req = req.Msg
	routermsg.Req.Header.PrevActorType = "GrpcAcceptor"

	// Route applies the node lifecycle gate: an exiting node rejects the
	// request with a recognizable error instead of dropping it or answering
	// with an empty response.
	mw, err := s.sys.Route(ctx, routermsg)
	if err != nil {
		log.WarnF("listen routing %v err %v", req.Msg.Header.Event, err.Error())

		switch {
		case errors.Is(err, core.ErrNodeExiting):
			// FailedPrecondition is deliberate: a dead node surfaces as
			// Unavailable at the client, so callers can tell "the node is
			// exiting" apart from "the node no longer exists".
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		case errors.Is(err, core.ErrNodeDrainTimeout):
			return nil, status.Error(codes.DeadlineExceeded, err.Error())
		case errors.Is(err, core.ErrActorClosed):
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		default:
			return nil, status.Error(codes.Internal, err.Error())
		}
	}

	res := &router.RouteRes{}
	res.Msg = mw.Res
	return res, nil
}
