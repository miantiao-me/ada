package ada

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type MCPConfigError struct {
	Path string
	Err  error
}

func (e MCPConfigError) Error() string { return e.Path + ": " + e.Err.Error() }
func (e MCPConfigError) Unwrap() error { return e.Err }

type mcpServer struct {
	rpcServer
	name  string
	file  string
	owner string
}

type mcpProject struct {
	servers  []mcpServer
	err      error
	reported bool
}

type mcpConfig struct {
	trusted          func(string) bool
	cwd              string
	startupDir       string
	startupWorkspace string
	userFile         string
	once             sync.Once
	startup          mcpProject
	user             []mcpServer
	mu               sync.Mutex
	projects         map[string]mcpProject
}

func (cfg *mcpConfig) forProject(cwd string) ([]mcpServer, error) {
	cfg.once.Do(func() {
		cfg.user, cfg.startup.err = readMCPFile(cfg.userFile, cfg.cwd)
		if cfg.startup.err == nil {
			cfg.startup = cfg.readProject(cfg.cwd, cfg.startupDir)
			if err, ok := cfg.startup.err.(MCPConfigError); ok {
				err.Path = projectMCPPath(cfg.startupWorkspace)
				cfg.startup.err = err
			}
		}
		cfg.projects = map[string]mcpProject{}
	})
	if cfg.startup.err != nil {
		return nil, cfg.startup.err
	}
	if cwd == cfg.cwd || cwd == "" {
		return cfg.startup.servers, nil
	}
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	project, found := cfg.projects[cwd]
	if !found {
		project = cfg.readProject(cwd, cwd)
		cfg.projects[cwd] = project
	}
	return project.servers, project.err
}

func (cfg *mcpConfig) readProject(cwd, dir string) mcpProject {
	if cfg.trusted != nil && !cfg.trusted(cwd) {
		return mcpProject{servers: cfg.user}
	}
	local, err := readMCPFile(projectMCPPath(dir), cwd)
	return mcpProject{servers: slices.Concat(cfg.user, local), err: err}
}

func projectMCPPath(dir string) string {
	return joinPathSpelling(dir, filepath.Join(".ada", "mcp.json"))
}

func (cfg *mcpConfig) takeProjectError(cwd string) error {
	if cwd == cfg.cwd || cwd == "" {
		return nil
	}
	if _, err := cfg.forProject(cwd); err == nil {
		return nil
	}
	cfg.mu.Lock()
	defer cfg.mu.Unlock()
	project := cfg.projects[cwd]
	if project.err == nil || project.reported {
		return nil
	}
	project.reported = true
	cfg.projects[cwd] = project
	return project.err
}

func readMCPFile(path, cwd string) ([]mcpServer, error) {
	configError := func(err error) ([]mcpServer, error) {
		return nil, MCPConfigError{Path: path, Err: err}
	}
	// Ada only validates an optional MCP file after reading it below the size limit.
	data, err := readFileLimited(path, (4<<20)-1)
	if err != nil {
		return nil, nil
	}
	if !ValidJSONDocument(data) {
		return configError(errors.New("invalid JSON"))
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(data, &document); err != nil {
		if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			return nil, nil
		}
		return configError(errors.New("invalid JSON"))
	}
	if document["mcpServers"] != nil {
		return configError(errors.New("use servers in mcp.json"))
	}
	raw := document["servers"]
	if len(raw) == 0 || raw[0] != '{' {
		return nil, nil
	}
	// Retain file order for listing and resolving named servers.
	var servers []mcpServer
	err = wire.ReadObjectFields(raw, func(name string, definition json.RawMessage) error {
		server, err := configuredMCPServer(name, definition)
		if err != nil {
			return fmt.Errorf("server %q: %w", name, err)
		}
		servers = append(servers, mcpServer{name: name, file: path, rpcServer: rpcServer{Config: server, CWD: cwd}})
		return nil
	})
	if err != nil {
		return configError(err)
	}
	return servers, nil
}

func configuredMCPServer(name string, data json.RawMessage) (plane.ServerConfig, error) {
	var server plane.ServerConfig
	if name == "" {
		return server, errors.New("server names may not be empty")
	}
	if mcpServerName(name) != name {
		return server, errors.New("server names may only use [A-Za-z0-9-]")
	}
	err := json.Unmarshal(data, &server)
	return server, err
}

func (env environment) secretRef(v plane.SecretRef) string {
	if v.Env != "" {
		if x := env.get(v.Env); x != "" {
			return v.Prefix + x
		}
	}
	if v.Keychain != "" {
		if x, err := env.getSecret(v.Keychain); err == nil {
			return v.Prefix + x
		}
	}
	return ""
}

func (env environment) resolveMCPRef(server string, ref plane.SecretRef) (string, error) {
	switch {
	case ref.Literal != nil:
		return *ref.Literal, nil
	case ref.Env != "":
		value := env.get(ref.Env)
		if value == "" {
			return "", fmt.Errorf("MCP server %s: environment variable %s is not set", server, ref.Env)
		}
		return ref.Prefix + value, nil
	case ref.Keychain != "":
		value, err := env.getSecret(ref.Keychain)
		if err != nil {
			return "", fmt.Errorf("MCP server %s: keychain item %q not found (ada secret set %s)", server, ref.Keychain, ref.Keychain)
		}
		return ref.Prefix + value, nil
	default:
		return "", nil
	}
}

func (server mcpServer) resolveHeaders(env environment) (http.Header, error) {
	headers := make(http.Header, len(server.Headers)+len(server.Config.Headers))
	for _, header := range server.Headers {
		headers.Add(header.Name, header.Value)
	}
	for _, key := range server.Config.HeaderKeys() {
		value, err := env.resolveMCPRef(server.name, server.Config.Headers[key])
		if err != nil {
			return nil, err
		}
		headers.Set(key, value)
	}
	return headers, nil
}

func validMCPURL(raw string) bool {
	return plane.ValidateMCPURL(raw) == nil
}

func mcpServerName(label string) string {
	// The protocol replaces each non-ASCII byte separately.
	name := []byte(label)
	for i, b := range name {
		if !('a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' || b == '-') {
			name[i] = '-'
		}
	}
	return string(name)
}

func splitMCPName(name string) (server, tool string, ok bool) {
	suffix, ok := strings.CutPrefix(name, "mcp__")
	if !ok {
		return "", "", false
	}
	return strings.Cut(suffix, "__")
}

func (k *Kernel) scopeMCPServers(s Scope) []mcpServer {
	configured, _ := k.mcpConfig.forProject(k.scopeMCPProject(s))
	owner, extra := k.sessionRPCServers(s.Session)
	if len(extra) == 0 {
		return configured
	}
	servers := slices.Clone(configured)
	for _, name := range slices.Sorted(maps.Keys(extra)) {
		servers = append(servers, mcpServer{name: name, owner: owner, rpcServer: extra[name]})
	}
	return servers
}

func (k *Kernel) scopeMCPProject(s Scope) string {
	if s.Config.hostWorkspaceBase != "" && s.workspacePath() == k.mcpConfig.startupWorkspace {
		// The launch project keeps the server definitions loaded by the host at open.
		return k.mcpConfig.cwd
	}
	return s.Session.CWD
}

func (k *Kernel) mcpSource(s Scope, name string) (mcpServer, bool) {
	for _, server := range k.scopeMCPServers(s) {
		if server.name == name {
			return server, true
		}
	}
	return mcpServer{}, false
}

func (server mcpServer) catalogKey(env environment, cwd string) string {
	return server.catalogKeyBuilder(env, cwd)(server.accessToken())
}

func (server mcpServer) accessToken() string {
	if server.owner == "" && server.Config.URL != "" {
		if record, err := loadMCPOAuth(server.name, server.Config.URL); err == nil {
			return record.Token.AccessToken
		}
	}
	return ""
}

func (server mcpServer) catalogKeyBuilder(env environment, cwd string) func(string) string {
	var creds []string
	for _, v := range server.Config.Env {
		creds = append(creds, env.secretRef(v))
	}
	for _, v := range server.Config.Headers {
		creds = append(creds, env.secretRef(v))
	}
	prefix := server.catalogPrefix(cwd)
	slices.Sort(creds)
	return func(token string) string {
		values := creds
		if token != "" {
			values = append(slices.Clone(creds), token)
			slices.Sort(values)
		}
		return prefix + fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(values, "\x00"))))
	}
}

func (server mcpServer) catalogPrefix(cwd string) string {
	if server.owner != "" && server.Config.URL != "" {
		// ACP HTTP registrations are keyed by the server definition across workspaces.
		cwd = ""
	}
	key := strings.Join([]string{cmp.Or(server.CWD, cwd), server.name, server.file, rpcServerKey(server.rpcServer)}, "\x00")
	return fmt.Sprintf("%x:", sha256.Sum256([]byte(key)))
}

func mcpConnectionKey(s Scope, server mcpServer) string {
	key := server.catalogPrefix(s.Session.CWD)
	if server.owner != "" && server.Config.URL != "" {
		return key
	}
	key += s.permissionMode() + "\x00" + fmt.Sprint(s.Config.Network)
	if server.Config.Command != "" && (s.Config.Sandbox != "off" || !s.Config.Network) {
		// A shared process must have the same sandbox roots as its callers.
		key += "\x00" + s.Config.Sandbox + "\x00" + s.Session.CWD + "\x00" + wire.JSON(s.Config.WriteRoots)
	}
	return key
}

type mcpBinding struct {
	*mcp.ClientSession
	connection *plane.MCPConnection
	source     rpcServer
	catalogKey plane.MCPCacheKey
}

func (k *Kernel) connectMCP(ctx context.Context, s Scope, name string) (*mcpBinding, error) {
	server, found := k.mcpSource(s, name)
	if !found {
		return nil, fmt.Errorf("unknown MCP server %q", name)
	}
	return k.connectMCPServer(ctx, s, server)
}

func (k *Kernel) mcpProcessDirectory(s Scope, server mcpServer) string {
	if server.file == "" {
		return cmp.Or(server.CWD, k.CWD)
	}
	if server.CWD != k.CWD {
		return server.CWD
	}
	// User and startup project servers inherit the launch workspace.
	if k.Config.startupWorkspace(k.CWD) == "" {
		return ""
	}
	return s.Config.workspaceDirectory(k.mcpConfig.startupDir, k.mcpConfig.startupWorkspace)
}

func (k *Kernel) checkMCPProcessDirectory(s Scope, server mcpServer) error {
	if server.Config.URL == "" && k.mcpProcessDirectory(s, server) == "" {
		return server.processStartError(os.ErrNotExist)
	}
	return nil
}

func (server mcpServer) processStartError(err error) error {
	return fmt.Errorf("cannot start MCP server %s (%s): %w", server.name, server.Config.Command, processStartReason(err))
}

func (k *Kernel) connectMCPServer(ctx context.Context, s Scope, server mcpServer) (*mcpBinding, error) {
	if err := k.checkMCPProcessDirectory(s, server); err != nil {
		return nil, err
	}
	name, owner, rpcConfig := server.name, server.owner, server.rpcServer
	cfg := rpcConfig.Config
	if cfg.URL != "" {
		if !s.Config.Network {
			return nil, errors.New("network access is off")
		}
		if !validMCPURL(cfg.URL) {
			return nil, errors.New("MCP requires HTTPS outside loopback")
		}
	}
	headers, err := server.resolveHeaders(s.Config.env)
	if err != nil {
		return nil, err
	}
	var oauth auth.OAuthHandler
	if cfg.URL != "" {
		handler := &mcpOAuthHandler{
			name:          name,
			resource:      cfg.URL,
			transport:     k.llm.transport,
			clientManaged: owner != "",
			redact: func(text string) string {
				return Redact(s.Config.env.mcpRedactor(name, rpcConfig)(text))
			},
		}
		for key, values := range headers {
			if key == "Authorization" || slices.Contains(values, "") {
				handler.credentialHeaders = true
				break
			}
		}
		for _, ref := range cfg.Headers {
			if ref.Literal == nil {
				handler.credentialHeaders = true
				break
			}
		}
		oauth = handler
	}
	key := mcpConnectionKey(s, server)
	var conn *plane.MCPConnection
	if owner != "" {
		k.mu.Lock()
		if err := ctx.Err(); err != nil {
			k.mu.Unlock()
			return nil, err
		}
		if current, exists := k.rpcMCP[owner][name]; !exists || rpcServerKey(current) != rpcServerKey(rpcConfig) {
			k.mu.Unlock()
			return nil, errors.New("MCP server configuration changed")
		}
		conn, err = k.mcp.Borrow(key)
		if err == nil {
			if k.rpcMCPConnections == nil {
				k.rpcMCPConnections = map[string]string{}
			}
			k.rpcMCPConnections[key] = rpcRegistrationKey(name, rpcConfig)
		}
		k.mu.Unlock()
	} else {
		conn, err = k.mcp.Borrow(key)
	}
	if err != nil {
		return nil, err
	}
	cwd := cmp.Or(rpcConfig.CWD, s.Session.CWD)
	if owner != "" {
		// ACP advertises the registered stdio cwd, or the launch directory when empty.
		cwd = k.mcpProcessDirectory(s, server)
	}
	catalogPrefix := server.catalogPrefix(s.Session.CWD)
	client, err := conn.Connect(ctx, cfg, name, cwd, func() (*exec.Cmd, error) {
		var env []string
		for _, key := range cfg.EnvKeys() {
			value, err := s.Config.env.resolveMCPRef(name, cfg.Env[key])
			if err != nil {
				return nil, err
			}
			env = append(env, key+"="+value)
		}
		var extra []string
		if cwd != s.Session.CWD {
			extra = []string{cwd}
			if owner != "" {
				extra[0] = k.sessionWorkspace(cwd)
			}
		}
		cmd, err := sandboxCommand(k.ctx, s.Config, s.Session.CWD, extra, "", cfg.Command, cfg.Args...)
		if err != nil {
			return nil, server.processStartError(err)
		}
		cmd.Dir = k.mcpProcessDirectory(s, server)
		cmd.Env = append(cmd.Env, env...)
		for _, entry := range rpcConfig.Env {
			cmd.Env = append(cmd.Env, entry.Name+"="+entry.Value)
		}
		return cmd, nil
	}, headers, oauth, func() { _ = k.Store.DropMCPCatalog(catalogPrefix) })
	if err != nil {
		conn.Release()
		if pathErr, ok := err.(*os.PathError); cfg.Command != "" && ok && pathErr.Op == "fork/exec" {
			return nil, server.processStartError(err)
		}
		return nil, err
	}
	keyForToken := server.catalogKeyBuilder(s.Config.env, s.Session.CWD)
	catalogKey := plane.MCPCacheKey{Current: keyForToken(server.accessToken())}
	if cfg.URL != "" && owner == "" {
		catalogKey.FromAccessToken = keyForToken
	}
	return &mcpBinding{ClientSession: client, connection: conn, source: rpcConfig, catalogKey: catalogKey}, nil
}

func (env environment) mcpRedactor(name string, source rpcServer) func(string) string {
	conf := source.Config
	var values []trackedSecret
	add := func(value, label string) {
		if value != "" {
			values = append(values, trackedSecret{value: value, label: label})
		}
	}
	for _, entry := range source.Env {
		add(entry.Value, entry.Name)
	}
	for _, header := range source.Headers {
		add(header.Value, header.Name)
	}
	if record, err := loadMCPOAuth(name, conf.URL); err == nil {
		add(record.Token.AccessToken, "mcp-oauth:"+name)
		add(record.Token.RefreshToken, "mcp-oauth:"+name)
	}
	for _, refs := range []map[string]plane.SecretRef{conf.Env, conf.Headers} {
		for key, ref := range refs {
			label := ref.Env
			if label == "" {
				label = key
			}
			add(env.secretRef(ref), label)
		}
	}
	// An earlier declaration can share a prefix with the effective credential.
	slices.SortStableFunc(values, func(a, b trackedSecret) int { return cmp.Compare(len(b.value), len(a.value)) })
	pairs := make([]string, 0, 2*len(values))
	for _, secret := range values {
		pairs = append(pairs, secret.value, "[REDACTED:"+secret.label+"]")
	}
	return strings.NewReplacer(pairs...).Replace
}

const mcpReadTimeout = 30 * time.Second
