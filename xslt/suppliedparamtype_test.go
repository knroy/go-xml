package xslt

import (
	"strings"
	"testing"

	"github.com/knroy/go-xml/v2/xdm"
)

// GitHub issue #45. XSLT 3.0 section 9.2.1: a value the caller supplies for a
// global xsl:param is converted to its declared type by the function
// conversion rules, and one that will not convert is XTTE0590. It used to be
// bound as supplied, so as="xs:integer" held whatever the caller passed.
func TestSuppliedGlobalParamConvertsToDeclaredType(t *testing.T) {
	sheet := wrap30(`<xsl:param name="n" as="xs:integer" select="1"
  xmlns:xs="http://www.w3.org/2001/XMLSchema"/>
<xsl:template match="/"><xsl:value-of
  select="$n instance of xs:integer, $n + 1"
  xmlns:xs="http://www.w3.org/2001/XMLSchema"/></xsl:template>`)
	run := func(v *xdm.Atomic) (string, error) {
		out, _, err := runAssert(t, sheet, TransformOptions{
			Params: map[string]xdm.Sequence{"n": xdm.One(v)},
		})
		return out, err
	}
	for _, v := range []*xdm.Atomic{xdm.NewUntypedAtomic("7"), xdm.NewInteger(7)} {
		if out, err := run(v); err != nil || out != "true 8" {
			t.Errorf("%s %q: got %q, %v; want \"true 8\"", v.Type, v.String(), out, err)
		}
	}
	// The function conversion rules cast xs:untypedAtomic only: an xs:string
	// is not an xs:integer, and neither is an uncastable untyped value.
	for _, v := range []*xdm.Atomic{xdm.NewString("7"), xdm.NewUntypedAtomic("abc")} {
		if out, err := run(v); err == nil || !strings.Contains(err.Error(), "XTTE0590") {
			t.Errorf("%s %q: got %q, %v; want XTTE0590", v.Type, v.String(), out, err)
		}
	}
}
