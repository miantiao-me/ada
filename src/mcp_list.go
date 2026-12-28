package ada

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type MCPServerInfo struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Target    string `json:"target"`
	Tools     int    `json:"cached_tools"`
	Auth      string `json:"auth"`
}

func diagnosticURL(value string) string {
	u, err := url.Parse(value)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return "[invalid URL]"
	}
	return u.Scheme + "://" + u.Host
}

func (k *Kernel) MCPServers() []MCPServerInfo {
	servers, _ := k.mcpConfig.forProject(k.CWD)
	rows := make([]MCPServerInfo, 0, len(servers))
	for _, s := range servers {
		transport, target := "stdio", s.Config.Command
		if s.Config.URL != "" {
			transport, target = "http", diagnosticURL(s.Config.URL)
		}
		rows = append(rows, MCPServerInfo{s.name, transport, k.Config.Redact(target), k.Store.MCPToolCount(s.catalogPrefix(k.CWD)), mcpAuthStatus(s.name, s.Config)})
	}
	return rows
}

func (k *Kernel) MCPList(out io.Writer) {
	servers := k.MCPServers()
	if len(servers) == 0 {
		fmt.Fprintln(out, "no MCP servers configured (.ada/mcp.json or ~/.config/ada/mcp.json)")
		return
	}
	width := 4
	for _, server := range servers {
		width = max(width, len(server.Name))
	}
	for _, server := range servers {
		cache := "not cached"
		switch n := server.Tools; n {
		case 0:
		case 1:
			cache = "1 tool cached"
		default:
			cache = fmt.Sprintf("%d tools cached", n)
		}
		fmt.Fprintf(out, "%-*s  %-5s  %-16s  auth: %s\n%*s%s\n", width, server.Name, server.Transport, cache, server.Auth, width+2, "", server.Target)
	}
}

func mcpAuthStatus(name string, conf plane.ServerConfig) string {
	if conf.URL == "" {
		for _, ref := range conf.Env {
			if ref.Literal == nil || *ref.Literal == "" {
				return "env refs"
			}
		}
		return "none"
	}
	if record, err := loadMCPOAuth(name, conf.URL); err == nil {
		token := record.Token
		if token.AccessToken != "" || token.RefreshToken != "" {
			now := time.Now()
			switch {
			case record.tokenExpired(now):
				if token.RefreshToken != "" {
					return "oauth (expired; refreshed on next use)"
				}
				return "oauth (expired; run ada mcp login)"
			case !token.Expiry.IsZero():
				secondsLeft := token.Expiry.Unix() - now.Unix()
				return fmt.Sprintf("oauth (logged in, token expires in %dm)", (secondsLeft+59)/60)
			default:
				return "oauth (logged in)"
			}
		}
	}
	for _, ref := range conf.Headers {
		if ref.Literal == nil || *ref.Literal == "" {
			return "headers"
		}
	}
	if conf.OAuth.Configured {
		return "oauth (not logged in)"
	}
	return "none"
}

func mcpCLIError(err error) error {
	if rejected, ok := errors.AsType[mcpHeadersRejected](err); ok {
		return rejected
	}
	if changed, ok := errors.AsType[mcpIssuerChanged](err); ok {
		return changed
	}
	if login, ok := errors.AsType[mcpLoginRequired](err); ok {
		return login
	}
	if forbidden, ok := errors.AsType[mcpForbidden](err); ok {
		return forbidden
	}
	return err
}

func mcpServersNamed(servers []mcpServer, name string) []mcpServer {
	if name == "" {
		return servers
	}
	var matching []mcpServer
	for _, server := range servers {
		if server.name == name {
			matching = append(matching, server)
		}
	}
	return matching
}

func (k *Kernel) MCPListItems(ctx context.Context, kind, name string) (wire.Object, error) {
	s := Scope{Session: Session{CWD: k.CWD}, Config: k.Config}
	rows, messages, err := k.collectMCPItems(ctx, s, kind, name)
	if err != nil {
		return nil, err
	}
	return wire.Object{kind: rows, "errors": messages}, nil
}

func (k *Kernel) collectMCPItems(ctx context.Context, s Scope, kind, name string) ([]wire.Object, string, error) {
	servers := mcpServersNamed(k.scopeMCPServers(s), name)
	if name != "" && len(servers) == 0 {
		return nil, "", fmt.Errorf("unknown MCP server %q", name)
	}
	type listed struct {
		server string
		rows   []wire.Object
		err    error
	}
	results := make(chan listed, len(servers))
	for _, server := range servers {
		go func() {
			ctx, cancel := context.WithTimeout(ctx, mcpReadTimeout)
			defer cancel()
			rows, err := k.listMCPItems(ctx, s, kind, server, name != "")
			results <- listed{server.name, rows, err}
		}()
	}
	rows := []wire.Object{}
	var messages []string
	for range servers {
		result := <-results
		if result.err == nil {
			rows = append(rows, result.rows...)
			continue
		}
		err := mcpCLIError(result.err)
		if name != "" {
			messages = append(messages, err.Error())
		} else {
			messages = append(messages, result.server+": "+firstLine(Redact(err.Error()), 200))
		}
	}
	errorsText := strings.Join(messages, "; ")
	if name != "" && len(messages) > 0 {
		return nil, "", errors.New(errorsText)
	}
	return rows, errorsText, nil
}

func (k *Kernel) listMCPItems(ctx context.Context, s Scope, kind string, entry mcpServer, strict bool) ([]wire.Object, error) {
	server := entry.name
	if !strict && k.skipMCPList(s, entry, kind) {
		return nil, nil
	}
	c, err := k.connectMCPServer(ctx, s, entry)
	if err != nil {
		return nil, err
	}
	defer c.connection.Release()
	if !providesMCPList(c.connection.InitializeResult().Capabilities, kind) {
		if strict {
			return nil, fmt.Errorf("MCP server %s does not provide %s", server, kind)
		}
		return nil, nil
	}
	redact := s.Config.env.mcpRedactor(server, c.source)
	safe := func(value string) string { return Redact(redact(value)) }
	var rows []wire.Object
	if kind == "resources" {
		resources, err := c.connection.Resources(ctx, c.ClientSession, c.catalogKey)
		if err != nil {
			return nil, errors.New(safe(mcpCLIError(err).Error()))
		}
		for _, r := range resources {
			rows = append(rows, wire.Object{
				"server": server, "uri": safe(r.URI), "name": safe(r.Name), "description": safe(r.Description), "mimeType": safe(r.MIMEType),
			})
		}
	} else {
		prompts, err := c.connection.Prompts(ctx, c.ClientSession, c.catalogKey)
		if err != nil {
			return nil, errors.New(safe(mcpCLIError(err).Error()))
		}
		for _, p := range prompts {
			args := make([]wire.Object, 0, len(p.Arguments))
			for _, a := range p.Arguments {
				args = append(args, wire.Object{"name": safe(a.Name), "description": safe(a.Description), "required": a.Required})
			}
			rows = append(rows, wire.Object{"server": server, "name": safe(p.Name), "description": safe(p.Description), "arguments": args})
		}
	}
	return rows, nil
}

func (k *Kernel) skipMCPList(s Scope, server mcpServer, kind string) bool {
	caps, known := k.mcp.KnownCapabilities(mcpConnectionKey(s, server))
	return known && !providesMCPList(caps, kind)
}

func providesMCPList(caps *mcp.ServerCapabilities, kind string) bool {
	return caps != nil && (kind == "resources" && caps.Resources != nil || kind == "prompts" && caps.Prompts != nil)
}
