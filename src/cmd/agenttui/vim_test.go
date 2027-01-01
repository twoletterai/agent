package main

import (
	"strings"
	"testing"
)

func TestVimEditing(t *testing.T) {
	tests := []struct {
		name, text string
		pos        int
		keys       string
		want       string // with | at the cursor
		insert     bool
	}{
		{"word motion", "one two three", 0, "w", "one |two three", false},
		{"counted motion", "one two three", 0, "2w", "one two |three", false},
		{"word back", "one two", 6, "b", "one |two", false},
		{"word back from punctuation", "ls -la", 5, "b", "ls -|la", false},
		{"word end", "one two", 0, "e", "on|e two", false},
		{"line end stays on the last character", "one", 0, "$", "on|e", false},
		{"delete word", "one two", 0, "dw", "|two", false},
		{"delete two words", "one two three", 0, "d2w", "|three", false},
		{"delete word stops at the line's end", "one\ntwo", 0, "dw", "|\ntwo", false},
		{"change word keeps the blank", "one two", 0, "cw", "| two", true},
		{"change one letter word", "a b", 0, "cw", "| b", true},
		{"delete line", "one\ntwo\nthree", 5, "dd", "one\n|three", false},
		{"delete last line", "one\ntwo", 5, "dd", "|one", false},
		{"delete lines down", "one\ntwo\nthree", 0, "dj", "|three", false},
		{"delete more lines than there are", "one\ntwo", 0, "9dd", "|", false},
		{"change line", "one\ntwo", 5, "cc", "one\n|", true},
		{"delete to end", "one two", 4, "D", "one| ", false},
		{"undo", "one two", 0, "dwu", "|one two", false},
		{"swap letters", "ab", 0, "xp", "b|a", false},
		{"copy line", "one\ntwo", 0, "yyp", "one\n|one\ntwo", false},
		{"open line", "one\ntwo", 0, "o", "one\n|\ntwo", true},
		{"open line above", "one", 1, "O", "|\none", true},
		{"append", "one", 2, "a", "one|", true},
		{"down keeps the column", "one\ntwo", 2, "j", "one\ntw|o", false},
		{"start", "one\ntwo", 6, "gg", "|one\ntwo", false},
		{"unknown motion cancels", "one", 0, "dqx", "|ne", false},
		{"everything on no text", "", 0, "xddwbe$DpuG", "|", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var e editor
			e.set(test.text, test.pos)
			for _, key := range strings.Split(test.keys, "") {
				e.key(key)
			}
			got := string(e.text[:e.pos]) + "|" + string(e.text[e.pos:])
			if got != test.want || e.insert != test.insert {
				t.Errorf("got %q insert=%v, want %q insert=%v", got, e.insert, test.want, test.insert)
			}
		})
	}
}
