package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestParamFlagSetsStaticAndTypedParams is GitHub issue #45. -p reaches a
// static xsl:param as well as a non-static one, and its value is supplied as
// xs:untypedAtomic, so it converts to the type the parameter declares.
func TestParamFlagSetsStaticAndTypedParams(t *testing.T) {
	bin := buildCLI(t)
	xsl := filepath.Join(t.TempDir(), "p.xsl")
	if err := os.WriteFile(xsl, []byte(`<xsl:stylesheet version="3.0"
    xmlns:xsl="http://www.w3.org/1999/XSL/Transform"
    xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:q="urn:q"
    exclude-result-prefixes="#all">
  <xsl:param name="n" as="xs:integer" select="1" static="yes"/>
  <xsl:param name="q:flag" as="xs:boolean" select="false()" static="yes"/>
  <xsl:param name="rt" as="xs:integer" select="1"/>
  <xsl:template name="xsl:initial-template">
    <out n="{$n + 1}" rt="{$rt + 1}"><on xsl:use-when="$q:flag"/></out>
  </xsl:template>
</xsl:stylesheet>`), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(p ...string) (string, error) {
		args := []string{"-xsl", xsl, "-initial-template", initialTemplate}
		for _, v := range p {
			args = append(args, "-p", v)
		}
		out, err := exec.Command(bin, args...).CombinedOutput()
		return string(out), err
	}

	if out, err := run(); err != nil || !strings.Contains(out, `<out n="2" rt="2"/>`) {
		t.Fatalf("defaults: %v\n%s", err, out)
	}
	out, err := run("n=5", "{urn:q}flag=true", "rt=41")
	if err != nil || !strings.Contains(out, `<out n="6" rt="42"><on/></out>`) {
		t.Fatalf("supplied: %v\n%s", err, out)
	}
	for _, p := range []string{"rt=abc", "n=abc"} {
		if out, err := run(p); err == nil || !strings.Contains(out, "XTTE0590") {
			t.Errorf("-p %s: want XTTE0590, got %v\n%s", p, err, out)
		}
	}
}
