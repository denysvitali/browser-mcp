package browser

import (
	"context"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/input"
)

// CDP modifier bits.
const (
	modAlt = 1 << iota
	modCtrl
	modMeta
	modShift
)

// key describes a key press on a US keyboard.
type key struct {
	key, code string
	vk        int64 // Windows virtual key code, which becomes the legacy keyCode
	text      string
	shifted   bool // the character needs Shift
}

var namedKeys = map[string]key{
	"enter":       {key: "Enter", code: "Enter", vk: 13, text: "\r"},
	"tab":         {key: "Tab", code: "Tab", vk: 9},
	"backspace":   {key: "Backspace", code: "Backspace", vk: 8},
	"delete":      {key: "Delete", code: "Delete", vk: 46},
	"insert":      {key: "Insert", code: "Insert", vk: 45},
	"escape":      {key: "Escape", code: "Escape", vk: 27},
	"space":       {key: " ", code: "Space", vk: 32, text: " "},
	"arrowleft":   {key: "ArrowLeft", code: "ArrowLeft", vk: 37},
	"arrowup":     {key: "ArrowUp", code: "ArrowUp", vk: 38},
	"arrowright":  {key: "ArrowRight", code: "ArrowRight", vk: 39},
	"arrowdown":   {key: "ArrowDown", code: "ArrowDown", vk: 40},
	"pageup":      {key: "PageUp", code: "PageUp", vk: 33},
	"pagedown":    {key: "PageDown", code: "PageDown", vk: 34},
	"end":         {key: "End", code: "End", vk: 35},
	"home":        {key: "Home", code: "Home", vk: 36},
	"contextmenu": {key: "ContextMenu", code: "ContextMenu", vk: 93},
	"alt":         {key: "Alt", code: "AltLeft", vk: 18},
	"control":     {key: "Control", code: "ControlLeft", vk: 17},
	"meta":        {key: "Meta", code: "MetaLeft", vk: 91},
	"shift":       {key: "Shift", code: "ShiftLeft", vk: 16},
}

var keyAliases = map[string]string{
	"ctrl": "control", "cmd": "meta", "command": "meta", "super": "meta", "option": "alt", "return": "enter",
	"esc": "escape", "del": "delete", "left": "arrowleft", "right": "arrowright", "up": "arrowup", "down": "arrowdown",
	"controlormeta": "control",
}

var modifierBits = map[string]int64{"Alt": modAlt, "Control": modCtrl, "Meta": modMeta, "Shift": modShift}

// punctuation lists a key's plain and shifted characters.
var punctuation = []struct {
	chars, code string
	vk          int64
}{
	{"1!", "Digit1", 49}, {"2@", "Digit2", 50}, {"3#", "Digit3", 51}, {"4$", "Digit4", 52}, {"5%", "Digit5", 53},
	{"6^", "Digit6", 54}, {"7&", "Digit7", 55}, {"8*", "Digit8", 56}, {"9(", "Digit9", 57}, {"0)", "Digit0", 48},
	{"`~", "Backquote", 192}, {"-_", "Minus", 189}, {"=+", "Equal", 187}, {"[{", "BracketLeft", 219},
	{"]}", "BracketRight", 221}, {`\|`, "Backslash", 220}, {";:", "Semicolon", 186}, {`'"`, "Quote", 222},
	{",<", "Comma", 188}, {".>", "Period", 190}, {"/?", "Slash", 191},
}

// charKey finds the key that types a character. Characters that are not on a
// US keyboard get a press without a key code.
func charKey(r rune) key {
	k := key{key: string(r), text: string(r)}
	switch {
	case r == ' ':
		return namedKeys["space"]
	case r < utf8.RuneSelf && unicode.IsLetter(r):
		up := unicode.ToUpper(r)
		k.code, k.vk, k.shifted = "Key"+string(up), int64(up), r == up
		return k
	}
	for _, p := range punctuation {
		if i := strings.IndexRune(p.chars, r); i >= 0 {
			k.code, k.vk, k.shifted = p.code, p.vk, i == 1
		}
	}
	return k
}

func parseKey(name string) (key, error) {
	if r, n := utf8.DecodeRuneInString(name); n > 0 && n == len(name) {
		return charKey(r), nil
	}
	low := strings.ToLower(name)
	if a := keyAliases[low]; a != "" {
		low = a
	}
	if k, ok := namedKeys[low]; ok {
		return k, nil
	}
	var n int64
	if _, err := fmt.Sscanf(low, "f%d", &n); err == nil && n >= 1 && n <= 24 && low == fmt.Sprintf("f%d", n) {
		f := fmt.Sprintf("F%d", n)
		return key{key: f, code: f, vk: 111 + n}, nil
	}
	return key{}, fmt.Errorf(`unknown key %q: use a character, or a name such as Enter, Tab, Escape, Backspace, Delete, ArrowDown, PageDown, Home, End, Space or F5, optionally after Control+, Shift+, Alt+ or Meta+`, name)
}

// parseCombo splits "Control+Shift+K" into its modifiers and final key.
func parseCombo(combo string) (mods []key, last key, err error) {
	rest := strings.TrimSpace(combo)
	if rest == "" && combo != "" {
		rest = " "
	}
	for {
		// The final key may itself be "+".
		i := strings.Index(rest, "+")
		if i <= 0 || i == len(rest)-1 {
			break
		}
		m, err := parseKey(strings.TrimSpace(rest[:i]))
		if err != nil {
			return nil, key{}, err
		}
		if modifierBits[m.key] == 0 {
			return nil, key{}, fmt.Errorf("%q is not a modifier key", m.key)
		}
		mods = append(mods, m)
		rest = strings.TrimSpace(rest[i+1:])
	}
	if last, err = parseKey(rest); err != nil {
		return nil, key{}, err
	}
	var bits int64
	for _, m := range mods {
		bits |= modifierBits[m.key]
	}
	if r, n := utf8.DecodeRuneInString(last.key); n == len(last.key) && bits != 0 {
		// "Control+A" means the A key, not a capital letter.
		if bits&modShift == 0 {
			if unicode.IsLetter(r) {
				last = charKey(unicode.ToLower(r))
			}
		} else if unicode.IsLetter(r) {
			last = charKey(unicode.ToUpper(r))
		} else {
			for _, p := range punctuation {
				if rune(p.chars[0]) == r {
					last = charKey(rune(p.chars[1]))
				}
			}
		}
	}
	return mods, last, nil
}

// keyDown sends no native key code on purpose: with one, Chromium runs its own
// shortcuts for keys the page leaves alone, and Control+J would open
// chrome://downloads.
func (t *Tab) keyDown(ctx context.Context, k key, mods int64) error {
	p := input.DispatchKeyEventParams{
		Type: input.DispatchKeyEventTypeRawKeyDown, Key: k.key, Code: k.code, Modifiers: mods,
		WindowsVirtualKeyCode: k.vk,
	}
	if k.text != "" && mods&^modShift == 0 {
		p.Type, p.Text, p.UnmodifiedText = input.DispatchKeyEventTypeKeyDown, k.text, k.text
	}
	return second(cdp.Call(ctx, t.cdp, input.DispatchKeyEvent, p))
}

func (t *Tab) keyUp(ctx context.Context, k key, mods int64) error {
	return second(cdp.Call(ctx, t.cdp, input.DispatchKeyEvent, input.DispatchKeyEventParams{
		Type: input.DispatchKeyEventTypeKeyUp, Key: k.key, Code: k.code, Modifiers: mods,
		WindowsVirtualKeyCode: k.vk,
	}))
}

// press performs a key press while the modifiers are held.
func (t *Tab) press(ctx context.Context, mods []key, k key) (err error) {
	var bits int64
	for _, m := range mods {
		bits |= modifierBits[m.key]
		if err := t.keyDown(ctx, m, bits); err != nil {
			return err
		}
		defer func() {
			bits &^= modifierBits[m.key]
			after := bits
			if e := t.release(ctx, func(ctx context.Context) error { return t.keyUp(ctx, m, after) }); err == nil {
				err = e
			}
		}()
	}
	eff := bits
	if k.shifted && len(mods) == 0 {
		eff |= modShift
	}
	err = t.keyDown(ctx, k, eff)
	if e := t.release(ctx, func(ctx context.Context) error { return t.keyUp(ctx, k, eff) }); err == nil {
		err = e
	}
	return err
}
