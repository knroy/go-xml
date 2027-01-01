package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/knroy/go-xml/v2/xslt"
)

// TestResultDocumentBracketHrefWritesNothing is issue #44 through the real
// binary: href="result-[1].xml" is not a URI Reference (XSLT 3.0 §25.1), so
// the transform fails and no file appears under -result-dir.
func TestResultDocumentBracketHrefWritesNothing(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	xsl := filepath.Join(dir, "rd.xsl")
	const sheet = `<xsl:stylesheet xmlns:xsl="http://www.w3.org/1999/XSL/Transform" version="3.0">
  <xsl:template name="xsl:initial-template">
    <xsl:result-document href="result-[1].xml"><r/></xsl:result-document>
  </xsl:template>
</xsl:stylesheet>
`
	if err := os.WriteFile(xsl, []byte(sheet), 0o644); err != nil {
		t.Fatal(err)
	}
	results := filepath.Join(dir, "results")
	out, err := exec.Command(bin, "-xsl", xsl, "-initial-template", initialTemplate,
		"-result-dir", results).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "is not a valid URI reference") {
		t.Fatalf("err = %v; want the URI reference error; output:\n%s", err, out)
	}
	if ents, _ := os.ReadDir(results); len(ents) != 0 {
		t.Errorf("the refused href still created %d entries under -result-dir", len(ents))
	}
}

// TestWriteSecondaryRefusesAbsoluteURIHref: an href that is an absolute URI
// names somewhere -result-dir cannot be. It used to be joined as a path, so
// "http://example.org/x.xml" was written to <result-dir>/http:/example.org/.
func TestWriteSecondaryRefusesAbsoluteURIHref(t *testing.T) {
	dir := t.TempDir()
	for _, href := range []string{
		"http://example.org/x.xml",
		"file:///tmp/x.xml",
		"urn:x-out:1",
	} {
		err := writeSecondary([]xslt.SecondaryResult{{Href: href}}, dir)
		if err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("writeSecondary(%q) = %v; want it refused as absolute", href, err)
		}
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 0 {
		t.Errorf("refused hrefs still created %d entries", len(ents))
	}
	// A colon that ends no scheme is an ordinary name... where the host
	// allows one in a file name; "./" and a digit-led segment are relative.
	for _, href := range []string{"./sub/out.xml", "1.xml"} {
		if hasURIScheme(href) {
			t.Errorf("hasURIScheme(%q) = true", href)
		}
	}
}
