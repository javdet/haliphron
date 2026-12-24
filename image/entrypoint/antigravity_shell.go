package entrypoint

import (
	"errors"
	"path"
	"regexp"
	"strings"
)

// Reading a shell command line, for the antigravity hook.
//
// claude-code and opencode split a compound command themselves before they
// match it against a rule. agy hands its hook the whole line, so the hook has
// to: "git push; rm -rf ~" must not pass as a git push.
//
// This is not a shell. It finds the simple commands of a line — across ; & |
// and newlines, inside ( ), $( ), backticks and process substitution — and the
// files the line redirects to. What it cannot read it reports as an error, and
// a role that allows only some commands then gets a refusal.

// shellPart is one simple command.
type shellPart struct {
	// words are the command and its arguments with the quotes removed.
	words []string
	// redirects are the files it reads and writes.
	redirects []shellRedirect
}

type shellRedirect struct {
	path  string
	write bool
	// dynamic is a target whose name is only known when the shell runs.
	dynamic bool
}

func (p shellPart) text() string { return strings.Join(p.words, " ") }

var errShellUnreadable = errors.New("the command line cannot be read")

const maxShellDepth = 32

type shellLexer struct {
	src   []rune
	i     int
	depth int
	parts []shellPart
	// heredocs are the ones opened on the current line, whose bodies start on
	// the next.
	heredocs []shellHeredoc
}

type shellHeredoc struct {
	delimiter string
	quoted    bool
	tabs      bool
}

// parseShell returns every simple command of a line, nested ones included.
func parseShell(src string) ([]shellPart, error) {
	l := &shellLexer{src: []rune(src)}
	if err := l.list(0); err != nil {
		return nil, err
	}
	return l.parts, nil
}

func (l *shellLexer) peek(offset int) rune {
	if l.i+offset < len(l.src) {
		return l.src[l.i+offset]
	}
	return 0
}

// nested parses a list in a deeper scope, up to the closing rune.
func (l *shellLexer) nested(end rune) error {
	if l.depth++; l.depth > maxShellDepth {
		return errShellUnreadable
	}
	defer func() { l.depth-- }()
	return l.list(end)
}

// list parses commands until end, or to the end of the source when end is 0.
func (l *shellLexer) list(end rune) error {
	var part shellPart
	var word strings.Builder
	inWord, dynamic := false, false
	var redirect *shellRedirect

	endWord := func() {
		if !inWord {
			return
		}
		text := word.String()
		if redirect != nil {
			redirect.path, redirect.dynamic = text, dynamic
			part.redirects = append(part.redirects, *redirect)
			redirect = nil
		} else {
			part.words = append(part.words, text)
		}
		word.Reset()
		inWord, dynamic = false, false
	}
	endPart := func() error {
		endWord()
		if redirect != nil {
			return errShellUnreadable
		}
		if len(part.words) > 0 || len(part.redirects) > 0 {
			l.parts = append(l.parts, part)
		}
		part = shellPart{}
		return nil
	}

	for l.i < len(l.src) {
		c := l.src[l.i]
		if c == end && end != 0 {
			l.i++
			return endPart()
		}
		switch c {
		case ' ', '\t', '\r':
			endWord()
			l.i++
		case '\n':
			if err := endPart(); err != nil {
				return err
			}
			l.i++
			if err := l.heredocBodies(); err != nil {
				return err
			}
		case ';', '|':
			if err := endPart(); err != nil {
				return err
			}
			l.i++
		case '&':
			if l.peek(1) == '>' {
				// &> and &>> redirect both streams.
				endWord()
				l.i++
				continue
			}
			if err := endPart(); err != nil {
				return err
			}
			l.i++
		case '#':
			if inWord {
				word.WriteRune(c)
				l.i++
				continue
			}
			for l.i < len(l.src) && l.src[l.i] != '\n' {
				l.i++
			}
		case '\\':
			if l.i+1 >= len(l.src) {
				return errShellUnreadable
			}
			if l.src[l.i+1] != '\n' {
				word.WriteRune(l.src[l.i+1])
				inWord = true
			}
			l.i += 2
		case '\'':
			l.i++
			start := l.i
			for l.i < len(l.src) && l.src[l.i] != '\'' {
				l.i++
			}
			if l.i >= len(l.src) {
				return errShellUnreadable
			}
			word.WriteString(string(l.src[start:l.i]))
			inWord = true
			l.i++
		case '"':
			l.i++
			text, dyn, err := l.doubleQuoted()
			if err != nil {
				return err
			}
			word.WriteString(text)
			inWord, dynamic = true, dynamic || dyn
		case '$', '`':
			text, err := l.expansion()
			if err != nil {
				return err
			}
			word.WriteString(text)
			inWord, dynamic = true, true
		case '(':
			// A subshell, a function's parentheses or an array: whatever is
			// inside is read as commands.
			if err := endPart(); err != nil {
				return err
			}
			l.i++
			if err := l.nested(')'); err != nil {
				return err
			}
		case ')':
			return errShellUnreadable
		case '<', '>':
			if l.peek(1) == '(' {
				l.i += 2
				if err := l.nested(')'); err != nil {
					return err
				}
				word.WriteString("<()")
				inWord, dynamic = true, true
				continue
			}
			// A number touching the operator is a descriptor, not a word.
			if inWord && redirect == nil && isDigits(word.String()) {
				word.Reset()
				inWord = false
			}
			endWord()
			if redirect != nil {
				return errShellUnreadable
			}
			opened, err := l.redirection()
			if err != nil {
				return err
			}
			redirect = opened
		case '*', '?', '[', '~':
			word.WriteRune(c)
			inWord, dynamic = true, true
			l.i++
		default:
			word.WriteRune(c)
			inWord = true
			l.i++
		}
	}
	if end != 0 {
		return errShellUnreadable
	}
	return endPart()
}

// redirection reads an operator and returns the redirect its target completes,
// or nil when there is no file to name.
func (l *shellLexer) redirection() (*shellRedirect, error) {
	rest := string(l.src[l.i:min(l.i+3, len(l.src))])
	switch {
	case strings.HasPrefix(rest, "<<<"):
		// A here-string: the next word is text, and reads as an argument.
		l.i += 3
		return nil, nil
	case strings.HasPrefix(rest, "<<"):
		l.i += 2
		doc := shellHeredoc{}
		if l.peek(0) == '-' {
			doc.tabs = true
			l.i++
		}
		for l.peek(0) == ' ' || l.peek(0) == '\t' {
			l.i++
		}
		var name strings.Builder
		for l.i < len(l.src) && !strings.ContainsRune(" \t\r\n;|&<>()", l.src[l.i]) {
			switch c := l.src[l.i]; c {
			case '\'', '"', '\\':
				doc.quoted = true
			default:
				name.WriteRune(c)
			}
			l.i++
		}
		if doc.delimiter = name.String(); doc.delimiter == "" {
			return nil, errShellUnreadable
		}
		l.heredocs = append(l.heredocs, doc)
		return nil, nil
	case strings.HasPrefix(rest, ">&"), strings.HasPrefix(rest, "<&"):
		l.i += 2
		start := l.i
		for l.i < len(l.src) && (l.src[l.i] >= '0' && l.src[l.i] <= '9' || l.src[l.i] == '-') {
			l.i++
		}
		if l.i > start {
			return nil, nil
		}
		return &shellRedirect{write: true}, nil
	case strings.HasPrefix(rest, ">>"), strings.HasPrefix(rest, ">|"), strings.HasPrefix(rest, "<>"):
		l.i += 2
		return &shellRedirect{write: true}, nil
	case strings.HasPrefix(rest, ">"):
		l.i++
		return &shellRedirect{write: true}, nil
	}
	l.i++
	return &shellRedirect{}, nil
}

// heredocBodies skips the bodies of the heredocs the last line opened, reading
// the substitutions of those the shell expands.
func (l *shellLexer) heredocBodies() error {
	docs := l.heredocs
	l.heredocs = nil
	for _, doc := range docs {
		start, stop := l.i, len(l.src)
		for l.i < len(l.src) {
			lineStart := l.i
			for l.i < len(l.src) && l.src[l.i] != '\n' {
				l.i++
			}
			line := string(l.src[lineStart:l.i])
			if l.i < len(l.src) {
				l.i++
			}
			if doc.tabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == doc.delimiter {
				stop = lineStart
				break
			}
		}
		if doc.quoted {
			continue
		}
		body := &shellLexer{src: l.src[start:stop], depth: l.depth}
		for body.i < len(body.src) {
			switch body.src[body.i] {
			case '\\':
				body.i += 2
			case '$', '`':
				if _, err := body.expansion(); err != nil {
					return err
				}
			default:
				body.i++
			}
		}
		l.parts = append(l.parts, body.parts...)
	}
	return nil
}

// doubleQuoted reads up to the closing quote; the opening one is consumed.
func (l *shellLexer) doubleQuoted() (string, bool, error) {
	var out strings.Builder
	dynamic := false
	for l.i < len(l.src) {
		switch c := l.src[l.i]; c {
		case '"':
			l.i++
			return out.String(), dynamic, nil
		case '\\':
			if l.i+1 >= len(l.src) {
				return "", false, errShellUnreadable
			}
			next := l.src[l.i+1]
			if !strings.ContainsRune("$`\"\\\n", next) {
				out.WriteRune('\\')
			}
			if next != '\n' {
				out.WriteRune(next)
			}
			l.i += 2
		case '$', '`':
			text, err := l.expansion()
			if err != nil {
				return "", false, err
			}
			out.WriteString(text)
			dynamic = true
		default:
			out.WriteRune(c)
			l.i++
		}
	}
	return "", false, errShellUnreadable
}

// expansion reads one $… or `…`, parses any command inside it, and returns the
// text that stands for it in the word.
func (l *shellLexer) expansion() (string, error) {
	if l.src[l.i] == '`' {
		l.i++
		var inner strings.Builder
		for l.i < len(l.src) && l.src[l.i] != '`' {
			if l.src[l.i] == '\\' && l.i+1 < len(l.src) {
				l.i++
			}
			inner.WriteRune(l.src[l.i])
			l.i++
		}
		if l.i >= len(l.src) || l.depth >= maxShellDepth {
			return "", errShellUnreadable
		}
		l.i++
		sub := &shellLexer{src: []rune(inner.String()), depth: l.depth + 1}
		if err := sub.list(0); err != nil {
			return "", err
		}
		l.parts = append(l.parts, sub.parts...)
		return "$()", nil
	}
	switch l.peek(1) {
	case '(':
		l.i += 2
		return "$()", l.nested(')')
	case '\'':
		// $'…' spells characters by escape, so what it says is not what is
		// written.
		return "", errShellUnreadable
	case '{':
		start := l.i
		l.i += 2
		for l.i < len(l.src) {
			switch l.src[l.i] {
			case '}':
				l.i++
				return string(l.src[start:l.i]), nil
			case '\\':
				l.i += 2
			case '$', '`':
				if _, err := l.expansion(); err != nil {
					return "", err
				}
			default:
				l.i++
			}
		}
		return "", errShellUnreadable
	}
	l.i++
	return "$", nil
}

func isDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

var shellAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)

// shellKeywords open a compound command and are followed by a command.
var shellKeywords = map[string]bool{
	"if": true, "then": true, "else": true, "elif": true, "do": true, "while": true, "until": true,
	"{": true, "!": true, "time": true, "coproc": true,
}

// shellWrappers run the command given in their arguments.
var shellWrappers = map[string]bool{
	"sudo": true, "doas": true, "env": true, "command": true, "builtin": true, "exec": true, "nohup": true,
	"timeout": true, "nice": true, "ionice": true, "stdbuf": true, "setsid": true, "xargs": true, "time": true,
}

var shellInterpreters = map[string]bool{"sh": true, "bash": true, "dash": true, "zsh": true, "ksh": true}

// denyForms is every spelling of a command a deny rule is tried against: the
// command itself, without the assignments, keywords and wrappers in front of
// it, by its name instead of its path, and what an interpreter's -c or eval is
// given to run.
//
// Best effort, and it can only widen a refusal. A deny list that names commands
// is a guard rail on every runtime, not a boundary: python can delete a file
// without anything here called rm.
func (p shellPart) denyForms(depth int) []string {
	var out []string
	add := func(words []string) {
		if len(words) == 0 {
			return
		}
		out = append(out, strings.Join(words, " "))
		if base := path.Base(words[0]); base != words[0] {
			out = append(out, strings.Join(append([]string{base}, words[1:]...), " "))
		}
	}
	words := p.words
	add(words)
	for len(words) > 0 && (shellAssignment.MatchString(words[0]) || shellKeywords[words[0]]) {
		words = words[1:]
		add(words)
	}
	if len(words) == 0 {
		return out
	}
	name := path.Base(words[0])
	if shellWrappers[name] {
		// Which of the following words is the command depends on the wrapper's
		// own options, so each is tried.
		for i := 1; i < len(words); i++ {
			add(words[i:])
		}
	}
	if depth >= maxShellDepth {
		return out
	}
	for i := range words {
		var script string
		switch base := path.Base(words[i]); {
		case i > 0 && !shellWrappers[name]:
		case base == "eval":
			script = strings.Join(words[i+1:], " ")
		case shellInterpreters[base]:
			for j := i + 1; j+1 < len(words); j++ {
				if strings.HasPrefix(words[j], "-") && !strings.HasPrefix(words[j], "--") &&
					strings.Contains(words[j], "c") {
					script = words[j+1]
					break
				}
			}
		}
		if script == "" {
			continue
		}
		parts, err := parseShell(script)
		if err != nil {
			continue
		}
		for _, inner := range parts {
			out = append(out, inner.denyForms(depth+1)...)
		}
	}
	return out
}
