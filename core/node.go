package core

import (
	"time"

	"github.com/pojol/braid/lib/tracer"
)

/*
	init - 初始化进程
	update - 将一堆执行线程丢到node的运行时驱动
	close - 监听退出信号，通知到各执行线程停止接受新处理，等待当前处理结束退出
*/

type INode interface {
	Init(...NodeOption) error
	WaitClose()

	ID() string
	System() ISystem
}

type NodeParm struct {
	ID     string // node's globally unique ID
	Weight int

	Ip   string
	Port int

	// ExitTimeout bounds the whole graceful shutdown. Zero means the default.
	ExitTimeout time.Duration

	// DrainTimeout bounds how long accepted in-flight calls may finish during
	// shutdown. Zero means the default.
	DrainTimeout time.Duration

	// CallTimeout bounds how long a synchronous Call waits for its message
	// chain to drain. Zero means the default.
	CallTimeout time.Duration

	Tracer tracer.ITracer

	Loader  IActorLoader
	Factory IActorFactory
}

type NodeOption func(*NodeParm)

// tmp
func NodeWithServiceInfo(ip string, port int) NodeOption {
	return func(p *NodeParm) {
		p.Ip = ip
		p.Port = port
	}
}

func NodeWithID(id string) NodeOption {
	return func(np *NodeParm) {
		np.ID = id
	}
}

func NodeWithWeight(weight int) NodeOption {
	return func(np *NodeParm) {
		np.Weight = weight
	}
}

func NodeWithLoader(load IActorLoader) NodeOption {
	return func(p *NodeParm) {
		p.Loader = load
	}
}

func NodeWithFactory(factory IActorFactory) NodeOption {
	return func(np *NodeParm) {
		np.Factory = factory
	}
}

func NodeWithIP(ip string) NodeOption {
	return func(np *NodeParm) {
		np.Ip = ip
	}
}

func NodeWithPort(port int) NodeOption {
	return func(np *NodeParm) {
		np.Port = port
	}
}

func NodeWithTracer(t tracer.ITracer) NodeOption {
	return func(np *NodeParm) {
		np.Tracer = t
	}
}

// NodeWithDrainTimeout sets how long accepted in-flight calls may finish during
// graceful shutdown.
func NodeWithDrainTimeout(d time.Duration) NodeOption {
	return func(np *NodeParm) {
		np.DrainTimeout = d
	}
}

// NodeWithExitTimeout bounds the whole graceful shutdown.
func NodeWithExitTimeout(d time.Duration) NodeOption {
	return func(np *NodeParm) {
		np.ExitTimeout = d
	}
}

// NodeWithCallTimeout bounds how long a synchronous Call waits for its chain.
func NodeWithCallTimeout(d time.Duration) NodeOption {
	return func(np *NodeParm) {
		np.CallTimeout = d
	}
}
