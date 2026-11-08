package ada

import (
	"crypto/sha256"
	"fmt"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
)

type rpcServer struct {
	Config  plane.ServerConfig
	Headers []rpcMCPPair
	Env     []rpcMCPPair
	CWD     string `json:",omitempty"`
}

type rpcMCPPair struct {
	Name  string
	Value string
}

func rpcServerKey(s rpcServer) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(wire.JSON(s)))) }

func rpcRegistrationKey(name string, s rpcServer) string {
	return name + "\x00" + rpcServerKey(s)
}

func (k *Kernel) sessionRPCServers(s Session) (string, map[string]rpcServer) {
	k.mu.Lock()
	servers := k.rpcMCP[s.ID]
	k.mu.Unlock()
	if servers != nil || s.ParentSession == "" {
		return s.ID, servers
	}
	parent, err := k.Store.Session(s.ParentSession)
	if err != nil {
		return s.ID, nil
	}
	return k.sessionRPCServers(parent)
}
