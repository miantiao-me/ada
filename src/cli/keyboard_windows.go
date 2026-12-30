package cli

import (
	"unicode/utf16"

	console "github.com/charmbracelet/x/windows"
	"golang.org/x/sys/windows"
)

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
	var events [128]console.InputRecord
	var chars []uint16
	read := func() (string, error) {
		for {
			// The first ready handle wins. Drain the console before the wake.
			ready, err := windows.WaitForMultipleObjects([]windows.Handle{in, wake}, false, windows.INFINITE)
			if err != nil || ready == windows.WAIT_OBJECT_0+1 {
				return "", err
			}
			var count uint32
			if err := console.ReadConsoleInput(in, &events[0], uint32(len(events)), &count); err != nil {
				return "", err
			}
			for _, event := range events[:count] {
				switch event.EventType {
				case console.KEY_EVENT:
					key := event.KeyEvent()
					if !key.KeyDown {
						continue
					}
					for range key.RepeatCount {
						if key.VirtualKeyCode == console.VK_RETURN && key.ControlKeyState&(console.LEFT_CTRL_PRESSED|console.RIGHT_CTRL_PRESSED) != 0 {
							// Some consoles report the same Char for both Enter keys.
							chars = append(chars, '\x1b', '[', '1', '3', ';', '5', 'u')
						} else if key.VirtualKeyCode == console.VK_RETURN && key.ControlKeyState&console.SHIFT_PRESSED != 0 {
							chars = append(chars, '\x1b', '[', '1', '3', ';', '2', 'u')
						} else if key.Char != 0 {
							chars = append(chars, uint16(key.Char))
						}
					}
				case console.WINDOW_BUFFER_SIZE_EVENT:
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
