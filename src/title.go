package ada

import (
	"fmt"
	"strings"
	"time"

	"github.com/miantiao-me/ada/plugins"
	"github.com/miantiao-me/ada/src/wire"
)

const titleLimit = 80
const titleInputLimit = 2000

type generatedTitle struct {
	scope       Scope
	placeholder string
	text        string
}

// nameSession announces the placeholder and returns the work to start after turn_start.
func (k *Kernel) nameSession(s Scope, prompt, command string) func() {
	if s.Depth > 0 || s.Session.Title != "" {
		return nil
	}
	const space = " \t\r\n"
	prompt = strings.Trim(prompt, space)
	text := prompt
	if command != "" {
		text = command
	}
	line, _, _ := strings.Cut(text, "\n")
	placeholder := strings.Trim(firstLine(Redact(line), titleLimit), space)
	if placeholder == "" {
		return nil
	}
	if changed, err := k.Store.replaceTitle(s.Session.ID, "", placeholder); err != nil || !changed {
		return nil
	}
	s.Update(Update{Kind: "title", Text: placeholder})
	if prompt == "" || s.Config.Titles == false || s.replay || k.llm.mock != nil && !k.llm.hasMockRole("title") {
		return nil
	}
	model := smallModel(s.Config, s.Config.Model)
	requested, explicit := s.Config.Titles.(string)
	if !explicit {
		requested = s.Config.titleModel
	}
	if requested != "" {
		var ok bool
		model, ok = resolveModel(s.Config, requested)
		if !ok || !supportedWireAPI(ModelDetails(s.Config, model).API) {
			s.Update(Update{Kind: "notice", Text: Redact(fmt.Sprintf("unknown titles model %q; sessions keep their first line as the title", requested))})
			return nil
		}
	}
	prompt = prompt[:utf8Cut(prompt, titleInputLimit)]
	fast := k.defaultFastMode()
	return func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.ctx.Err() == nil {
			k.titleJobs.Go(func() { k.generateTitle(s, model, placeholder, prompt, fast) })
		}
	}
}

func (k *Kernel) drainTitles() {
	done := make(chan struct{})
	go func() {
		k.titleJobs.Wait()
		close(done)
	}()
	timer := time.NewTimer(1500 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	k.cancelTitles()
	<-done
	k.flushTitles(nil)
}

func (k *Kernel) flushTitles(activity *sessionActivity) {
	if k.notificationSchedule != NotificationsDuringTurns {
		return
	}
	for {
		k.mu.Lock()
		if len(k.pendingTitles) == 0 {
			if activity != nil {
				activity.updates = turnUpdatesReady
			}
			k.mu.Unlock()
			return
		}
		pending := k.pendingTitles
		k.pendingTitles = nil
		k.mu.Unlock()
		for _, title := range pending {
			k.applyGeneratedTitle(title)
		}
	}
}

func (k *Kernel) applyGeneratedTitle(title generatedTitle) {
	s := title.scope
	if changed, err := k.Store.replaceTitle(s.Session.ID, title.placeholder, title.text); err == nil && changed {
		s.Update(Update{Kind: "title", Text: title.text})
	}
}

func (k *Kernel) generateTitle(s Scope, model, placeholder, prompt string, fast bool) {
	meta := modelSettings(s.Config, model)
	maxTokens, effort := 100, "low"
	if meta.Reasoning {
		maxTokens = 4096
	}
	if len(meta.Efforts) > 0 {
		effort = meta.ReasoningEffort("none")
	}
	message := "Here is the first message of the conversation:\n\n<message>\n" + prompt + "\n</message>\n\nReply with only the title."
	res, err := k.llm.Complete(k.titleCtx, s.Config, model, "title", wire.Request{
		System: plugins.TitlePrompt, MaxTokens: maxTokens, Effort: effort, Fast: fast, Stream: true,
		Session: s.Session.ID, PromptCache: s.Config.PromptCache,
		Messages: []wire.Message{{Role: "user", Content: []wire.Block{{Type: "text", Text: message}}}},
	}, nil)
	if err != nil {
		return
	}
	var b strings.Builder
	for _, v := range res.Content {
		if v.Type == "text" {
			b.WriteString(v.Text)
		}
	}
	title := cleanTitle(Redact(b.String()))
	if title == "" || title == placeholder {
		return
	}
	result := generatedTitle{scope: s, placeholder: placeholder, text: title}
	if k.notificationSchedule == NotificationsDuringTurns {
		k.mu.Lock()
		if !k.turnUpdatesReadyLocked(turnUpdatesReady) {
			k.pendingTitles = append(k.pendingTitles, result)
			k.mu.Unlock()
			return
		}
		k.mu.Unlock()
	}
	k.applyGeneratedTitle(result)
}

func cleanTitle(answer string) string {
	if end := strings.LastIndex(answer, "</think>"); end >= 0 {
		answer = answer[end+len("</think>"):]
	} else if strings.Contains(answer, "<think>") {
		return ""
	}
	const marks = " \t\"'`*#“”‘’«»"
	for line := range strings.SplitSeq(answer, "\n") {
		line = strings.Trim(line, " \t\r")
		if line == "" {
			continue
		}
		line = strings.Trim(line, marks)
		if ASCIILower(line[:min(len(line), len("title:"))]) == "title:" {
			line = strings.Trim(line[len("title:"):], marks)
		}
		for len(line) > 0 && strings.ContainsRune(".!?:;,", rune(line[len(line)-1])) {
			line = strings.Trim(line[:len(line)-1], marks)
		}
		line = strings.Join(strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == '\r' }), " ")
		return strings.TrimRight(line[:utf8Cut(line, titleLimit)], " ")
	}
	return ""
}

func smallModel(cfg Config, ref string) string {
	if cfg.Routes.Auxiliary != "" {
		return cfg.Routes.Auxiliary
	}
	provider, _ := SplitModel(canonicalModelRef(cfg, ref))
	p := providerConfig(cfg, provider)
	for _, id := range defaults.Providers[provider].Auxiliary {
		model, ok := p.Models[id]
		if !ok {
			continue
		}
		api := model.API
		if api == "" {
			api = p.API
		}
		if supportedWireAPI(api) {
			return provider + "/" + id
		}
	}
	return ref
}
