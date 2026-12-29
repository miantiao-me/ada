package cli

import (
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// INPUT_RECORD with the KEY_EVENT_RECORD view of its union. ReadConsoleInputW
// consumes non-key events too, so a resize or key-up cannot leave a blocking
// ReadFile waiting for the next keystroke when a dialog needs to open.
type consoleEvent struct {
	kind               uint16
	down               int32
	repeat, _, _, char uint16
	_                  uint32
}

var readConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

func (e *lineEditor) startKeyboard() error {
	in := windows.Handle(e.in.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(in, &mode); err != nil {
		return err
	}
	if err := windows.SetConsoleMode(in, mode|windows.ENABLE_WINDOW_INPUT|windows.ENABLE_VIRTUAL_TERMINAL_INPUT); err != nil {
		return err
	}
	wake, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		return err
	}
	var events [128]consoleEvent
	var chars []uint16
	read := func() (string, error) {
		for {
			// The first ready handle wins. Drain the console before the wake.
			ready, err := windows.WaitForMultipleObjects([]windows.Handle{in, wake}, false, windows.INFINITE)
			if err != nil || ready == windows.WAIT_OBJECT_0+1 {
				return "", err
			}
			var count uint32
			ok, _, err := readConsoleInput.Call(uintptr(in), uintptr(unsafe.Pointer(&events[0])), uintptr(len(events)), uintptr(unsafe.Pointer(&count)))
			if ok == 0 {
				return "", err
			}
			for _, event := range events[:count] {
				switch event.kind {
				case 1: // KEY_EVENT
					if event.down != 0 && event.char != 0 {
						for range event.repeat {
							chars = append(chars, event.char)
						}
					}
				case 4: // WINDOW_BUFFER_SIZE_EVENT
					select {
					case e.resize <- nil:
					default:
					}
				}
			}
			n := len(chars)
			if n > 0 && chars[n-1] >= 0xd800 && chars[n-1] < 0xdc00 {
				n-- // Keep a split surrogate pair together.
			}
			if n != 0 {
				text := string(utf16.Decode(chars[:n]))
				chars = append(chars[:0], chars[n:]...)
				return text, nil
			}
		}
	}
	e.runKeyboard(read, func() { _ = windows.SetEvent(wake) }, func() { windows.CloseHandle(wake) })
	return nil
}

func (*lineEditor) suspend() error { return nil }
