package xslt

import (
	"strings"
	"testing"
)

// TestResultDocumentHrefIsURIReference is issue #44: XSLT 3.0 §25.1 requires
// the effective value of href to be a URI Reference (§5.8: the lexical space
// of xs:anyURI, RFC 2396 as amended by RFC 2732 after XLink escaping). A "%"
// that is no escape, and a square bracket that is not around an IPv6 host,
// are outside it; what the escaping covers (a space, non-ASCII) is inside.
// Both ways of delivering the result agree, and a refused href opens no
// SecondaryOutput writer.
func TestResultDocumentHrefIsURIReference(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		href string
		ok   bool
	}{
		{"", true},
		{"a b.xml", true},
		{"résumé.xml", true},
		{"sub/out.xml", true},
		{"a%20b.xml", true},
		{"http://[::1]/x.xml", true},
		{"http://u@[2001:db8::1]:8080/x.xml", true},
		{"//[::1]/x.xml", true},
		{"result-[1].xml", false},
		{"a]b.xml", false},
		{"a b%zz.xml", false},
		{"a%2", false},
		{"http://[bad/x.xml", false},
		{"http://[::1]/x[1].xml", false},
		{"http://[1.2.3.4]/x.xml", false},
		{"http://[::1]x/x.xml", false},
		{"a?b=//[::1]/x.xml", false},
	} {
		sheet := secSheet(t, dir, ``, `<xsl:template match="/"><xsl:result-document href="`+c.href+`"><a/></xsl:result-document></xsl:template>`)
		for _, streamed := range []bool{false, true} {
			var w *secWriters
			if streamed {
				w = &secWriters{}
			}
			_, err := secRun(t, sheet, `<doc/>`, false, w, dir)
			switch {
			case c.ok && err != nil:
				t.Errorf("href %q (streamed=%v) refused: %v", c.href, streamed, err)
			case !c.ok && (err == nil || !strings.Contains(err.Error(), "is not a valid URI reference")):
				t.Errorf("href %q (streamed=%v): err = %v; want the URI reference error", c.href, streamed, err)
			case !c.ok && w != nil && len(w.bufs) != 0:
				t.Errorf("href %q: refused, but a writer was opened: %v", c.href, w.order)
			}
		}
	}
}
