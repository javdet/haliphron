package telegram

import (
	"strings"
	"testing"
	"unicode/utf16"
)

func TestMarkdownBecomesTelegramHTMLAndNothingTheAgentWroteBecomesATag(t *testing.T) {
	in := "## Result\n**Ingress restarted** on `staging<1>`.\n" +
		"See [the PR](https://git.example.com/pr/1?a=1&b=2) <b>not bold</b> & more.\n" +
		"```go\nif a < b && c {}\n```\ndone **x"
	want := "<b>Result</b>\n<b>Ingress restarted</b> on <code>staging&lt;1&gt;</code>.\n" +
		`See <a href="https://git.example.com/pr/1?a=1&amp;b=2">the PR</a> &lt;b&gt;not bold&lt;/b&gt; &amp; more.` + "\n" +
		`<pre><code class="language-go">if a &lt; b &amp;&amp; c {}</code></pre>` + "\ndone **x"
	if got := toHTML(in); got != want {
		t.Errorf("rendered\n%s\nwant\n%s", got, want)
	}
}

func TestACodeSpanKeepsItsAsterisks(t *testing.T) {
	if got := toHTML("run `ls **/*.go` now"); got != "run <code>ls **/*.go</code> now" {
		t.Errorf("rendered %q", got)
	}
}

func TestAReplyIsCutInTelegramsOwnUnits(t *testing.T) {
	// Each 🔥 is two UTF-16 units: 3000 of them are 6000 units, past 4096
	// although only 3000 characters.
	s := strings.Repeat("🔥", 3000)
	got := cutUTF16(s, 4096)
	if n := len(utf16.Encode([]rune(got))); n > 4096 {
		t.Errorf("cut to %d units", n)
	}
	if !strings.HasSuffix(got, cutMark) {
		t.Error("the cut is not marked")
	}
	if short := "short"; cutUTF16(short, 4096) != short {
		t.Error("a short reply was changed")
	}
}
