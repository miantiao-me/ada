package ada

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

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

func (k *Kernel) rpcServers(cwd string, version int, value any) (map[string]rpcServer, error) {
	result := map[string]rpcServer{}
	if value == nil {
		return result, nil
	}
	entries, ok := value.([]any)
	if !ok {
		return nil, errors.New("mcpServers must be an array")
	}
	if len(entries) == 0 {
		return result, nil
	}
	// Use the resolved project for name conflicts. stdio keeps the client's cwd spelling.
	configured, _ := k.mcpConfig.forProject(k.sessionWorkspace(cwd))
	for _, entry := range entries {
		o, ok := entry.(wire.Object)
		if !ok {
			return nil, errors.New("each MCP server must be an object")
		}
		label := wire.Str(o["name"])
		if label == "" {
			return nil, errors.New("an MCP server needs a name")
		}
		server, err := parseRPCMCPServer(o, cwd, version)
		if err != nil {
			return nil, fmt.Errorf("MCP server %s: %w", label, err)
		}
		name := mcpServerName(label)
		if _, ok := result[name]; ok {
			return nil, fmt.Errorf("MCP server name %q is used twice", name)
		}
		for _, server := range configured {
			if server.name == name {
				return nil, fmt.Errorf("MCP server name %q is taken by a server in mcp.json", name)
			}
		}
		result[name] = server
	}
	return result, nil
}

func parseRPCMCPServer(o wire.Object, cwd string, version int) (rpcServer, error) {
	kind, supplied := o["type"].(string)
	if !supplied && version == 1 {
		kind = "stdio"
	}
	var server rpcServer
	var err error
	switch kind {
	case "stdio":
		server.Config.Command = wire.Str(o["command"])
		if !filepath.IsAbs(server.Config.Command) {
			return rpcServer{}, errors.New("command must be an absolute path")
		}
		for _, arg := range wire.Arr(o["args"]) {
			value, ok := arg.(string)
			if !ok {
				return rpcServer{}, errors.New("args must be strings")
			}
			server.Config.Args = append(server.Config.Args, value)
		}
		server.Env, err = parseRPCMCPPairs(o["env"], "env")
		if err != nil {
			return rpcServer{}, err
		}
		server.CWD = cwd
	case "http":
		server.Config.URL = wire.Str(o["url"])
		if err := plane.ValidateMCPURL(server.Config.URL); err != nil {
			return rpcServer{}, err
		}
		server.Headers, err = parseRPCMCPPairs(o["headers"], "headers")
	case "":
		return rpcServer{}, errors.New("type is required (stdio or http)")
	default:
		return rpcServer{}, fmt.Errorf("transport %q is not supported (stdio or http)", kind)
	}
	return server, err
}

func parseRPCMCPPairs(value any, field string) ([]rpcMCPPair, error) {
	if value == nil {
		return nil, nil
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of {\"name\", \"value\"}", field)
	}
	var pairs []rpcMCPPair
	for _, item := range list {
		obj := wire.Obj(item)
		name := wire.Str(obj["name"])
		entry, ok := obj["value"].(string)
		if name == "" || !ok {
			return nil, fmt.Errorf("%s entries need a name and a string value", field)
		}
		if strings.ContainsAny(name, "\x00\r\n=") || strings.ContainsAny(entry, "\x00\r\n") {
			return nil, fmt.Errorf("invalid %s entry", field)
		}
		pairs = append(pairs, rpcMCPPair{Name: name, Value: entry})
	}
	return pairs, nil
}

func (k *Kernel) replaceRPCServers(id string, next map[string]rpcServer) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.rpcMCP == nil {
		k.rpcMCP = map[string]map[string]rpcServer{}
	}
	if next == nil {
		delete(k.rpcMCP, id)
	} else {
		k.rpcMCP[id] = next
	}
	registered := map[string]bool{}
	for _, servers := range k.rpcMCP {
		for name, server := range servers {
			registered[rpcRegistrationKey(name, server)] = true
		}
	}
	for key, registration := range k.rpcMCPConnections {
		if !registered[registration] {
			delete(k.rpcMCPConnections, key)
			k.mcp.Drop(key)
		}
	}
}

func rpcServerKey(s rpcServer) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(wire.JSON(s)))) }

func rpcRegistrationKey(name string, s rpcServer) string {
	return name + "\x00" + rpcServerKey(s)
}

func (k *Kernel) sessionRPCServers(s Session) (string, map[string]rpcServer) {
	// An imported agent may still have a standalone registration in this
	// process after a different host has reattached it to its parent.
	if s.ParentSession == "" {
		k.mu.Lock()
		defer k.mu.Unlock()
		return s.ID, k.rpcMCP[s.ID]
	}
	parent, err := k.Store.Session(s.ParentSession)
	if err != nil {
		return s.ID, nil
	}
	return k.sessionRPCServers(parent)
}
