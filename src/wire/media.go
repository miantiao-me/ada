package wire

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"
)

type AudioSupport uint8

const (
	AudioNone AudioSupport = iota
	AudioWAVMP3
	AudioAll
)

type MediaCaps struct {
	Images bool
	PDF    bool
	Audio  AudioSupport
}

// Attachment is the media representation carried alongside tool result text.
type Attachment struct {
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	Name      string `json:"name,omitempty"`
}

func (b Block) hasInlineMedia() bool {
	return Str(b.Source["media_type"]) != "" && Str(b.Source["data"]) != ""
}

func (b Block) inlineMediaKind() string {
	switch b.Type {
	case "image", "document", "audio":
		if b.hasInlineMedia() {
			return mediaKind(Str(b.Source["media_type"]))
		}
	}
	return ""
}

func mediaKind(mediaType string) string {
	mediaType = mediaTypeEssence(mediaType)
	switch {
	case mediaType == "application/pdf":
		return "document"
	case strings.HasPrefix(mediaType, "audio/"):
		return "audio"
	default:
		return "image"
	}
}

func (a Attachment) block() (Block, bool) {
	if a.MediaType == "" || a.Data == "" {
		return Block{}, false
	}
	return Block{Type: mediaKind(a.MediaType), Title: a.Name, Source: Object{"type": "base64", "media_type": a.MediaType, "data": a.Data}}, true
}

func ToolResultBlock(id, text string, isError bool, media []Block) Block {
	result := Block{Type: "tool_result", ToolID: id, Content: text, IsError: isError}
	for _, b := range media {
		item := Attachment{MediaType: Str(b.Source["media_type"]), Data: Str(b.Source["data"]),
			Name: cmp.Or(b.Title, b.Name, Str(b.Source["name"]))}
		if item.MediaType == "" || item.Data == "" {
			continue
		}
		switch b.Type {
		case "image":
			result.Images = append(result.Images, item)
		case "document", "audio":
			result.Attachments = append(result.Attachments, item)
		}
	}
	return result
}

func (b Block) ToolResultContent() (string, []Block) {
	text, media := toolResultContent(b.Content)
	if len(b.Images) == 0 && len(b.Attachments) == 0 {
		return text, media
	}
	media = make([]Block, 0, len(b.Images)+len(b.Attachments))
	for _, group := range [][]Attachment{b.Images, b.Attachments} {
		for _, attachment := range group {
			if part, ok := attachment.block(); ok {
				media = append(media, part)
			}
		}
	}
	return text, media
}

func (c MediaCaps) omitted(b Block) string {
	name := cmp.Or(b.Title, Str(b.Source["name"]))
	if name != "" {
		name = ` "` + name + `"`
	}
	switch b.inlineMediaKind() {
	case "image":
		if !c.Images {
			return "[image omitted: the current model does not accept images]"
		}
	case "document":
		if !c.PDF {
			return "[PDF" + name + " omitted: the current model does not accept PDFs]"
		}
	case "audio":
		if c.Audio == AudioNone {
			return "[audio" + name + " omitted: the current model does not accept audio]"
		}
		if c.Audio == AudioWAVMP3 && audioFormat(b) == "" {
			return fmt.Sprintf("[audio%s (%s) omitted: this API only accepts WAV and MP3 audio]", name, Str(b.Source["media_type"]))
		}
	}
	return ""
}

func mediaTypeEssence(mediaType string) string {
	bare, _, _ := strings.Cut(mediaType, ";")
	return strings.ToLower(strings.TrimSpace(bare))
}

func audioFormat(b Block) string {
	switch mediaTypeEssence(Str(b.Source["media_type"])) {
	case "audio/wav", "audio/wave", "audio/x-wav":
		return "wav"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	default:
		return ""
	}
}

// Older Ada sessions and plugins can carry attachments inside content.
func toolResultContent(content any) (string, []Block) {
	if text, ok := content.(string); ok {
		return text, nil
	}
	var parts []Block
	switch v := content.(type) {
	case []Block:
		parts = v
	case []any:
		for _, item := range v {
			p := Obj(item)
			if b, ok := item.(Block); ok {
				parts = append(parts, b)
			} else if t := Str(p["type"]); t != "" {
				parts = append(parts, Block{Type: t, Text: Str(p["text"]), Title: Str(p["title"]), Name: Str(p["name"]), Source: Obj(p["source"])})
			}
		}
	default:
		if v == nil {
			return "", nil
		}
		return JSON(v), nil
	}
	var text strings.Builder
	var media []Block
	for _, part := range parts {
		switch part.Type {
		case "text":
			text.WriteString(part.Text)
		case "image", "document", "audio":
			if kind := part.inlineMediaKind(); kind != "" {
				part.Type = kind
				media = append(media, part)
			}
		}
	}
	return text.String(), media
}

func (c MediaCaps) filterToolResult(b Block) (Block, bool) {
	text, nested := toolResultContent(b.Content)
	images, attachments := b.Images, b.Attachments
	if len(images) == 0 && len(attachments) == 0 {
		if len(nested) == 0 {
			return b, false
		}
		legacy := ToolResultBlock(b.ToolID, text, b.IsError, nested)
		images, attachments = legacy.Images, legacy.Attachments
	}
	var keptImages, keptAttachments []Attachment
	var notes []string
	droppedImages := 0
	for _, image := range images {
		if item, ok := image.block(); ok {
			if c.omitted(item) == "" {
				keptImages = append(keptImages, image)
			} else {
				droppedImages++
			}
		}
	}
	for _, attachment := range attachments {
		if item, ok := attachment.block(); ok {
			if note := c.omitted(item); note == "" {
				keptAttachments = append(keptAttachments, attachment)
			} else {
				notes = append(notes, note)
			}
		}
	}
	if droppedImages == 0 && len(notes) == 0 {
		return b, false
	}
	if droppedImages > 0 {
		noun := "images"
		if droppedImages == 1 {
			noun = "image"
		}
		text += fmt.Sprintf("\n[%d %s omitted: the current model does not accept images]", droppedImages, noun)
	}
	for _, note := range notes {
		text += "\n" + note
	}
	filtered := b
	filtered.Content, filtered.Images, filtered.Attachments = text, keptImages, keptAttachments
	if raw := b.nativeAnthropicContent(); raw != nil {
		// Replace just the filtered fields so the encoder can still use the plugin's metadata.
		fields := maps.Clone(raw)
		fields["content"] = filtered.Content
		if len(filtered.Images) == 0 {
			delete(fields, "images")
		} else {
			fields["images"] = filtered.Images
		}
		if len(filtered.Attachments) == 0 {
			delete(fields, "attachments")
		} else {
			fields["attachments"] = filtered.Attachments
		}
		filtered.pluginInput = fields
	}
	return filtered, true
}

// FilterMedia preserves the canonical history when a turn uses a different model.
func FilterMedia(messages []Message, caps MediaCaps) []Message {
	var out []Message
	for i, message := range messages {
		var content []Block
		for j, block := range message.Content {
			updated, changed := block, false
			if block.Type == "tool_result" {
				updated, changed = caps.filterToolResult(block)
			} else if note := caps.omitted(block); note != "" {
				updated, changed = Block{Type: "text", Text: note}, true
			}
			if changed {
				if content == nil {
					content = slices.Clone(message.Content)
				}
				content[j] = updated
			}
		}
		if content != nil {
			if out == nil {
				out = slices.Clone(messages)
			}
			out[i].Content = content
		}
	}
	if out == nil {
		return messages
	}
	return out
}
