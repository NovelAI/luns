package tui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
)

type fieldKind int

const (
	fieldChoice fieldKind = iota
	fieldBool
	fieldText
)

// formField is one line of a form: a choice among options, a checkbox, or a text input.
type formField struct {
	label   string
	kind    fieldKind
	choices []string
	choice  int
	on      bool
	text    string
}

// form is a dialog in the body of the screen, as k9s uses for delete and
// drain. A form without text fields takes y and n as answers, like the y/N
// question on the status line.
type form struct {
	title    []string
	fields   []*formField
	focus    int
	onSubmit func(m *model, f *form) tea.Cmd
}

func (f *form) hasText() bool {
	for _, fl := range f.fields {
		if fl.kind == fieldText {
			return true
		}
	}
	return false
}

// field returns the field with a label.
func (f *form) field(label string) *formField {
	for _, fl := range f.fields {
		if fl.label == label {
			return fl
		}
	}
	return &formField{}
}

func (m *model) openForm(f *form) {
	m.ov = &overlay{kind: ovForm, form: f}
}

func (m *model) formKey(k tea.KeyPressMsg) tea.Cmd {
	f := m.ov.form
	key := k.String()
	var cur *formField
	if f.focus < len(f.fields) {
		cur = f.fields[f.focus]
	}
	switch key {
	case "esc", "ctrl+c":
		m.ov = nil
		m.setMsg("cancelled", false)
		m.refresh()
		return nil
	case "enter":
		m.ov = nil
		m.refresh()
		return f.onSubmit(m, f)
	case "tab", "down":
		f.focus = (f.focus + 1) % max(len(f.fields), 1)
		return nil
	case "shift+tab", "up":
		f.focus = (f.focus + len(f.fields) - 1) % max(len(f.fields), 1)
		return nil
	}
	if !f.hasText() {
		switch key {
		case "y", "Y":
			m.ov = nil
			m.refresh()
			return f.onSubmit(m, f)
		case "n", "N":
			m.ov = nil
			m.setMsg("cancelled", false)
			m.refresh()
			return nil
		}
	}
	if cur == nil {
		return nil
	}
	switch cur.kind {
	case fieldChoice:
		switch key {
		case "left", "h":
			cur.choice = (cur.choice + len(cur.choices) - 1) % len(cur.choices)
		case "right", "l", "space":
			cur.choice = (cur.choice + 1) % len(cur.choices)
		}
	case fieldBool:
		if key == "space" || key == "x" {
			cur.on = !cur.on
		}
	case fieldText:
		switch key {
		case "backspace", "ctrl+h":
			if r := []rune(cur.text); len(r) > 0 {
				cur.text = string(r[:len(r)-1])
			}
		case "ctrl+u":
			cur.text = ""
		default:
			if k.Text != "" {
				cur.text += k.Text
			}
		}
	}
	return nil
}

func (m *model) renderForm(f *form) []string {
	out := []string{""}
	for _, t := range f.title {
		out = append(out, "  "+t)
	}
	out = append(out, "")
	labelW := 0
	for _, fl := range f.fields {
		labelW = max(labelW, width(fl.label))
	}
	for i, fl := range f.fields {
		mark := "  "
		if i == f.focus {
			mark = sgr("›", cyan) + " "
		}
		var val string
		switch fl.kind {
		case fieldChoice:
			parts := make([]string, len(fl.choices))
			for j, c := range fl.choices {
				if j == fl.choice {
					parts[j] = sgr(" "+c+" ", reverse)
				} else {
					parts[j] = " " + c + " "
				}
			}
			val = strings.Join(parts, " ")
		case fieldBool:
			val = "[ ]"
			if fl.on {
				val = "[x]"
			}
		case fieldText:
			val = fl.text
			if i == f.focus {
				val += sgr(" ", reverse)
			}
		}
		out = append(out, fmt.Sprintf("  %s%s  %s", mark, fit(fl.label, labelW), val))
	}
	out = append(out, "")
	hint := "tab moves between fields, left and right change a choice, space toggles, enter confirms, esc cancels"
	if !f.hasText() {
		hint = "y or enter confirms, n or esc cancels; tab moves between fields, space changes them"
	}
	out = append(out, "  "+sgr(hint, gray))
	return out
}
