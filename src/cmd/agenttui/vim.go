package main

import (
	"strings"
	"unicode"
)

// editor is Vim's normal mode for a piece of text. It knows the common part
// of Vim: counts, motions, the operators d, c and y, and undo.
type editor struct {
	text   []rune
	pos    int // the cursor
	insert bool

	register string
	linewise bool // register holds whole lines
	undo     []snapshot

	count, opCount int
	op             rune // waiting for a motion: d, c or y
	prefix         rune // waiting for the next key: g
}

type snapshot struct {
	text []rune
	pos  int
}

// set replaces the text, when something else changed it.
func (e *editor) set(text string, pos int) {
	e.text = []rune(text)
	e.pos = min(max(pos, 0), len(e.text))
}

func (e *editor) pending() bool { return e.op != 0 || e.prefix != 0 || e.count != 0 }

func (e *editor) reset() { e.op, e.prefix, e.count, e.opCount = 0, 0, 0, 0 }

// save makes the present text something u can return to.
func (e *editor) save() {
	if n := len(e.undo); n > 0 && string(e.undo[n-1].text) == string(e.text) {
		return
	}
	e.undo = append(e.undo, snapshot{append([]rune(nil), e.text...), e.pos})
}

// lineStart and lineEnd are the edges of the line that i is on. The end is
// its newline, or the end of the text.
func (e *editor) lineStart(i int) int {
	for i > 0 && e.text[i-1] != '\n' {
		i--
	}
	return i
}

func (e *editor) lineEnd(i int) int {
	for i < len(e.text) && e.text[i] != '\n' {
		i++
	}
	return i
}

// class groups characters into words: blanks, letters and digits, the rest.
func class(r rune) int {
	switch {
	case unicode.IsSpace(r):
		return 0
	case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r):
		return 1
	}
	return 2
}

func (e *editor) nextWord(i int) int {
	if i >= len(e.text) {
		return i
	}
	for c := class(e.text[i]); i < len(e.text) && c != 0 && class(e.text[i]) == c; {
		i++
	}
	for i < len(e.text) && class(e.text[i]) == 0 {
		i++
	}
	return i
}

func (e *editor) wordEnd(i int) int {
	i++
	for i < len(e.text) && class(e.text[i]) == 0 {
		i++
	}
	for i+1 < len(e.text) && class(e.text[i+1]) == class(e.text[i]) {
		i++
	}
	return min(i, max(len(e.text)-1, 0))
}

func (e *editor) prevWord(i int) int {
	for i > 0 && class(e.text[i-1]) == 0 {
		i--
	}
	for i > 0 && class(e.text[i-1]) != 0 && (i == len(e.text) || class(e.text[i]) == 0 || class(e.text[i-1]) == class(e.text[i])) {
		i--
	}
	return i
}

func (e *editor) firstNonBlank(i int) int {
	i = e.lineStart(i)
	for i < len(e.text) && e.text[i] != '\n' && unicode.IsSpace(e.text[i]) {
		i++
	}
	return i
}

// vertical moves n lines down, or up if negative, keeping the column.
func (e *editor) vertical(n int) int {
	i := e.lineStart(e.pos)
	column := e.pos - i
	for ; n > 0 && e.lineEnd(i) < len(e.text); n-- {
		i = e.lineEnd(i) + 1
	}
	for ; n < 0 && i > 0; n++ {
		i = e.lineStart(i - 1)
	}
	return min(i+column, e.lineEnd(i))
}

// motion finds where a motion key leads. lines means that an operator takes
// whole lines, and inclusive that it takes the character there too.
func (e *editor) motion(key string, n int) (to int, lines, inclusive, ok bool) {
	to = e.pos
	repeat := func(step func(int) int) int {
		i := e.pos
		for range min(n, len(e.text)+1) {
			i = step(i)
		}
		return i
	}
	switch key {
	case "h", "left", "backspace":
		to = max(e.lineStart(e.pos), e.pos-n)
	case "l", "right":
		to = min(e.lineEnd(e.pos), e.pos+n)
	case "j", "down":
		return e.vertical(n), true, false, true
	case "k", "up":
		return e.vertical(-n), true, false, true
	case "0", "home":
		to = e.lineStart(e.pos)
	case "^":
		to = e.firstNonBlank(e.pos)
	case "$", "end":
		to = e.lineEnd(e.pos)
	case "w":
		to = repeat(e.nextWord)
	case "b":
		to = repeat(e.prevWord)
	case "e":
		return repeat(e.wordEnd), false, true, true
	case "G":
		return e.lineStart(len(e.text)), true, false, true
	case "gg":
		return 0, true, false, true
	default:
		return 0, false, false, false
	}
	return to, false, false, true
}

// key handles one key in normal mode. It reports whether it knew the key.
func (e *editor) key(key string) bool {
	if e.prefix == 'g' {
		e.prefix = 0
		key = "g" + key
	} else if key == "g" {
		e.prefix = 'g'
		return true
	}
	if len(key) == 1 && key[0] >= '0' && key[0] <= '9' && (key != "0" || e.count > 0) {
		e.count = min(e.count*10+int(key[0]-'0'), 9999)
		return true
	}

	n := max(e.count, 1) * max(e.opCount, 1)
	if e.op != 0 {
		op := e.op
		e.reset()
		if key == string(op) {
			e.operate(op, e.lineStart(e.pos), e.lineEnd(e.vertical(n-1)), true)
			return true
		}
		if op == 'c' && key == "w" {
			key = "e" // as in Vim: cw leaves the blanks after the word
			if e.pos < len(e.text) && class(e.text[e.pos]) == 0 {
				key = "w"
			} else if n == 1 && (e.pos+1 >= len(e.text) || class(e.text[e.pos+1]) != class(e.text[e.pos])) {
				key = "l" // already at the word's end
			}
		}
		to, lines, inclusive, ok := e.motion(key, n)
		if !ok {
			return false
		}
		if key == "w" && to > e.lineEnd(e.pos) && n == 1 {
			to = e.lineEnd(e.pos) // dw does not join lines
		}
		from := min(e.pos, to)
		to = max(e.pos, to)
		if inclusive && to < len(e.text) {
			to++
		}
		if lines {
			from, to = e.lineStart(from), e.lineEnd(to)
		}
		e.operate(op, from, to, lines)
		return true
	}

	switch key {
	case "d", "c", "y":
		e.op, e.opCount, e.count = rune(key[0]), n, 0
		return true
	}
	e.reset()
	switch key {
	case "i":
		e.startInsert(e.pos)
	case "I":
		e.startInsert(e.firstNonBlank(e.pos))
	case "a":
		e.startInsert(min(e.pos+1, e.lineEnd(e.pos)))
	case "A":
		e.startInsert(e.lineEnd(e.pos))
	case "o":
		e.save()
		e.splice(e.lineEnd(e.pos), e.lineEnd(e.pos), "\n")
		e.pos, e.insert = e.lineEnd(e.pos)+1, true
	case "O":
		e.save()
		at := e.lineStart(e.pos)
		e.splice(at, at, "\n")
		e.pos, e.insert = at, true
	case "x", "delete":
		if to := min(e.lineEnd(e.pos), e.pos+n); to > e.pos {
			e.operate('d', e.pos, to, false)
		}
	case "s":
		e.operate('c', e.pos, min(e.lineEnd(e.pos), e.pos+n), false)
	case "D":
		e.operate('d', e.pos, e.lineEnd(e.pos), false)
	case "C":
		e.operate('c', e.pos, e.lineEnd(e.pos), false)
	case "S":
		e.operate('c', e.lineStart(e.pos), e.lineEnd(e.pos), true)
	case "p", "P":
		e.paste(key == "P", min(n, 100))
	case "u":
		for len(e.undo) > 0 {
			last := e.undo[len(e.undo)-1]
			e.undo = e.undo[:len(e.undo)-1]
			if string(last.text) != string(e.text) {
				e.text, e.pos = last.text, last.pos
				break
			}
		}
	default:
		to, _, _, ok := e.motion(key, n)
		if !ok {
			return false
		}
		e.pos = to
	}
	e.settle()
	return true
}

func (e *editor) startInsert(pos int) {
	e.save()
	e.pos, e.insert = pos, true
}

// settle keeps the cursor on a character, as normal mode does.
func (e *editor) settle() {
	if !e.insert && e.pos > e.lineStart(e.pos) && e.pos == e.lineEnd(e.pos) {
		e.pos--
	}
}

func (e *editor) splice(from, to int, text string) {
	e.text = []rune(string(e.text[:from]) + text + string(e.text[to:]))
}

// operate applies d, c or y to a range. With lines, the range is whole lines
// without the last newline.
func (e *editor) operate(op rune, from, to int, lines bool) {
	e.register, e.linewise = string(e.text[from:to]), lines
	if op == 'y' {
		e.pos = from
		e.settle()
		return
	}
	e.save()
	if op == 'd' && lines { // take a newline too
		if to < len(e.text) {
			to++
		} else if from > 0 {
			from--
		}
	}
	e.splice(from, to, "")
	e.pos = min(from, len(e.text))
	if op == 'd' && lines {
		e.pos = e.lineStart(e.pos)
	}
	e.insert = op == 'c'
	e.settle()
}

func (e *editor) paste(before bool, n int) {
	if e.register == "" {
		return
	}
	e.save()
	text, at := strings.Repeat(e.register, n), e.pos
	switch {
	case e.linewise && before:
		at = e.lineStart(e.pos)
		e.splice(at, at, strings.Repeat(e.register+"\n", n))
		e.pos = at
	case e.linewise:
		at = e.lineEnd(e.pos)
		e.splice(at, at, strings.Repeat("\n"+e.register, n))
		e.pos = at + 1
	default:
		if !before {
			at = min(e.pos+1, e.lineEnd(e.pos))
		}
		e.splice(at, at, text)
		e.pos = at + len([]rune(text)) - 1
	}
}
