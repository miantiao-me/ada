package wire

import (
	"slices"
	"strings"
	"testing"
)

func TestModelMediaFilterPreservesHistory(t *testing.T) {
	image := Block{Type: "image", Source: Object{"media_type": "image/png", "data": "png"}}
	pdf := Block{Type: "document", Title: "guide.pdf", Source: Object{"media_type": "application/pdf", "data": "pdf"}}
	audio := Block{Type: "audio", Title: "clip.ogg", Source: Object{"media_type": "audio/ogg", "data": "ogg"}}
	saved := Parse(JSON(Object{"parts": []Block{{Type: "text", Text: "Tool output."}, image, pdf, audio}}))["parts"]
	msg := []Message{{Role: "user", Content: []Block{image, pdf, audio, {Type: "tool_result", Content: saved}}}}

	filtered := FilterMedia(msg, MediaCaps{Images: true, Audio: AudioWAVMP3})[0].Content
	if filtered[0].Type != "image" || filtered[1].Text != `[PDF "guide.pdf" omitted: the current model does not accept PDFs]` ||
		filtered[2].Text != `[audio "clip.ogg" (audio/ogg) omitted: this API only accepts WAV and MP3 audio]` {
		t.Fatalf("filtered user attachments: %s", JSON(filtered))
	}
	text, media := filtered[3].ToolResultContent()
	if len(media) != 1 || media[0].Type != "image" ||
		text != "Tool output.\n"+filtered[1].Text+"\n"+filtered[2].Text {
		t.Fatalf("filtered tool output: %s", JSON(filtered[3]))
	}
	if msg[0].Content[1].Type != "document" || len(Arr(msg[0].Content[3].Content)) != 4 {
		t.Fatal("filter changed the saved history")
	}
}

func TestMediaFilterUsesTheStoredFilenameInOmissionText(t *testing.T) {
	const pdfName = `Plan "Draft" café.pdf`
	const audioName = `Voice "Take" \ final.ogg`
	pdf := Block{Type: "document", Title: pdfName, Source: Object{"media_type": "application/pdf", "data": "cGRm"}}
	audio := Block{Type: "audio", Title: audioName, Source: Object{"media_type": "audio/ogg", "data": "b2dn"}}
	for _, test := range []struct {
		name  string
		block Block
		caps  MediaCaps
		want  string
	}{
		{"PDF", pdf, MediaCaps{}, `[PDF "` + pdfName + `" omitted: the current model does not accept PDFs]`},
		{"audio", audio, MediaCaps{}, `[audio "` + audioName + `" omitted: the current model does not accept audio]`},
		{"Chat Completions audio", audio, MediaCaps{Audio: AudioWAVMP3}, `[audio "` + audioName + `" (audio/ogg) omitted: this API only accepts WAV and MP3 audio]`},
	} {
		t.Run(test.name, func(t *testing.T) {
			messages := []Message{{Role: "user", Content: []Block{
				test.block, ToolResultBlock("read", "Read fixture.", false, []Block{test.block}),
			}}}
			original := JSON(messages)
			filtered := FilterMedia(messages, test.caps)[0].Content
			if filtered[0].Type != "text" || filtered[0].Text != test.want {
				t.Errorf("prompt attachment = %s, want %q", JSON(filtered[0]), test.want)
			}
			if got, media := filtered[1].ToolResultContent(); got != "Read fixture.\n"+test.want || len(media) != 0 {
				t.Errorf("tool result = %s, want %q", JSON(filtered[1]), "Read fixture.\n"+test.want)
			}
			if got := JSON(FilterMedia(messages, MediaCaps{PDF: true, Audio: AudioAll})); got != original {
				t.Fatalf("switching back lost the saved media: %s", got)
			}
		})
	}
}

func TestMediaFilterKeepsToolResultMetadata(t *testing.T) {
	input := Parse(`{"messages":[{"role":"user","content":[{
		"type":"tool_result","tool_use_id":"fixture.media","is_error":false,"content":"Read fixture.",
		"cache_control":{"type":"ephemeral","ttl":"1h"},"_fixture":"private",
		"images":[{"name":"figure.png","media_type":"image/png","data":"cG5n"}],
		"attachments":[{"name":"guide.pdf","media_type":"Application/PDF; name=guide.pdf","data":"cGRm"}]
	}]}]}`)
	messages, err := DecodePluginMessages(Arr(input["messages"]))
	if err != nil {
		t.Fatal(err)
	}
	original := JSON(messages)
	req := Request{Messages: FilterMedia(messages, MediaCaps{Images: true})}
	message := Obj(Arr(Anthropic(req)["messages"])[0])
	block := Obj(Arr(message["content"])[0])
	if block["tool_use_id"] != "fixture_media" || block["is_error"] != false ||
		Str(Obj(block["cache_control"])["ttl"]) != "1h" || block["_fixture"] != nil {
		t.Fatalf("tool result fields changed: %s", JSON(block))
	}
	var content []Block
	ok := UnmarshalExact([]byte(JSON(block["content"])), &content) == nil
	wantText := "Read fixture.\n" + `[PDF "guide.pdf" omitted: the current model does not accept PDFs]`
	if !ok || len(content) != 2 || content[0].Text != wantText ||
		content[1].Type != "image" || content[1].Title != "" || content[1].Source["data"] != "cG5n" {
		t.Fatalf("filtered tool result: %s", JSON(block))
	}
	req.Messages = FilterMedia(messages, MediaCaps{})
	message = Obj(Arr(Anthropic(req)["messages"])[0])
	block = Obj(Arr(message["content"])[0])
	wantText = "Read fixture.\n[1 image omitted: the current model does not accept images]\n" +
		`[PDF "guide.pdf" omitted: the current model does not accept PDFs]`
	if block["content"] != wantText || Obj(block["cache_control"])["ttl"] != "1h" || block["is_error"] != false {
		t.Fatalf("filtered text tool result: %s", JSON(block))
	}
	if JSON(messages) != original {
		t.Fatal("filter changed the saved history")
	}
}

func TestMediaFilterKeepsToolAttachmentOrderAndGroups(t *testing.T) {
	output := Block{Type: "tool_result", ToolID: "fixture", Content: "Read fixture.",
		Images: []Attachment{{Name: "photo.png", MediaType: "image/png", Data: "cG5n"}},
		Attachments: []Attachment{
			{Name: "guide.pdf", MediaType: "application/pdf", Data: "cGRm"},
			{Name: "diagram.png", MediaType: "image/png", Data: "cG5n"},
			{Name: "voice.ogg", MediaType: "audio/ogg", Data: "b2dn"},
		},
	}
	messages := []Message{{Role: "user", Content: []Block{output}}}
	filtered := FilterMedia(messages, MediaCaps{Images: true, PDF: true})[0].Content[0]
	if !slices.Equal(filtered.Images, output.Images) || !slices.Equal(filtered.Attachments, output.Attachments[:2]) {
		t.Fatalf("filtered tool result changed its media groups: %s", JSON(filtered))
	}
	chat := Completions(Request{Messages: FilterMedia(messages, MediaCaps{Images: true})})
	tool := Obj(Arr(chat["messages"])[1])
	if !strings.HasSuffix(Str(tool["content"]), "[2 attachments attached in the next message]") {
		t.Fatalf("tool result did not preserve its attachment group: %s", JSON(tool))
	}
	textOnly := FilterMedia(messages, MediaCaps{})[0].Content[0]
	want := "Read fixture.\n[1 image omitted: the current model does not accept images]\n" +
		`[PDF "guide.pdf" omitted: the current model does not accept PDFs]` + "\n" +
		"[image omitted: the current model does not accept images]\n" +
		`[audio "voice.ogg" omitted: the current model does not accept audio]`
	if textOnly.Content != want || len(textOnly.Images)+len(textOnly.Attachments) != 0 {
		t.Fatalf("filtered text-only tool result = %s, want %q", JSON(textOnly), want)
	}
}

func TestModelSwitchSkipsIncompleteInlineMedia(t *testing.T) {
	image := Block{Type: "image", Source: Object{"type": "base64", "media_type": "image/png", "data": "cG5n"}}
	document := Block{Type: "document", Title: "guide.pdf", Source: Object{"media_type": "application/pdf", "data": "cGRm"}}
	audio := Block{Type: "audio", Title: "clip.wav", Source: Object{"media_type": "audio/wav", "data": "d2F2"}}
	toolText := Block{Type: "text", Text: "Read the attachment."}
	incomplete := []Block{
		{Type: "image", Source: Object{"media_type": "image/png", "data": ""}},
		{Type: "document", Title: "missing-mime.pdf", Source: Object{"data": "Zml4dHVyZQ=="}},
		{Type: "audio", Title: "missing-source.wav"},
	}
	valid := []Block{image, document, audio}
	withIncomplete := append(append([]Block{}, valid...), incomplete...)
	conversation := func(media []Block) []Message {
		user := append([]Block{{Type: "text", Text: "Resume the saved conversation."}}, media...)
		oldOutput := append([]Block{toolText}, media...)
		return []Message{
			{Role: "user", Content: user},
			{Role: "assistant", Source: "anthropic-messages|fixture/previous", Content: []Block{
				{Type: "thinking", Thinking: "Native reasoning.", Signature: "previous-model-only"},
				{Type: "tool_use", ID: "call_fixture", Name: "read", Input: Object{"path": "guide.pdf"}},
			}},
			{Role: "user", Content: []Block{{Type: "tool_result", ToolID: "call_fixture", Content: oldOutput}}},
		}
	}
	for _, tc := range []struct {
		name  string
		build func(Request) Object
		caps  MediaCaps
	}{
		{"Responses", Responses, MediaCaps{Images: true, PDF: true}},
		{"Chat Completions", Completions, MediaCaps{Images: true, PDF: true, Audio: AudioWAVMP3}},
		{"Gemini", Gemini, MediaCaps{Images: true, PDF: true, Audio: AudioAll}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, caps := range []MediaCaps{tc.caps, {}} {
				body := func(media []Block) string {
					return JSON(tc.build(Request{ModelRef: "fixture/next", Messages: FilterMedia(conversation(media), caps)}))
				}
				want := body(valid)
				if got := body(withIncomplete); got != want {
					t.Errorf("request with incomplete media = %s, want %s", got, want)
				}
			}
		})
	}
}

func TestModelSwitchUsesAttachmentMIME(t *testing.T) {
	media := []Block{
		{Type: "image", Title: "guide.pdf", Source: Object{"media_type": "application/pdf", "data": "cGRm"}},
		{Type: "document", Title: "photo.png", Source: Object{"media_type": "image/png", "data": "cG5n"}},
		{Type: "image", Title: "clip.wav", Source: Object{"media_type": "audio/wav", "data": "d2F2"}},
	}
	canonical := slices.Clone(media)
	canonical[0].Type, canonical[1].Type, canonical[2].Type = "document", "image", "audio"
	request := func(attachments []Block, caps MediaCaps) Request {
		return Request{Messages: FilterMedia([]Message{
			{Role: "user", Content: attachments},
			{Role: "assistant", Content: []Block{{Type: "tool_use", ID: "fixture", Name: "read"}}},
			{Role: "user", Content: []Block{{Type: "tool_result", ToolID: "fixture", Content: attachments}}},
		}, caps)}
	}
	for _, provider := range []struct {
		name  string
		build func(Request) Object
		audio AudioSupport
	}{
		{"Responses", Responses, AudioNone},
		{"Chat Completions", Completions, AudioWAVMP3},
		{"Gemini", Gemini, AudioAll},
	} {
		t.Run(provider.name, func(t *testing.T) {
			for _, caps := range []MediaCaps{{Images: true, PDF: true, Audio: provider.audio}, {Images: true}, {PDF: true}, {Audio: provider.audio}} {
				want := JSON(provider.build(request(canonical, caps)))
				if got := JSON(provider.build(request(media, caps))); got != want {
					t.Errorf("request differs from MIME-equivalent history for %+v\ngot  %s\nwant %s", caps, got, want)
				}
			}
		})
	}
}

func TestMediaInProviderToolResults(t *testing.T) {
	doc := Block{Type: "document", Title: "docs/guide.pdf", Source: Object{"media_type": "application/pdf", "data": "cGRm"}}
	clip := Block{Type: "audio", Source: Object{"media_type": "Audio/WAV; rate=16000", "data": "d2F2"}}
	req := Request{Messages: []Message{{Role: "user", Content: []Block{
		ToolResultBlock("read", "Read.", false, []Block{doc}),
		{Type: "text", Text: "Prompt."},
		clip,
	}}}}
	chat := JSON(Completions(req))
	for _, want := range []string{
		`"content":"Read.\n[1 attachment attached in the next message]","role":"tool"`,
		`"type":"file"`,
		`"filename":"guide.pdf"`,
		`"input_audio":{"data":"d2F2","format":"wav"}`,
	} {
		if !strings.Contains(chat, want) {
			t.Errorf("Chat Completions missing %s: %s", want, chat)
		}
	}
	items := objects(Responses(req)["input"])
	if len(items) == 0 || items[0]["type"] != "function_call_output" {
		t.Fatalf("missing tool output: %v", items)
	}
	output := objects(items[0]["output"])
	if len(output) != 2 || output[0]["text"] != "Read." || output[1]["type"] != "input_file" || output[1]["filename"] != "guide.pdf" {
		t.Errorf("Responses tool output did not carry the input file: %v", output)
	}
	gemini := JSON(Gemini(req))
	for _, want := range []string{`"response":{"output":"Read."}`, `"mimeType":"application/pdf"`, `"mimeType":"Audio/WAV; rate=16000"`} {
		if !strings.Contains(gemini, want) {
			t.Errorf("Gemini missing %s: %s", want, gemini)
		}
	}
	anthropic := JSON(Anthropic(req))
	if !strings.Contains(anthropic, `"title":"docs/guide.pdf"`) || !strings.Contains(anthropic, `"type":"document"`) || !strings.Contains(anthropic, `"text":"Read."`) ||
		strings.Contains(anthropic, `"attachments":`) {
		t.Errorf("Messages tool result did not carry document content: %s", anthropic)
	}
}

func TestLargeMediaInProviderRequests(t *testing.T) {
	data := strings.Repeat("YWJj", 2048)
	image := Block{Type: "image", Source: Object{"media_type": "image/png", "type": "base64", "data": data}}
	result := ToolResultBlock("call_1", "captured", false, []Block{image})
	for _, api := range []string{"anthropic", "gemini", "responses", "completions"} {
		t.Run(api, func(t *testing.T) {
			req := ProviderRequest{API: api}
			req.Messages = []Message{{Role: "user", Content: []Block{image}}, {Role: "assistant", Content: []Block{{Type: "tool_use", Name: "snap", ID: "call_1", Input: Object{}}}}, {Role: "user", Content: []Block{result}}}
			plan, err := EncodeProvider(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			body := JSON(plan.Body)
			if strings.Count(body, data) != 2 || strings.Contains(body, "ada-media-") {
				t.Fatalf("lost media in %s request", api)
			}
			if image.Source["data"] != data || result.Images[0].Data != data {
				t.Fatal("changed the original history")
			}
		})
	}
}
