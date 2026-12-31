package cli

import (
	"time"

	"charm.land/bubbles/v2/spinner"
)

// Use the normal prompt row only until the first output, keystroke or dialog.
// Short turns finish without ever painting an indicator.
func (e *lineEditor) startWait() func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.browse == nil || len(e.draft.text) != 0 || len(e.pending) != 0 || e.pasteTarget != noPaste {
		return func() {}
	}
	m := spinner.New()
	var timer *time.Timer
	timer = time.AfterFunc(400*time.Millisecond, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.indicator != timer {
			return
		}
		m, _ = m.Update(m.Tick())
		buf := editBuffer()
		buf.WriteString("Waiting…")
		e.setPromptLocked(promptLine(m.View()+" ", buf, e.width()))
		timer.Reset(m.Spinner.FPS)
	})
	e.indicator = timer
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.indicator == timer {
			e.stopWait()
		}
	}
}

func (e *lineEditor) stopWait() {
	if e.indicator != nil {
		e.indicator.Stop()
		e.indicator = nil
		e.setPromptLocked(promptRow{})
	}
}
