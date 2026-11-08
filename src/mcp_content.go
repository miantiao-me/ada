package ada

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/miantiao-me/ada/src/plane"
	"github.com/miantiao-me/ada/src/wire"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mcpRendered struct {
	text   strings.Builder
	images []wire.Attachment
}

func (r *mcpRendered) line(text string) {
	if r.text.Len() > 0 {
		r.text.WriteByte('\n')
	}
	r.text.WriteString(text)
}

func (r *mcpRendered) image(mime string, data []byte, meta mcp.Meta) bool {
	if !plane.MCPImageType(mime) {
		return false
	}
	encoded := plane.EncodeMCPImage(data, meta)
	if encoded == "" {
		return false
	}
	r.images = append(r.images, wire.Attachment{MediaType: strings.ToLower(mime), Data: encoded})
	return true
}

func mcpImageBlocks(images []wire.Attachment) []wire.Block {
	var blocks []wire.Block
	for _, img := range images {
		blocks = append(blocks, wire.Block{
			Type:   "image",
			Source: wire.Object{"type": "base64", "media_type": img.MediaType, "data": img.Data},
		})
	}
	return blocks
}

func (r *mcpRendered) resource(resource *mcp.ResourceContents, header bool) {
	if header {
		r.line("--- " + resource.URI)
	}
	if resource.Blob == nil {
		r.line(resource.Text)
		return
	}
	if !r.image(resource.MIMEType, resource.Blob, resource.Meta) {
		r.line(fmt.Sprintf("[resource %s: %s, %d bytes]", resource.URI, cmp.Or(resource.MIMEType, "application/octet-stream"), len(resource.Blob)))
	}
}

func (r *mcpRendered) block(content mcp.Content) {
	switch content := content.(type) {
	case *mcp.TextContent:
		r.line(content.Text)
	case *mcp.ImageContent:
		if !r.image(content.MIMEType, content.Data, content.Meta) {
			r.line("[image: " + content.MIMEType + "]")
		}
	case *mcp.AudioContent:
		r.line("[audio: " + content.MIMEType + "]")
	case *mcp.EmbeddedResource:
		r.resource(content.Resource, false)
	case *mcp.ResourceLink:
		text := content.URI
		if content.Name != "" {
			text += " (" + content.Name + ")"
		}
		r.line(text)
	default:
		r.line(wire.JSON(content))
	}
}

func (k *Kernel) MCPRead(ctx context.Context, server, uri string) (wire.Object, error) {
	s := Scope{Session: Session{CWD: k.CWD}, Config: k.Config}
	text, images, err := k.fetchMCPResource(ctx, s, server, uri)
	if err != nil {
		return nil, mcpCLIError(err)
	}
	out := wire.Object{"content": text}
	if len(images) != 0 {
		out["images"] = images
	}
	return out, nil
}
