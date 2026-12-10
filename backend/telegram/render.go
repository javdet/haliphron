package telegram

import (
	"html"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// How a reply is written for Telegram.
//
// The rules hand over Markdown as an agent writes it. Telegram's HTML is the
// markup least likely to be broken by text nobody escaped for it: every <, >
// and & is escaped first, so nothing the agent wrote can become a tag, and
// then the few constructs the replies use become tags — fenced and inline
// code, **bold**, headings and [links](https://…). Anything else stays as
// written. Should Telegram still refuse the markup, Post sends the text
// without it.
//
// Telegram's limit is 4096 UTF-16 code units of the text after the markup is
// parsed. The rules cut a reply to a number of characters; a character outside
// the Basic Multilingual Plane counts twice here, so the text is cut again in
// Telegram's units before rendering. Rendering only ever removes visible
// characters.

const cutMark = "\n\n…"

// cutUTF16 shortens s to at most n UTF-16 code units, ending in cutMark when
// it had to cut.
func cutUTF16(s string, n int) string {
	if len(utf16.Encode([]rune(s))) <= n {
		return s
	}
	budget := n - len(utf16.Encode([]rune(cutMark)))
	var b strings.Builder
	used := 0
	for _, r := range s {
		w := utf16.RuneLen(r)
		if w < 0 {
			w = 1
		}
		if used+w > budget {
			break
		}
		used += w
		b.WriteRune(r)
	}
	return strings.TrimRight(b.String(), " \t\n") + cutMark
}

var (
	fence   = regexp.MustCompile("(?s)```([A-Za-z0-9_+-]*)\n?(.*?)```")
	inline  = regexp.MustCompile("`([^`\n]+)`")
	bold    = regexp.MustCompile(`\*\*([^*\n]+?)\*\*`)
	heading = regexp.MustCompile(`(?m)^#{1,6}[ \t]+(.+?)[ \t]*#*[ \t]*$`)
	link    = regexp.MustCompile(`\[([^\[\]\n]+)\]\((https?://[^\s()]+)\)`)
)

// toHTML renders Markdown as Telegram's HTML.
func toHTML(md string) string {
	var b strings.Builder
	rest := md
	for {
		loc := fence.FindStringSubmatchIndex(rest)
		if loc == nil {
			b.WriteString(renderInline(rest))
			return b.String()
		}
		b.WriteString(renderInline(rest[:loc[0]]))
		lang, code := rest[loc[2]:loc[3]], rest[loc[4]:loc[5]]
		code = strings.TrimSuffix(code, "\n")
		if lang != "" {
			b.WriteString(`<pre><code class="language-` + lang + `">` + html.EscapeString(code) + "</code></pre>")
		} else {
			b.WriteString("<pre>" + html.EscapeString(code) + "</pre>")
		}
		rest = rest[loc[1]:]
	}
}

// renderInline renders text outside a code block: inline code is set apart
// first, so nothing inside it is read as markup.
func renderInline(s string) string {
	var b strings.Builder
	rest := s
	for {
		loc := inline.FindStringSubmatchIndex(rest)
		if loc == nil {
			b.WriteString(renderProse(rest))
			return b.String()
		}
		b.WriteString(renderProse(rest[:loc[0]]))
		b.WriteString("<code>" + html.EscapeString(rest[loc[2]:loc[3]]) + "</code>")
		rest = rest[loc[1]:]
	}
}

func renderProse(s string) string {
	if s == "" {
		return ""
	}
	s = escape(s)
	s = heading.ReplaceAllString(s, "<b>$1</b>")
	s = link.ReplaceAllStringFunc(s, func(m string) string {
		parts := link.FindStringSubmatch(m)
		return `<a href="` + strings.ReplaceAll(parts[2], `"`, "&quot;") + `">` + parts[1] + "</a>"
	})
	return bold.ReplaceAllString(s, "<b>$1</b>")
}

// escape makes text safe as Telegram HTML content. Only <, > and & mean
// anything there.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// validUTF8 replaces what is not UTF-8, which Telegram refuses outright.
func validUTF8(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.ToValidUTF8(s, "�")
}
