// Package command runs shell commands for the model, within rules set by
// the agent's owner.
//
//	rules.go  the block and allow lists
//	run.go    running a command
package command

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// Rules decide which commands may run. The agent applies them before it
// starts a command, so the model cannot talk its way past them.
//
// A command line is parsed as shell, and every command in it is checked:
// each side of a pipe or &&, those inside $(...), and those in a string
// given to "sh -c". Each is written plainly first, with quotes removed, so
// that k"ub"ectl is seen as kubectl.
//
//   - Block: refused if a pattern matches any part of a command, or of the
//     line as written.
//   - Allow: if there are any, each command must match one of them from
//     start to end.
//
// Block wins over allow. With no rules, everything may run.
//
// A block list cannot be complete: a script or another program can do the
// same thing under another name. An allow list is much stricter, but is
// only as tight as the programs on it.
type Rules struct {
	block []*regexp.Regexp
	allow []*regexp.Regexp
}

// NewRules compiles the patterns, which are Go regular expressions.
func NewRules(block, allow []string) (*Rules, error) {
	r := &Rules{}
	for _, pattern := range block {
		re, err := regexp.Compile("(?s)" + pattern)
		if err != nil {
			return nil, fmt.Errorf("block pattern %q: %w", pattern, err)
		}
		r.block = append(r.block, re)
	}
	for _, pattern := range allow {
		// Compiled alone first, so that a stray ")" cannot undo the anchors.
		if _, err := regexp.Compile(pattern); err != nil {
			return nil, fmt.Errorf("allow pattern %q: %w", pattern, err)
		}
		r.allow = append(r.allow, regexp.MustCompile(`(?s)\A(?:`+pattern+`)\z`))
	}
	return r, nil
}

// Empty reports whether there are no rules.
func (r *Rules) Empty() bool {
	return len(r.block) == 0 && len(r.allow) == 0
}

// Check returns an error, readable by the model, if line may not run.
func (r *Rules) Check(line string) error {
	if r.Empty() {
		return nil
	}
	if err := r.checkBlocked(line); err != nil {
		return err
	}
	commands, err := split(line, 0)
	if err != nil {
		return fmt.Errorf("refused: the command could not be checked against the rules: %w", err)
	}
	for _, command := range commands {
		if err := r.checkBlocked(command); err != nil {
			return err
		}
		if len(r.allow) > 0 && !matchesAny(r.allow, command) {
			return fmt.Errorf("refused: %q is not on the owner's list of allowed commands", command)
		}
	}
	return nil
}

func (r *Rules) checkBlocked(text string) error {
	for _, re := range r.block {
		if re.MatchString(text) {
			return fmt.Errorf("refused: the owner blocks commands matching %q", strings.TrimPrefix(re.String(), "(?s)"))
		}
	}
	return nil
}

func matchesAny(patterns []*regexp.Regexp, text string) bool {
	for _, re := range patterns {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// maxDepth limits "sh -c" inside "sh -c".
const maxDepth = 5

// split returns every command in a shell line, each written plainly:
// variable settings, words and redirections, separated by single spaces.
func split(line string, depth int) ([]string, error) {
	if depth > maxDepth {
		return nil, fmt.Errorf("too many shells inside each other")
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(line), "")
	if err != nil {
		return nil, err
	}

	var commands []string
	syntax.Walk(file, func(node syntax.Node) bool {
		stmt, ok := node.(*syntax.Stmt)
		if !ok || err != nil {
			return err == nil
		}
		var parts []string
		switch cmd := stmt.Cmd.(type) {
		case *syntax.CallExpr:
			for _, assign := range cmd.Assigns {
				parts = append(parts, source(assign))
			}
			words := plainWords(cmd.Args)
			parts = append(parts, words...)

			if script, ok := shellScript(words); ok {
				var inner []string
				if inner, err = split(script, depth+1); err != nil {
					return false
				}
				commands = append(commands, inner...)
			}
		case *syntax.DeclClause, *syntax.LetClause, *syntax.TestClause, *syntax.ArithmCmd:
			parts = append(parts, source(cmd))
		}
		// Loops, blocks and so on have no text of their own, but may have
		// redirections; the commands inside them are visited separately.
		for _, redirect := range stmt.Redirs {
			parts = append(parts, plainRedirect(redirect))
		}
		if len(parts) > 0 {
			commands = append(commands, strings.Join(parts, " "))
		}
		return true
	})
	return commands, err
}

// plainWords writes words the way the program will get them, with quotes
// removed and {a,b} expanded. A word with a variable or $(...) in it is
// left as written, since its value is not known.
func plainWords(words []*syntax.Word) []string {
	var out []string
	for _, word := range words {
		if fields, err := expand.Fields(&expand.Config{}, word); err == nil && !isDynamic(word) {
			out = append(out, fields...)
		} else {
			out = append(out, source(word))
		}
	}
	return out
}

func plainRedirect(r *syntax.Redirect) string {
	text := r.Op.String()
	if r.N != nil {
		text = r.N.Value + text
	}
	if r.Word != nil {
		text += strings.Join(plainWords([]*syntax.Word{r.Word}), " ")
	}
	return text
}

// isDynamic reports whether a word depends on something known only when
// it runs.
func isDynamic(word *syntax.Word) bool {
	dynamic := false
	syntax.Walk(word, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst, *syntax.ArithmExp, *syntax.ProcSubst, *syntax.ExtGlob:
			dynamic = true
		}
		return !dynamic
	})
	return dynamic || strings.HasPrefix(word.Lit(), "~")
}

func source(node syntax.Node) string {
	var b bytes.Buffer
	syntax.NewPrinter().Print(&b, node)
	return b.String()
}

var shellName = regexp.MustCompile(`^(.*/)?(sh|bash|dash|zsh|ksh)$`)

// shellScript returns the script in words such as "sudo sh -ec SCRIPT" or
// "eval SCRIPT".
func shellScript(words []string) (string, bool) {
	if len(words) > 1 && words[0] == "eval" {
		return strings.Join(words[1:], " "), true
	}
	for i, word := range words {
		if !shellName.MatchString(word) {
			continue
		}
		for j := i + 1; j < len(words)-1; j++ {
			option := words[j]
			if strings.HasPrefix(option, "-") && !strings.HasPrefix(option, "--") && strings.Contains(option, "c") {
				return words[j+1], true
			}
		}
	}
	return "", false
}
