# Options reference

Every configuration field in the library, what it does, what the zero value
means, and when you would change it.

The code in this file is compiled and run before it is committed, so the field
names and types are the real ones.

## The zero value is the answer

Each option struct is designed so that `Options{}` is the setting you would pick
for untrusted input. Nothing here needs configuring to be safe; the fields exist
for when you know something the library does not — that your documents are
smaller than the default allows, or that a particular file really is trusted.

Limits follow one rule throughout:

```go
0    // the default
n    // your number
-1   // no limit — for input you produced yourself
```

Two sets of exceptions, both verified by the boundary tests described in
[testing.md](testing.md):

* **A negative `MaxDepth` means the default, not "no limit"**, in
  `xdm.ParseOptions`, `xpath.Env` and `c14n.MaxDepth` — a depth bound of zero or below would
  reject every document, so there is no useful reading of a negative value
  other than "the caller set nothing". The recursion bounds
  `xdm.ParseOptions.MaxEntityDepth` and `MaxExternalDepth` and
  `xdm.XIncludeOptions.MaxDepth` read a negative value the same way, and have
  no unlimited setting at all: each level is Go recursion, whose overflow is
  fatal, so a value above a documented ceiling (10,000, 100 and 200) is
  treated as the ceiling. Elsewhere — `xsd.ValidateOptions`,
  `relaxng.ValidateOptions`, `xslt.TransformOptions` — a negative `MaxDepth`
  really does mean no limit.
* **`xsd.Options` budgets have no unlimited setting**: `MaxContentModelPositions`,
  `MaxUPAStateWidth`, `MaxUPAPairTests`, `MaxSubsumptionStates`,
  `MaxSubsumptionProduct` and `MaxRestrictionBranches` read zero *or* a
  negative value as the default. Each bounds work that grows exponentially
  or quadratically in the schema text, and `Load` cannot be cancelled, so a
  host that needs more names a number.
* **A negative `MaxItems` really is no bound** (`xpath.Env`,
  `xslt.TransformOptions`, CLI `-max-items`). With it removed, an expression
  such as `1 to 1000000000000` can exhaust memory and end the process rather
  than return `XPDY0130`, so remove it only for input you trust.
* **`xsdnet.HTTPResolver.MaxBytes` has no unlimited setting.** A negative value
  refuses every fetch, with an error naming the limit. That is deliberate: a
  schema is not a stream, so an unbounded read is a way to be handed an
  unbounded allocation. Use a large number, not `-1`.

One struct departs from "the zero value is the answer" on purpose:
**`c14n.Options{}` is an error**, `ErrNoAlgorithm`. Canonicalizing with the
wrong algorithm produces a signature no peer accepts and no local test
catches, so there is no default to fall back to; see
[c14n.Options](#c14noptions-and-c14nmaxdepth).

Every limit is tested at `0`, negative, `1`, exactly at the limit, exactly one
over, and `MaxInt`/`MaxInt64`. The largest value a caller can name is always a
*permissive* setting and never a refusal — it was briefly the opposite, when
`maxBytes+1` overflowed to a negative `io.LimitReader` bound.

### Recognising a refusal: `xdm.ErrResourceLimit`

"Your expression is malformed" and "this processor declined to do the work"
are different conditions with different remedies, but they arrive looking
alike. The specs define an error code for every *semantic* condition and,
outside XPath, none for "I gave up", so most limits have to borrow one: the
recursion cap reports `XPDY0001`, which properly means no context item is
defined. XPath's own limits report `XPDY0130`, which §2.3.1 does define for
an implementation-dependent limit, but the same code covers the parser's
depth caps and the evaluation budgets alike, so a caller reading the code
alone still cannot tell which ran out, or that the expression was well-formed
and merely deeper than this processor will parse.

`xdm.ErrResourceLimit` is a sentinel wrapped into those errors so the two can
be told apart:

```go
seq, err := xpath.Eval(expr, ctx, nil)
switch {
case errors.Is(err, xdm.ErrResourceLimit):
    // The input was refused, not rejected. Retry with a smaller request,
    // shed load, or raise the limit — do not report a syntax error.
case err != nil:
    // A genuine fault in the expression or the document.
}
```

The sentinel is **added** to the error, never substituted for it. The spec
error code and the leading message text are unchanged, so `xdm.ErrorCode`
still returns the code, the conformance suites still match, and existing
code that reads the message keeps working. Wrap a new limit the same way:

```go
return fmt.Errorf("XPDY0130: ... : %w", MaxItems, xdm.ErrResourceLimit)
```

#### Which limits carry it

Every limit below reports a **semantic** code that misdescribes what happened,
and every one of them now also carries the sentinel. The rightmost column is
why the code alone is misleading; the codes are kept because callers and the
conformance suites read them, and changing one is spec-visible.

`xdm`'s own parse limits come first, and they were the last to be covered:
the package that *defines* the sentinel did not apply it to any of its four
limits, so a caller that had adopted `errors.Is` everywhere else still saw a
`xdm.Parse` refusal as an ordinary parse failure. Their messages carry no spec
code at all, which makes them harder to tell apart, not easier — "document
exceeds 100 bytes" and "element \"b\" closed by end element \"a\"" arrive as the
same kind of thing. `xdm/resourcelimit_test.go` pins each one, and pins that a
syntax error does *not* carry the sentinel.

| Limit | Site | Code | What the code actually means |
|---|---|---|---|
| `MaxDepth` | `xdm/parse.go` | *(none)* | reads as a malformed document |
| `MaxNodes` | `xdm/parse.go` | *(none)* | as above |
| `MaxBytes` | `xdm/parse.go` | *(none)* | as above |
| entity expansion budget | `xdm/dtd_entities.go`, `xdm/dtd_external.go` | *(none)* | as above; shared across every document one XInclude pass parses and every parse one XPath evaluation performs, not per parse |
| `XIncludeOptions.MaxDepth` / `MaxFetches` (`maxIncludeDepth` / `maxIncludeFetches` by default) | `xdm/xinclude.go` | *(none)* | the text already said "resource limit exceeded"; now `errors.Is` agrees |
| XInclude node budget (`Parse.MaxNodes`) | `xdm/xinclude.go` | *(none)* | as above; counts everything one pass's inclusions copy in, href-less xpointer selections included |
| text store blocks (`textBlocks`, 1<<17, about 1 GiB of copied text in one tree) | `xdm/record.go` | *(none)* | was a panic; returned by every entry point with an error return (methods with none still panic with this error) |
| streamed ancestor copies (`spineCopiesPerRecord`, 64) | `xdm/bursts.go` | *(none)* | reads as a malformed document; a streamed parse that has copied over 16M ancestor records (elements and their attributes), more than 64 per record of its bursts, is refused where Parse + Transform succeeds. Small bursts share their ancestor copies, so only a spine of tens of thousands of attributes over large bursts reaches it |
| `maxParseDepth` (expression) | `xpath/parser.go` | `XPDY0130` | (the code §2.3.1 names for a limit; it borrowed `XPST0003`, "syntactically invalid", until 2026-09-14) |
| `maxParseDepth` (type) | `xpath/parser_path.go` | `XPDY0130` | as above; a *type* nests through a path the expression counter never sees |
| `maxChainLength` | `xpath/parser.go` | `XPDY0130` | as above; the expression is well-formed, and it is the *length* of one flat operator chain that is refused, not its nesting |
| `MaxItems` | `xpath/context.go` | `XPDY0130` | (no misdescription; the code is this engine's own) |
| `MaxBytes` | `xpath/context.go` | `XPDY0130` | (no misdescription; the code is this engine's own, and the suite already sanctions it for an over-long string — see `fn/codepoints-to-string.xml`. The wording says bytes rather than items, so the two refusals that share the code are still told apart) |
| `MaxNodes` (result tree) | `xpath/context.go` | `XPDY0130` | (no misdescription; the code is this engine's own. Distinct from `xdm/parse.go`'s `MaxNodes`, which bounds a *parse*: this one bounds the nodes a transform or query **constructs**, and the wording says "result-tree nodes" so the three refusals that share the code are told apart) |
| `Env.MaxDepth` | `xpath/context.go` | `XPDY0001` | no context item is defined |
| `backtrackBudget` | `xpath/regex_backtrack.go` | `XPDY0130` | (the code §2.3.1 names for a limit; it borrowed `FORX0002`, "syntactically invalid", until 2026-11-06, about a pattern that was valid) |
| `backtrackMaxDepth` (50,000) | `xpath/regex_backtrack.go` | `XPDY0130` | as above; nested matcher calls of the opt-in backtracking engine, so a long subject is an error, not a stack overflow |
| `MaxRegexpProgram` (100,000 instructions) | `xpath/regex_size.go` | `XPDY0130` | as above; a valid pattern whose compiled program would be larger, from `fn:matches` and the other regex functions. `xpath.CompileBounded` itself returns the bare refusal wrapping `xdm.ErrResourceLimit`, and `xsd` facets report it under their own `pattern %q:` prefix |
| `maxFlattenSteps` (1<<24) | `xdm/maparray.go` | `XPDY0130` | items and arrays one `xdm.Flatten` visits inside arrays; `array:flatten` and `fn:data` also charge `MaxItems`. `xdm.FlattenContext(ctx, seq)` returns this refusal as an error rather than an `internal/xdmlimit` panic, and checks `ctx` every 1024 items (`flattenCheckEvery`); `array:flatten`, `fn:data`, `xsl:copy-of`, `xsl:value-of` and `xsl:attribute` flatten under the evaluation's context, so a host deadline stops a large flatten |
| range length | `xpath/operators.go` | `XPDY0130` | (the code §2.3.1 names for a limit) a range longer than `MaxItems`; a bound outside int64 is an ordinary `xs:integer` and is enumerated, so `1e21 to 1e21+3` is four items. The dead `FOAR0002` bound check was removed in round SK |
| `maxNestDepth` | `xquery/nested.go` | `XPDY0130` | as the XPath caps; it borrowed `XPST0003` until 2026-09-14. Since round SM the 200 levels count across every bracketed body a sub-parser reads back (try/catch, `ordered`, `validate`, `switch`, `if`, computed constructors, string-constructor interpolation, inline functions) |
| `maxConstructorDepth` | `xquery/enclosed.go` | `XPDY0130` | as above |
| `MaxModules` / `MaxModuleBytes` | `xquery/module.go` | *(none)* | the refusal names the budget; it is deliberately **not** `XQST0059`, which would claim the module is not there |
| `MaxSchemaBytes` | `xquery/schemaimport.go` | *(none)* | the refusal names the budget; it is deliberately **not** `XQST0059`, which would claim the schema is not there |
| `MaxSchemaBytes` | `xslt/importschema.go` | *(none)* | as above for `xsl:import-schema`; deliberately **not** `XTSE0220`, which would claim the schema is invalid; wraps `xdm.ErrResourceLimit` |
| `ValidateOptions.MaxDepth` | `xsd/validate.go` | *(none)* | (no misdescription) the `ValidationError` has an empty `Code` and wraps `xdm.ErrResourceLimit`; it reported `cvc-elt.1`, a validity verdict, until round SK. An assertion the processor declined to evaluate is the same: no `cvc-assertion.3` |
| `Options.MaxSchemaFetches` (default 10,000) | `relaxng/compile.go` | *(none)* | include/externalRef fetches per RELAX NG compilation, all routes; the refusal names the budget |
| fetched-document budget (`Options.MaxFetchedNodes` / `MaxFetchedBytes`) | `relaxng/compile.go` | *(none)* | the nodes and text bytes of every fetched include/externalRef document per compilation, by default at xdm's single-document `DefaultMaxNodes` and `DefaultMaxBytes`; wraps `xdm.ErrResourceLimit` |
| `maxSequenceMatcherEdges` (1<<20; `dtd.Options.MaxContentModelEdges`) | `xsd/automaton.go` | *(none)* | follow representation one DTD content model may store in `dtd.Validate`: one per piece plus its unshared members, so a repeated choice of n costs ~2n and a dense `(a?,a?,…)` still stops at ~1450 positions; XSD models keep the `maxUPAStateWidth` (256) cap |
| `CompileOptions.MaxModuleVisits` (default 10,000, ceiling 50,000) | `xslt/compile.go` | *(none)* | `xsl:include`/`xsl:import` resolutions per `Compile`, all routes, static phase and compile both counting, plus each `xsl:use-package` read and compile; the refusal names the budget and wraps `xdm.ErrResourceLimit` |
| `CompileOptions.MaxModuleNodes` (default 500,000) | `xslt/compile.go` | *(none)* | tree nodes compiled across every imported, included and used module per `Compile`, static-phase `fn:transform` compiles included; wraps `xdm.ErrResourceLimit` |
| `fn:transform` nesting | `xslt/fntransform.go` | `XPDY0001` | no context item is defined; the depth is `TransformOptions.MaxDepth`, charged from the call so that a stylesheet transforming itself accumulates it, including across nested compilations; `DefaultMaxDepth` in the static phase |

The XSD case reaches a caller through `xsd.ValidationErrors`, which now
unwraps to the individual `*ValidationError`s, so `errors.Is` over the whole
set finds a sentinel any one of them carries:

```go
if err := schema.Validate(root, opts); errors.Is(err, xdm.ErrResourceLimit) {
    // Nothing was assessed. The document may well be valid.
}
```

Note the asymmetry that makes this worth doing: a refusal says **nothing**
about the input. A document refused for depth may be perfectly valid, and a
pattern refused for its backtracking budget may well match. Reporting either
as a fault tells the user something untrue.

#### Limits that decline before the conservative table answers

`xsd/subsume.go` and `xsd/restrict.go` do not raise anything when their budgets
run out. They return "declined", and the caller falls back to the conservative
XSD 1.0 structural table, which may reject a derivation the exact procedure
would have admitted. That is sound — `xsd/budget_soundness_test.go` proves the
fallback never accepts what the exact answer rejects — but it is silent: a
schema refused because a budget ran out looked exactly like one the table
genuinely forbids.

Since round SK a rejection that follows a **budget** decline is no longer
silent: the schema is still refused (the default limits are unchanged), but
the error wraps `xdm.ErrResourceLimit` and says the restriction is
*undecided, not known to be invalid*, carrying no constraint code, the same
form as the UPA refusal. A rejection after a *structural* decline, or with no
decline at all, is an ordinary verdict and does not carry the sentinel.

The declines are also **counted**, through the
`budgetStats` hook in `xsd/subsume.go`, on the model of `icStats` in
`xsd/identity.go`. Budget declines (fixable by raising
`xsd.Options.MaxSubsumptionStates`, `MaxSubsumptionProduct` or
`MaxRestrictionBranches`, which seed `subsumeMaxStates`, `subsumeMaxProduct`
and `branchLimit`) are counted separately from structural
ones (a recursive model group, an all group, a wildcard — no budget affects
these). The counters are a measurement tool for the package rather than API
surface, and nothing reads them to make a decision: the verdicts are exactly
what they were before the counting existed.

---

## xdm.ParseOptions

Passed to `xdm.Parse` and `xdm.ParseString`, and carried inside
`xsd.Options.ParseOptions` for the documents a schema pulls in.

```go
tree, err := xdm.ParseString(src, xdm.ParseOptions{
    BaseURI:        "file:///srv/docs/invoice.xml",
    TrackPositions: true,
    MaxBytes:       2 << 20,
    MaxNodes:       50_000,
})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `BaseURI` | `string` | none | Recorded on the document node; what `fn:base-uri`, `fn:doc` and relative `xsl:include` resolve against. Set it whenever the document came from somewhere addressable. |
| `StripSpace` | `func(QName) bool` | keep all | Drops whitespace-only text nodes for the element names it returns true for. A predicate rather than a bool because `xsl:strip-space` is per-element. |
| `AllowDOCTYPE` | `bool` | refuse | Permits a `DOCTYPE` declaration. See below. |
| `TrackPositions` | `bool` | off | Records where each element starts, so a validation error can name a line. Keeps each line's start offset and each element's column, not the source text: about 10% more retained memory (parse-10mb 37.2 → 41.5 MB), no extra parse time. |
| `MaxDepth` | `int` | `DefaultMaxDepth` = 1000 | Nesting limit. Deep input is the cheapest route to stack exhaustion. Negative means the default. Any positive value is honoured: the parse is iterative, so `math.MaxInt` lifts the bound, but validation, serialization, XInclude and C14N recurse per level afterwards, and a Go stack overflow ends the process. |
| `MaxBytes` | `int64` | `DefaultMaxBytes` = 64 MB | Source size limit, enforced on the read. |
| `MaxNodes` | `int` | `DefaultMaxNodes` = 10,000,000 | Node count limit: elements, attributes, namespace declarations, text, comments and PIs. Whitespace-only text is not counted (it always sits between two counted nodes, and a tree strips it after the parse where a stream strips it during, so counting it would make the two disagree). |
| `MaxEntityDepth` | `int` | 100 | How deeply entity references nest inside replacement text. Negative means the default; above 10,000 reads as 10,000, since each level is Go recursion. Raising it also raises expansion time, which is quadratic in a chain's depth. |
| `MaxEntityBytes` | `int64` | 64 KiB | One general entity's fully expanded replacement text. Negative: no per-entity limit (`MaxTotalEntityBytes` still applies). Measured: the RFC 3987 type library fits six times over, a five-level billion-laughs does not. Not `dtd.LoadOptions.MaxEntityBytes`, which is a DTD load's total. |
| `MaxTotalEntityBytes` | `int64` | 1 MiB | Every expansion of one document together, external fetches, an XInclude pass's documents and one XPath evaluation's parses included. Negative: no limit, which lets a few hundred bytes expand to all of memory. |
| `MaxEntities` | `int` | 10,000 | General entities, and separately parameter entities, one DTD may declare (later declarations are not read), and references one rewritten source may substitute (more is refused). Negative: no limit. |
| `MaxExternalFetches` | `int` | 64 | External resources (entities, the external subset) one document reads through `ExternalEntities`. Negative: no limit. |
| `MaxExternalFetchBytes` | `int64` | 512 KiB | One fetched external resource. Negative: no per-fetch limit; `MaxTotalEntityBytes` still bounds the read. |
| `MaxExternalDepth` | `int` | 10 | Nesting of external and parameter entities. Negative means the default; above 100 reads as 100, since parameter nesting restarts in each external level and the stack cost is quadratic. |
| `Warn` | `func(error)` | silent | Receives the errors a parse reports without failing: today the xml:id errors of xml:id §4/§6, a duplicate value (an xml:id repeating another xml:id or a DTD-declared ID, or a DTD-declared ID repeating an xml:id) and a value that is not an NCName after normalisation. Each is an `*xdm.Error` with code `XQDY0091`; the attribute stays an ID and the parse succeeds. At most 100 per parse, then one "suppressed" summary. Applies to `Parse`, `ParseString` and `ParseBursts`. |

### Why there are two size limits

A node costs a fixed ~200 bytes whatever it holds, so the heap a document needs
follows its **node count**, not its length. Measured:

| document | input | heap | amplification |
|---|---|---|---|
| `<a/>` repeated | 0.8 MB | 40.7 MB | 53.3x |
| invoice-like | 11.9 MB | 284.7 MB | 23.9x |
| text-heavy | 39.5 MB | 74.2 MB | 1.9x |

Across a 1.9x–53x spread a byte cap says very little about memory. `MaxBytes`
bounds the read; `MaxNodes` bounds what the read can allocate. `DefaultMaxNodes`
is chosen to cap a tree at roughly 2 GB.

Tighten both if you know your shape:

```go
// Invoices, not archives.
xdm.ParseOptions{MaxBytes: 2 << 20, MaxNodes: 100_000}

// Input this process produced itself.
xdm.ParseOptions{MaxBytes: -1, MaxNodes: -1}
```

### AllowDOCTYPE

Off by default because a DOCTYPE is the entry point for XXE and
entity-expansion attacks. **Turning it on does not reopen either** —
internal entities expand under depth and size bounds, and an external entity is
refused unless `ExternalEntities` supplies a resolver (see
[security.md](security.md)) — but it is still the wider setting.

You need it for UBL, whose dependency graph reaches the W3C XML Signature
schema, and that file carries a DOCTYPE:

```go
xsd.LoadFile("UBL-Invoice-2.1.xsd", xsd.Options{
    ParseOptions: xdm.ParseOptions{AllowDOCTYPE: true},
})
```

Reasonable for schemas you ship. Leave it off for instance documents.

With `ExternalEntities` set as well, every declaration is read, so a reference
to an entity declared in neither subset of a document with an external subset
or a parameter-entity reference is only invalid (XML 1.0 §4.1, VC: Entity
Declared): the parse drops the reference, in content, an attribute value or
an ATTLIST default, and records the fault, which `dtd.Validate` reports. A
document whose entities hold markup is rewritten and parsed twice; both parses
use the same declarations, so the rule, and the external subset's defaults and
element declarations, apply to it alike. Without a resolver it is refused, since the declaration
may be in what was not read. Validity faults the tree cannot show, such as
white space written as a character reference in element content, are recorded
the same way.

---

## xsd.Options

Passed to `xsd.Load`, `xsd.LoadFile` and `xsd.LoadFiles`.

```go
schema, err := xsd.LoadFile("main.xsd", xsd.Options{
    Version:      xsd.Version11,
    MaxDocuments: 64,
    Resolver:     &xsd.FileResolver{Root: "/srv/schemas"},
})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `Version` | `Version` | `Version10` | Selects XSD 1.0 or 1.1. The zero value is 1.0 so that a schema written for 1.0 does not silently acquire 1.1's relaxations — 1.1 changes which *schemas* are legal, not only which documents. |
| `MaxDocuments` | `int` | `DefaultMaxDocuments` = 512 | How many documents one assembly may read, following `import`, `include` and `redefine`. |
| `MaxContentModelPositions` | `int` | `DefaultMaxContentModelPositions` = 8192 | Positions in any one compiled content model — the **memory** bound on a model, at ~400 bytes per position, so ~3.3 MB by default. A model over the limit is not compiled and the schema is refused with `xdm.ErrResourceLimit`; its constraints are undecided, never assumed to hold. Raising it authorises proportional memory. See [security](security.md). |
| `MaxUPAStateWidth` | `int` | `DefaultMaxUPAStateWidth` = 256 | Competing positions one content-model state may hold for the Unique Particle Attribution check, which compares them pairwise. A wider state refuses the schema with `xdm.ErrResourceLimit` (undecided, not ambiguous). Validation compiles under the same width. The widest real state measured is 72; raising it grants CPU, quadratic in the width per state. Negative means the default. |
| `MaxUPAPairTests` | `int` | `DefaultMaxUPAPairTests` = 4,194,304 | Pair comparisons the UPA check makes across all states of one model; past it the schema is refused as above. Negative means the default. |
| `MaxSubsumptionStates` | `int` | `DefaultMaxSubsumptionStates` = 4096 | XSD 1.1 only: states of the automaton unrolled for each side of a restriction when §3.4.6.4 is decided by language inclusion. Past it the exact check **declines** and the 1.0 table decides, which may reject a derivation the exact check admits, never the reverse; such a rejection wraps `xdm.ErrResourceLimit` (undecided, not invalid) and carries no constraint code. Unrolling is exponential in the schema text. Negative means the default. |
| `MaxSubsumptionProduct` | `int` | `DefaultMaxSubsumptionProduct` = 20000 | XSD 1.1 only: pairs the same inclusion check explores; past it the check declines as above. Negative means the default. |
| `MaxRestrictionBranches` | `int` | `DefaultMaxRestrictionBranches` = 4096 | XSD 1.1 only: branches enumerated through a model restricting an all group (the product of its choice arities); past it the check declines as above. Negative means the default. |
| `Resolver` | `Resolver` | none configured | How a `schemaLocation` becomes bytes. Nothing is fetched unless you supply one; the nil default follows the grant the entry point already made — `Load` refuses a named location, `LoadFile` and `LoadFiles` root a `FileResolver` at the directories they were handed. See below. |
| `ParseOptions` | `xdm.ParseOptions` | zero | Applied to every document the assembly reads. |
| `LaxUPA` | `bool` | enforce | Relaxes Unique Particle Attribution. Some published schemas violate it; this loads them anyway. |
| `XPathVersion` | `xpath.Version` | `XPath20` | The version of XPath the 1.1 assertions and conditional type alternatives are written in. See [Choosing a language version](#choosing-a-language-version). |

### Resolvers

`FileResolver` reads from disk. **Set `Root`** whenever a location could be
influenced by anyone but you — it refuses `..`, absolute paths, `file:` URLs and
symlinks that lead outside:

```go
&xsd.FileResolver{Root: "/srv/schemas"}
```

`HTTPResolver` adds network fetching, which is off unless you ask for it. It
lives in its own package, `github.com/knroy/go-xml/v2/xsd/xsdnet`, so only a
program that imports it links `net/http`:

```go
&xsdnet.HTTPResolver{
    Timeout:   10 * time.Second,          // xsdnet.DefaultFetchTimeout = 30s
    MaxBytes:  4 << 20,                   // xsdnet.DefaultMaxSchemaBytes = 16 MB
    AllowHost: func(h string) bool { return h == "schemas.example.com" },
    Files:     &xsd.FileResolver{Root: "/srv/schemas"},
}
```

The SSRF control is two halves, and they do different jobs.

`AllowHost` narrows the **namespace**: it runs before the request **and on
every redirect hop**, so a permitted host cannot bounce you to a denied one. It
sees `u.Hostname()`, so userinfo tricks like `http://good.example@127.0.0.1/`
do not fool it.

The dialler enforces the **boundary**. A name is not an address, so a permitted
name that resolves to `127.0.0.1` or to `169.254.169.254` — the cloud instance
metadata address — would otherwise be fetched. The check runs on the resolved
IP at dial time, which is the only point where the guarantee holds: it also
closes the DNS-rebinding window, where a name approved earlier is re-resolved
to a refused address before the connection is made. Loopback, unspecified,
link-local, multicast, unique-local, RFC1918, carrier-grade NAT and the
IPv4-mapped forms of all of them are refused by default.

`AllowPrivateAddresses: true` re-permits them, for a caller that genuinely
fetches from a private network.

`Client` lets you supply your own `*http.Client`; the redirect check is
installed on a copy, so your client is not mutated. Supplying your own
`Transport` disables the address filter, on the reasoning that you have then
chosen how connections are made — apply your own `Control` if you want both.

---

## xsd.ValidateOptions

Passed to `Schema.Validate`, `ValidateContext`, `ValidateCopy` and
`ValidateCopyContext`. `Validate` only checks the document; `ValidateCopy`
returns a typed copy of it.

```go
typed, err := schema.ValidateCopy(doc.Root, xsd.ValidateOptions{
    MaxErrors: 25,
})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `MaxErrors` | `int` | `DefaultMaxErrors` = 100 | Stops after this many failures. A document wrong in every element would otherwise produce an error per element, which helps nobody and costs memory proportional to the document. A negative value means no limit. |
| `MaxDepth` | `int` | `DefaultMaxDepth` = 1000 | Recursion limit for validation. A negative value means no limit. |
| `MaxMatchStates` | `int` | `DefaultMaxMatchStates` = 4096 | Simultaneous count readings carried while matching one element's children against a model with nested occurrence bounds; past it the element fails with "content model needs more simultaneous states than the limit allows" (undecided, not invalid). Real schemas stay at one or two. A negative value means no limit: the set is finite, but a hostile schema can make it exponential in its nesting, and only `ValidateContext` cancellation stops it. XSLT and XQuery validation, tree and streamed, use the default. |

> **A negative value means no limit throughout.** `xsd.ValidateOptions`
> `MaxErrors` and `MaxDepth`, `dtd.Options.MaxErrors` and `xdm.ParseOptions`
> all read it the same way, and `0` selects the default rather than zero of
> anything. `MaxErrors` did not always: the stop check was
> `len(v.errs) >= v.opts.MaxErrors` with no `> 0` guard, so `0 >= -1` held on
> the first failure, validation stopped before recording anything, and
> `Validate` returned `nil` for a flagrantly invalid document — a silent pass.
> The guard is now `v.opts.MaxErrors > 0 &&`, matching `dtd`, and
> `xsd/limits_boundary_test.go` fails against any revision that drops it.

### Bounding a run with a context

`Schema.ValidateContext(ctx, root, opts)` is `Validate` with a cancellable
context. `Validate` itself is unchanged and delegates with
`context.Background()`, so existing callers keep working.

```go
ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
defer cancel()
err := schema.ValidateContext(ctx, doc.Root, xsd.ValidateOptions{})
```

A cancelled or expired context returns the context's **own** error —
`context.Canceled` or `context.DeadlineExceeded`, matchable with `errors.Is` —
and *not* a `*ValidationErrors`. That distinction is the point: "I ran out of
time" is not a verdict on the document, and the failures found so far are
discarded rather than handed back as a partial one.

Cancellation is observed once per element of the tree walk and once per node
selected by an identity constraint. Those are the two places a run can spend
unbounded time; see [security.md](security.md) for the measured cost of the
second. It is not observed inside a single element's content-model matching,
which is bounded by that element's own declaration.

`Schema.ValidateElement`, `ValidateElementLax` and `ValidateAgainstType` do not
take a context. They exist for XSLT's `validation="strict"` on a *constructed*
element, which is bounded by what the transform just built — and the transform
already has the caller's context.

### Why validation has its own MaxDepth

It is deliberately not the parser's. Validation recurses once per element depth
at roughly 3 kB of stack a level, and exceeding Go's stack limit is
`fatal error: stack overflow` — which `recover()` cannot catch, so it kills the
process rather than failing the request.

Raising `xdm.ParseOptions.MaxDepth` to accept a legitimately deep document is a
different decision from letting the validator recurse that far. If you need
both, raise both, knowingly:

```go
xdm.ParseOptions{MaxDepth: 5000}       // accept the document
xsd.ValidateOptions{MaxDepth: 5000}    // and validate it
```

### Typed trees and concurrency

`Validate` only reads the tree. A compiled `*Schema` is safe to share across
goroutines, and so is a tree being validated. (v1's `Annotate`, which wrote
types into the tree passed in, is gone in v2: a tree is not edited once
built.)

`Schema.ValidateCopy(root, opts)` (and `ValidateCopyContext`) validates a copy
of the whole tree and returns the copy's counterpart of `root`, typed -- each node's
annotation, with the resolved `DerivedPrimitive`, `ListItem`, `UnionMember`
and `nilled` recorded beside it, defaulted attributes added and ignorable
whitespace stripped -- valid or not, together with the error `Validate`
would have returned. The input is never written to, so one tree can be
validated from several goroutines at once. The copy carries every typing
property, base and document URIs, the DOCTYPE and unparsed entities;
whitespace stripping and default attributes happen on the copy. Error
positions come from the original when it was parsed with `TrackPositions`;
`Position()` on a copied node itself reports none. The copy is a new tree, so
`doc(document-uri($copy)) is $copy` is false until the caller registers it.

---

## xsd.CheckOptions

Passed to `Schema.CheckConstraints`, which runs the schema-component constraints
that loading defers.

```go
err := schema.CheckConstraints(xsd.CheckOptions{Version: xsd.Version11})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `Version` | `Version` | `Version10` | Which version's rules to apply. Match whatever you loaded with. |
| `LaxUPA` | `bool` | enforce | Skips Unique Particle Attribution, as in `xsd.Options`. |

---

## xslt.CompileOptions

Passed to `xslt.Compile`, or to `xslt.CompileContext` to bound the compile
with a context (see [Bounding a compile with a context](#bounding-a-compile-with-a-context)).
Compilation is the expensive step — do it once and
share the `*Stylesheet`.

```go
sty, err := xslt.Compile(sheet.Root, xslt.CompileOptions{
    BaseURI:      "file:///srv/xsl/main.xsl",
    Resolver:     resolver,
    StaticParams: map[string]xdm.Sequence{
        "build": xdm.One(xdm.NewString("42")),
    },
})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `BaseURI` | `string` | none | What relative `xsl:include` and `xsl:import` resolve against. |
| `Resolver` | `ModuleResolver` | disabled | Loads included and imported modules. **Nil means a stylesheet cannot pull in another file** — the safe default. `xslt.NewFileResolver(roots...)` confines it to directories you name, each covering its subdirectories to any depth; a symlink out of a root is refused at the open by `os.Root`, so it does not escape. |
| `StaticParams` | `map[string]xdm.Sequence` | none | Values for `xsl:param static="yes"`, keyed by the parameter's `{uri}local` name. A static parameter is bound before static analysis begins, so its value must come from the caller rather than from `Transform`'s runtime `Params`. |
| `SchemaResolver` | `xsd.Resolver` | disabled | Loads schemas for `xsl:import-schema`. |
| `SchemaParseOptions` | `xdm.ParseOptions` | refuses a DOCTYPE | Parser options for every schema document `xsl:import-schema` loads, and for what those documents include and import. A document a `CatalogResolver` answers from its own table may carry a DOCTYPE regardless. |
| `MaxSchemaBytes` | `int64` | `DefaultMaxSchemaBytes` = 16 MB | Total schema source one compilation may read through `SchemaResolver`, cumulatively across every `xsl:import-schema` of every module and package, every document its `xs:include`/`xs:import`/`xs:redefine` closure reaches, and every compilation `fn:transform` starts from the static phase. An inline `<xs:schema>` is not charged; what it includes is. Zero means `DefaultMaxSchemaBytes` (16 MB). Exceeding it fails the compilation with `xdm.ErrResourceLimit`, never `XTSE0220`. |
| `MaxModuleVisits` | `int` | 10,000 | `xsl:include`/`xsl:import`/`xsl:use-package` module visits one compilation makes, over every route (a module reached on several paths is visited once per path), the static phase and the compile both counting, and every compilation `fn:transform` starts, from the static phase or from a transform of this stylesheet, spending the same allowance. The largest real stylesheets need about 120. **No unlimited setting**: the visits also bound how deep a package, import or include chain recurses, and a Go stack overflow is fatal, so a negative value or one above 50,000 is read as 50,000 (about 190 MB of stack for a chain that deep, a fifth of Go's default 1 GB maximum). Exceeding it fails the compilation with `xdm.ErrResourceLimit`. |
| `MaxModuleNodes` | `int` | 500,000 | Tree nodes of the modules one compilation compiles, charged once per compile, so a module imported many times costs its size each time; the principal module is not charged, a nested `fn:transform` compilation's is. Real stylesheets need about 40,000 (xslTNG). Negative is no limit, for trusted stylesheets: compile time and memory then grow with the modules, `MaxModuleVisits` still bounding their number. Exceeding it fails the compilation with `xdm.ErrResourceLimit`. |
| `XPathVersion` | `*xpath.Version` | derive | Pins the XPath version for every expression in the stylesheet, overriding what the stylesheet declares. Nil derives it from the `version` attribute. See [Choosing a language version](#choosing-a-language-version). |

### Choosing a language version

Three languages meet in this library and each picks its version differently,
because each is asked a different question.

**XSLT** is chosen by the stylesheet. The `version` attribute says which
language the stylesheet is written in, and the engine believes it. A version
this processor does not know is read as the highest it does, which is what
forwards compatibility means.

**XPath inside a stylesheet** follows from that, and not as the identity you
might expect:

| Stylesheet `version` | XPath compiled |
|---|---|
| `1.0` | XPath 2.0, under the 1.0 backwards-compatibility rules |
| `2.0` | XPath 2.0 |
| `3.0` | **XPath 3.1** |

XSLT 3.0 section 2.2 requires an XPath 3.1 processor, so `version="3.0"` gets
maps, arrays and the lookup operator, not merely the 3.0 additions. Such a
stylesheet also gets the `map:`, `array:`, `math:` and `err:` prefixes
predeclared, per section 3.1 — a stylesheet that binds one itself still wins.

The version is *static per element*, exactly like the base URI and the default
collation, so an included 2.0 module keeps its own answer inside a 3.0
stylesheet rather than inheriting the importing module's.

**XPath inside a schema** does not follow from anything, because a schema
document states no XPath version anywhere. It is XPath 2.0, which is what XSD
1.1 requires: assertions are defined against a subset of 2.0.

`XPathVersion` overrides the derivation in both directions:

```go
// Hold an untrusted stylesheet down to the smaller language, whatever it
// declares.
v := xpath.XPath20
sty, err := xslt.Compile(sheet.Root, xslt.CompileOptions{XPathVersion: &v})

// Let assertions in your own schemas use the 3.1 function library.
schema, err := xsd.LoadFile("main.xsd", xsd.Options{
    Version:      xsd.Version11,
    XPathVersion: xpath.XPath31,
})
```

Setting it is a deliberate departure from conformance, which is why nothing
sets it implicitly. Raising a version makes a document this engine's rather
than every engine's: a stylesheet or schema that relies on a construct its
declared version does not have will be rejected by any other conforming
processor. Lowering one is the safer direction — it narrows the surface a
document you did not write can reach.

On the command line the same choice is `-xpath-version`:

```sh
go-xml -xsl sheet.xsl -xpath-version 2.0 in.xml
go-xml validate -xsd s.xsd -xsd-version 1.1 -xpath-version 3.1 in.xml
```

For the transform it defaults to deriving from the stylesheet; for `validate`
it defaults to `2.0`, since there is nothing in a schema to derive it from.

### Bounding a compile with a context

`xslt.CompileContext(ctx, doc, opts)` is `Compile` with a cancellable context.
`Compile` itself is unchanged and delegates with `context.Background()`.

```go
ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
defer cancel()
sty, err := xslt.CompileContext(ctx, sheet.Root, xslt.CompileOptions{})
```

Compilations in one process run one at a time. A `CompileContext` call
waiting for its turn returns `ctx.Err()` as soon as its context is done, and
one already running observes the context throughout its static phase —
`use-when`, shadow attributes and `static="yes"` variables, including a
compilation an `fn:transform` call there starts. A stylesheet that
`fn:transform` compiles while a transform runs is compiled under that
transform's context.

---

## xslt.TransformOptions

Passed to `Stylesheet.Transform`, once per document.

```go
res, err := sty.Transform(ctx, doc.Root, xslt.TransformOptions{
    Params:   map[string]xdm.Sequence{"who": xdm.One(xdm.NewString("world"))},
    MaxDepth: 2000,
    Now:      time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `Params` | `map[string]xdm.Sequence` | none | Values for top-level `xsl:param`, keyed by Clark name (`{uri}local`, or plain `local` for no namespace). A value is converted to the parameter's declared `as` type by the function conversion rules (XSLT 3.0 §9.2.1): an `xs:untypedAtomic` is cast, and a value that does not convert — an `xs:string` supplied for `as="xs:integer"` — is `XTTE0590`. A name that is a static parameter is ignored here; set it through `CompileOptions.StaticParams`. |
| `Documents` | `xpath.DocumentResolver` | disabled | Resolves `fn:doc` and `fn:document`, and `fn:transform`'s `stylesheet-location` and `source-location`. **Nil disables them**, which is the default: a stylesheet that can open arbitrary URIs is an SSRF and file-disclosure vector. A resolver that also implements `xslt.StreamingDocumentResolver` has a streamable `xsl:source-document` or `xsl:merge-source` stream its documents; see [below](#xsltstreamingdocumentresolver). |
| `Collections` | `xpath.CollectionResolver` | disabled | Resolves `fn:collection`. **Nil disables it**, and setting `Documents` does not set this — the two are separate switches on purpose. |
| `MaxDepth` | `int` | `DefaultMaxDepth` = 1000 | Template recursion limit, and the bound on `fn:transform` nesting. Catches a stylesheet with no base case. |
| `MaxItems` | `int` | `xpath.MaxItems` = 5,000,000 | Items one transformation may materialise, `XPDY0130` past it. Negative removes the bound; nested `fn:transform` and `xsl:evaluate` keep the caller's. Since round SM it also covers what live local variables and parameters hold, `xsl:on-empty`/`xsl:on-non-empty` output after each instruction, streamed `xsl:merge` groups, streamed accumulator recorders and held `climbSort` nodes; an `xsl:number level="any"` table it refuses is not built, and that execution walks instead. |
| `MaxMergeStreams` | `int` | 64 | Documents streamed `xsl:merge` reads at once, counted over every merge open at the time (one run from another's action, and one in a nested `fn:transform`, share the count). Each holds its open resource (a file descriptor for a `FileResolver`), a cursor and a coroutine until its merge ends. **Refuses nothing**: a merge that would pass it reads its inputs on the tree instead, with the same result. Negative is no limit, which lets a `for-each-source` naming many URIs hold that many open at once. Nested `fn:transform` keeps the caller's; the static phase has the default. |
| `MaxNodes` | `int` | `xpath.MaxNodes` = 2,000,000 | Result- and temporary-tree nodes the transform may hold, `XPDY0130` past it. Negative removes the bound. In a streamed `xsl:for-each`/`xsl:iterate` an item that writes no output hands back what it dropped, so only what it carries on counts; elsewhere every node built counts. |
| `MaxBytes` | `int64` | `xpath.MaxBytes` = 1 GiB | String content held, on `MaxNodes`' terms. Since round SM it counts kept `xsl:message` text, `inherit-namespaces="no"` undeclarations, and copied attribute and text values under 8 KiB in `snapshot()`, `copy-of()` and `xsl:sequence`. |
| `MaxNodesBuilt` | `int64` | 0: a streamed item hands back at most 4,096 nodes | Every node built, refunds notwithstanding. Positive bounds the total and lifts the per-item cap; negative removes both, so only what is held is bounded. |
| `MaxBytesBuilt` | `int64` | 0: at most 65,536 bytes per item | `MaxNodesBuilt` for string content. |
| `DisableAssertions` | `bool` | `false` — assertions enabled | Turns off `xsl:assert` checking for the whole transformation. XSLT 3.0 §22.2: "By default, assertions are enabled." |
| `InitialMode` | `string` | default mode | Mode for the initial `apply-templates`. |
| `InitialTemplate` | `string` | match the root | Invokes a named template instead, which is how a stylesheet of only named templates is entered. |
| `Now` | `time.Time` | wall clock | Fixes what `fn:current-dateTime` returns. Set it to make a transform reproducible — the same input gives the same output, which is what makes golden-file tests possible. |
| `ImplicitTimezone` | `int` | UTC | Offset in minutes for values that carry no timezone. |

### MaxDepth counts ordinary descent

It is not only "a template calling itself". An identity transform recurses once
per level of the document, so a limit below the parser's would refuse documents
you had just successfully parsed. The default matches `xdm.DefaultMaxDepth` for
that reason. Raise it only alongside the parser's.

It also bounds `fn:transform` **nesting**, and that count is inherited rather
than restarted. A nested transform is a transformation of its own in every
other respect — its own entry point, parameters and initial mode — but a budget
that began again at each level would not be a budget: a stylesheet applying
`fn:transform` to itself would spend the full allowance at every level and
reach the stack instead of the limit, which is a Go runtime fatal that
`recover()` does not catch. So the depth is charged from the call rather than
from the runtime the stylesheet was entered with, and the refusal is
`XPDY0001` wrapping `xdm.ErrResourceLimit`.

The same count covers a static variable or parameter that calls
`fn:transform` while the stylesheet is still compiling: the nested
compilation's static phase continues the caller's depth under its bound
(`DefaultMaxDepth` for a top-level `Compile`), so a stylesheet that passes
its own text to `fn:transform` from a static expression is refused rather
than overflowing the stack.

The nested transform's XPath context starts at that depth too, not at zero, so
the count survives a hop through another language: an XQuery query or
`xpath.Eval` caller (which reaches `fn:transform` when the program links
`xslt`) is charged from its own `Context.Depth` and bounded by its
`Env.MaxDepth`, and a stylesheet that calls back into a query that
transforms again keeps accumulating rather than restarting.

### DisableAssertions

XSLT 3.0 §22.2 asks for it: "An implementation *should* provide an external
mechanism to disable assertion checking for the stylesheet as a whole (either
statically or dynamically). The detail of such mechanisms is
implementation-defined."

This is the dynamic reading, so one compiled stylesheet can be run with
assertions on in test and off in production without recompiling:

```go
res, err := sty.Transform(ctx, doc.Root, xslt.TransformOptions{
    DisableAssertions: true,
})
```

A disabled assertion is skipped before its `@test` is evaluated, so it cannot
fail and costs nothing. It is also the *only* thing that skips one — §22.2
closes by asking implementations to "avoid optimizing `xsl:assert` instructions
away", so nothing else in this engine elides them.

The static reading is `use-when`, which §22.2 names first and which needs no
option: a `use-when="false()"` removes the element before compilation.

### Cancellation

`Transform` takes a `context.Context`. That is the bound on a transform that is
merely slow rather than infinitely recursive — always set a deadline for
untrusted input:

```go
ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
defer cancel()
res, err := sty.Transform(ctx, doc.Root, xslt.TransformOptions{})
```

### Source trees are read-only during a transform

A transform indexes the parsed documents it reads: `xsl:key` tables, and,
for `//x[p]` paths from a document root, which nodes have an `x` child. Both
are built on first use and kept until the transform ends. Do not change a
parsed tree's children, attributes or names from Go (the `xdm.Node` setters)
while a transform that reads it is running, for example from a host
function; the indexes would then answer for the old tree. Trees built during the transform (temporary
trees, results) and trees not produced by `xdm.Parse` are never indexed this
way.

### xsl:output: the default HTML version

With `method="html"` (stated, or chosen because the result's document element
is `html`) and neither `version` nor `html-version`, the requested HTML
version is **5.0**, for XSLT 2.0 and 3.0 stylesheets alike. XSLT 3.0 §26
leaves the default implementation-defined; 5.0 is what Saxon-HE 12.7 applies.
So the result gets `<!DOCTYPE HTML>` before an `html` document element (and
only then, Serialization 3.1 §7.4.6) and the HTML5 void elements: `<br>`,
`<wbr>`, `<frame></frame>`. `version="4.0"` or `html-version="4.01"` still
gives HTML 4 rules. The same default applies to `xsl:result-document`, to
`fn:serialize`'s element form, to `xslt.Serialize` with zero `OutputSettings`
and so to XQuery results serialised through it (XQuery 3.1 Appendix D leaves
`html-version` implementation-defined). `fn:serialize`'s map form defaults to
5 as F&O 3.1 requires.

`method="xhtml"` keeps XHTML 1.0 rules when `html-version` is absent (no
doctype, `<frame />`), as Saxon-HE 12.7 does; set `html-version="5"` for
XHTML5.

An HTML5 result streams through `TransformOptions.Output` and
`SecondaryOutput` as an HTML 4 one does: prefix normalisation (an element in
the XHTML, SVG or MathML namespace written unprefixed) is decided per element
as its start tag is written, and the bare doctype waits only for the first
element. What html's default `indent="yes"` holds is unchanged (see
known-gaps.md).

---

## xpath.CompileOptions

Passed to `xpath.CompileWith`. `xpath.Compile(src, ns)` is the two-argument
convenience form and compiles as XPath 2.0; everything else is a field here.

```go
c, err := xpath.CompileWith(src, xpath.CompileOptions{
    Namespaces: ns,
    Version:    xpath.XPath31,
    Context:    ctx,       // a deadline for the compile itself
    MaxBytes:   1 << 20,   // refuse a source longer than this
})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `Namespaces` | `NamespaceResolver` | no prefixes bound | Resolves prefixes in the expression. `nil` is fine for an expression that uses none. |
| `Version` | `Version` | `XPath20` | Which version of the language to parse. The zero value is 2.0 so that an existing `Compile` caller keeps the behaviour it had. |
| `RefFloor` | `Version` | same as `Version` | The lowest version whose named-function-reference rules apply; XSLT sets it from the stylesheet's own `version`. |
| `XQuery` | `bool` | XPath | The expression came from an XQuery module; see `ParseXQuery` for the one rule that differs. |
| `Context` | `context.Context` | no deadline | A deadline or cancellation for the compile. The optimiser checks it every few thousand nodes; parsing does not, so a refusal can arrive late on a very large source. `XPDY0130` wrapping `xdm.ErrResourceLimit` and the context's error. |
| `MaxBytes` | `int` | unbounded | Refuse a source longer than this before parsing it, as `XPDY0130` wrapping `xdm.ErrResourceLimit`. |
| `XPath10` | `bool` | off | Compile as XPath 1.0, for a host defined on 1.0 (c14n's XML-DSig filters use it). Implies 1.0 compatibility mode and adds the 1.0 number model and grammar where that mode still follows 2.0: `number("+1")`, `number("1e3")` and `number("INF")` are NaN, `sum()` of a non-number is NaN, `string()` writes `10000000`, `Infinity` and `0` where 2.0 writes `1.0E7`, `INF` and `-0`, `1 < 2 < 3` parses as `(1 < 2) < 3` with `=` binding looser than `<`, and `10div 2` lexes. 2.0 constructs are still accepted. Not for XSLT 1.0-compatible stylesheets, which keep `WithCompatMode`'s 2.0 answers. |

`CompileVersion`, `CompileXQuery` and `CompileVersionRefFloor` are the older
positional spellings. They are deprecated as of 2026-09-14, delegate to
`CompileWith`, and stay for the life of v1; nothing in this repository calls
them any more.

---

## xpath.Context

XPath has no `Options` struct; configuration is the evaluation context you build
with `xpath.NewContext(item, funcs, configure...)`. A context has three parts:

- the **scope** — focus, variables, function library, recursion depth — which
  the engine copies on every step, predicate and binding, so it is a few words
  (160 bytes);
- the **environment** (`xpath.Env`) — cancellation, resolvers, limits, clock,
  budgets — set up once and shared by every scope of the evaluation behind one
  pointer;
- the **static properties** of the expression being evaluated — version, static
  base URI, namespaces, default collation — which `Compiled.Eval` installs from
  the compiled expression by swapping one pointer.

```go
ctx := xpath.NewContext(doc.Root, xpath.Builtins(), func(e *xpath.Env) {
    e.Ctx = reqCtx
    e.Docs = resolver
}).WithStaticBaseURI("file:///srv/docs/")
ctx.Vars = map[string]xdm.Sequence{"n": xdm.One(xdm.NewInteger(3))}

seq, err := xpath.Eval(`$n * 2`, ctx, nil)   // [6]
```

A context is never modified once it is in use: the `With` methods return a
copy. `WithEnv(func(*xpath.Env))` changes a copy of the environment;
`ctx.Env()` reads it and must not be written through.

**Scope** (fields on `Context`):

| Field | Type | What it does |
|---|---|---|
| `Item` | `xdm.Item` | The context item — `.` in an expression. |
| `Position`, `Size` | `int` | `position()` and `last()`. Set by the engine when iterating; set them yourself only when evaluating inside a sequence you are driving. |
| `Vars` | `map[string]xdm.Sequence` | In-scope variables, keyed by Clark name. |
| `Parent` | `*Context` | The enclosing scope, which variable lookups walk. |
| `Funcs` | `FunctionLibrary` | Function resolution. `xpath.Builtins()` is XPath 2.0; XSLT adds its own on top. |
| `Depth` | `int` | Recursion depth, maintained by the engine. |

**Environment** (fields on `xpath.Env`, set through `NewContext`'s configure
functions or `WithEnv`):

| Field | Type | What it does |
|---|---|---|
| `Ctx` | `context.Context` | Cancellation. Set it for untrusted expressions. `context.Background()` by default. |
| `Docs` | `DocumentResolver` | `fn:doc` and `fn:document`. Nil disables them. |
| `Collections` | `CollectionResolver` | Resolves `fn:collection`. Nil disables it. Independent of `Docs`. |
| `Texts` | `TextResolver` | `fn:unparsed-text` and its siblings. Nil disables them. Independent of `Docs`. |
| `Entities` | `xdm.EntityResolver` | External entities in documents `fn:parse-xml` parses. Nil refuses them. |
| `Environment` | `EnvironmentResolver` | `fn:environment-variable`. Nil withholds the process environment. |
| `Modules` | `ModuleResolver` | `fn:load-xquery-module`. Nil reads nothing. |
| `Validator` | `TreeValidator` | `fn:json-to-xml` with `validate=true`. |
| `Now`, `HasNow` | `time.Time`, `bool` | Fixes `fn:current-dateTime`. `HasNow` distinguishes "midnight 1 January year 1" from "not set". |
| `ImplicitTimezone` | `int` | Offset in minutes for values with no timezone. |
| `RegexVersion`, `LibraryVersion` | `Version` | Raise the regular-expression dialect and the function library above the expression's version, without admitting new syntax. |
| `MaxDepth` | `int` | Recursion bound. Zero is `xpath.MaxDepth` (500). |
| `MaxItems` | `int` | Items an evaluation may materialise. Zero is `xpath.MaxItems` (5,000,000); negative is no bound; a nested evaluation adopts the caller's bound and cannot raise it. |
| `MaxDigits` | `int` | Digits of an `xs:integer` or `xs:decimal` a cast or arithmetic may produce. Zero is `xpath.MaxDigits` (10^6), `FOCA0003` or `FOAR0002` past it; negative is no bound for cast expressions, constructors and function conversion only. Every other conversion through `xpath.CastAtomic`/`CastToDerived` (comparison, coercion, a host's own call) is refused past 10^6 digits whatever this says. A function item runs under the calling evaluation's bound. |
| `QualifyVar`, `MissingVar` | funcs | Host hooks for variable references (XSLT packages, XQuery cycles). |
| `MapDuplicateCode` | `string` | Error code for a duplicate key in a map constructor; `XQDY0137` by default. |

The item, byte, entity and result-node **budget counters** belong to the
environment but cannot be set through it: `NewContext` installs fresh ones
after the configure functions run, `WithEnv` keeps the context's own whatever
the function does, and `AdoptBudget` is the only way to share another
evaluation's. A nested evaluation therefore never resets or raises a budget.

**Static properties** (read with methods on `Context`): `Version()`,
`StaticBaseURI()`, `StaticHost()`, `StaticNamespaces()` and `Compat()`.
`Compiled.Eval` installs the compiled expression's own; `WithVersion`,
`WithStaticBaseURI` and `WithStaticHost` set the defaults an expression compiled
without them uses (a one-shot `xpath.Eval` compiles at the context's version).
A host whose expressions all carry one version or static host sets it once on
the context, so evaluating them does not copy the context to install it. This
matters for a host that reuses one context: an expression compiled as XPath 3.1
evaluated against `NewContext`'s 2.0 default copies the 96-byte context on every
call, about a quarter of a simple filter's allocation per node, until the host
calls `ctx = ctx.WithVersion(xpath.XPath31)` once.
`StaticNamespaces()` is installed only for an expression that calls or
references `fn:format-date`, `fn:format-dateTime`, `fn:format-time` or
`fn:function-lookup`; any other expression sees its caller's (nil at the top
level), so a host function must not use it to expand a prefix. `StaticBaseURI` is
what `fn:static-base-uri` returns and what `fn:resolve-uri` resolves against by
default — distinct from a *node's* base URI, which comes from the document.

### fn:collection

`Collections` enables `fn:collection`, and it is a **separate switch from
`Docs`**. Setting one does not set the other: a caller who wants `fn:doc` for
the code lists shipped beside a stylesheet does not thereby want a collection
URI enumerated.

```go
type Codelists struct{ dir string }

func (c Codelists) ResolveCollection(uri, base string) (xdm.Sequence, error) {
    // uri is "" for the default collection — fn:collection() with no
    // argument. Return an error rather than an empty sequence if you have
    // no default.
    files, err := filepath.Glob(filepath.Join(c.dir, uri, "*.xml"))
    if err != nil {
        return nil, err
    }
    var out xdm.Sequence
    for _, f := range files {
        b, err := os.ReadFile(f)
        if err != nil {
            return nil, err
        }
        tree, err := xdm.ParseString(string(b), xdm.ParseOptions{})
        if err != nil {
            return nil, err
        }
        out = append(out, tree.Root)
    }
    return out, nil
}

ctx = ctx.WithEnv(func(e *xpath.Env) { e.Collections = Codelists{dir: "lists"} }) // xpath
opts.Collections = Codelists{dir: "lists"}  // xslt.TransformOptions
```

With none configured, `fn:collection()` raises `FODC0002` rather than
returning an empty sequence — a stylesheet that iterates a collection and
finds nothing cannot tell "no documents" from "collections are switched off",
and silently processing zero documents looks like success. Return an error
from the resolver for the same reason.

Validate the URI inside your resolver. It arrives from the stylesheet, so
treat it as untrusted input: constrain it to a set you control, and do not
join it into a path without checking for traversal.

### fn:unparsed-text

Off by default, and it has a switch of its own: `TransformOptions.Texts` in
`xslt`, `Env.Texts` in `xpath`. Setting the document resolver does not set
it, and that separation is the point. `fn:doc` hands back a parsed XML
document, so a file that is not well-formed discloses nothing; `fn:unparsed-text`
hands back the raw bytes of any file inside the roots.

`xslt.FileResolver` implements it behind `UnparsedText`, off by default and
implied by nothing else. On the command line it is `-allow-unparsed-text`,
reading from the `-allow-dir` roots.

### fn:environment-variable

Off by default, with a switch of its own: `TransformOptions.Environment` in
`xslt`, `Env.Environment` in `xpath`. Nil withholds the process environment
from both `fn:environment-variable($name)` and
`fn:available-environment-variables()`. Setting the document or text resolver
does not set it — those confine reads to a URI space you chose, while this
reads process state no root bounds, and a server's environment routinely holds
credentials.

Withholding is not an error. `fn:environment-variable` returns the empty
sequence and `fn:available-environment-variables` returns the empty sequence,
which is the answer an unset variable and an empty environment give. That is
deliberate and costs no conformance: F&O 3.1 §16.2.1 makes it
implementation-dependent which variables are available, so a withheld variable
is indistinguishable from an unset one by design. The other resource gates
raise instead (`FODC0002`, `FOUT1170`) because there a stylesheet cannot
otherwise tell "no documents" from "switched off"; here the spec has already
said the two are the same thing.

`xpath.EnvironmentResolver` is the interface — a lookup and an enumeration.
It is an interface rather than a bool because the useful grant is *which*
names, not on or off: a stylesheet that needs `REPORT_MODE` should not thereby
see `AWS_SECRET_ACCESS_KEY`.

```go
type environment map[string]string

func (e environment) LookupEnvironment(n string) (string, bool) { v, ok := e[n]; return v, ok }
func (e environment) EnvironmentNames() []string { /* the keys */ }

ctx = ctx.WithEnv(func(e *xpath.Env) { e.Environment = environment{"REPORT_MODE": "summary"} }) // xpath
opts.Environment = environment{"REPORT_MODE": "summary"}  // xslt.TransformOptions
```

`xpath.OSEnvironment{}` is the widest implementation, exposing every variable
the process holds. It is never installed by default and has to be named; reach
for it only where whatever runs is trusted with the process's own secrets.

### fn:load-xquery-module

`TransformOptions.Modules` in `xslt`, `Env.Modules` in `xpath`: an
`xpath.ModuleResolver`, which any `xquery.ModuleResolver` (such as
`xquery.MapModuleResolver`) satisfies. Nil reads nothing and every call is
`FOQM0002`. A query sets it from its own `Options.Modules` and
`Options.ModuleResolver` unless the caller already did. The function needs the
program to import `xquery`; without it the call is `FOQM0006`. Under an XQuery evaluation the compiled
module is cached per evaluation, keyed by base URI and import source, and
distinct calls spend one `MaxModules`/`MaxModuleBytes` budget between them,
and one `MaxSchemaBytes` counter; a failed compile counts toward `MaxModules`,
and a load past it is refused before compiling. An XPath or XSLT host compiles
afresh per call. See
[xquery.md](xquery.md#loading-a-module-at-run-time).

### xslt.FileResolver

`xslt.NewFileResolver(roots...)` is the one confinement every read goes
through — `fn:doc` and `xsl:import`, external entities, `fn:unparsed-text` and
XInclude alike. Its fields are set on the returned value; the constructor takes
only the roots.

| Field | Type | Default | Meaning |
| --- | --- | --- | --- |
| `Roots` | `[]string` | the constructor's arguments | The directories a path may resolve inside. A path escaping all of them is refused, and confinement is enforced at the open by `os.Root`. `NewFileResolver` refuses an empty or whitespace root with an error, and a blank entry set here by hand grants nothing; neither stands for the working directory. |
| `AllowDOCTYPE` | `bool` | refuse | Permits a `DOCTYPE` in the documents this resolver parses. |
| `ExternalEntities` | `bool` | refuse | Permits those documents to read external entities, through this same resolver. Separate from `AllowDOCTYPE`. |
| `UnparsedText` | `bool` | refuse | Permits `fn:unparsed-text` to read through this resolver. |
| `MaxBytes` | `int64` | `DefaultMaxResourceBytes` = 64 MB | Bounds **one file**, whichever way it is asked for. Zero means the default; negative means no limit. A file over the limit is refused, naming it — never truncated. Since v2.2.0 it is also the parser's byte limit for the documents this resolver parses. |
| `MaxNodes` | `int` | `xdm.DefaultMaxNodes` = 10M | Bounds the nodes of one document this resolver parses, as `xdm.ParseOptions.MaxNodes` does. Zero means the default; negative means no limit. Counted over the whole document even when a streamable `xsl:source-document` reads it record by record. |
| `MaxEntityDepth`, `MaxEntityBytes`, `MaxTotalEntityBytes`, `MaxEntities`, `MaxExternalFetches`, `MaxExternalFetchBytes`, `MaxExternalDepth` | as the `xdm.ParseOptions` fields | the `xdm.ParseOptions` defaults | Bound entity expansion and external reads in the documents this resolver parses, with the same zero values as the [`xdm.ParseOptions` fields](#xdmparseoptions) of the same names. They matter only with `AllowDOCTYPE` (the external ones only with `ExternalEntities`). When this resolver is the transform's `Documents` they also bind `fn:parse-xml` and the `stylesheet-text` of a nested `fn:transform`, which is parsed with all of this resolver's settings, `AllowDOCTYPE` included. |

`MaxBytes` is one number rather than one per call path deliberately. The
confinement is a property of the *file*: every root is readable by every path,
so a stylesheet refused a large file through `fn:unparsed-text` would simply
ask for it through `fn:doc`, and two limits would only mean the effective one
is the larger of them. It is set to the same 64 MB as `xdm.DefaultMaxBytes`, so
that a document refused at the read is refused before the bytes are spent and
the parser's identical limit stays the backstop for input arriving another way.

Before v2.2.0 the parser kept its own 64 MB default whatever `MaxBytes` said,
so raising `MaxBytes` did not let a larger document through `fn:doc`; it now
does.

It bounds what `xdm.ParseOptions.MaxBytes` cannot. That limit bounds the
*parse*; the resolver has the whole file in memory before the parser is handed
anything, and `fn:unparsed-text` and XInclude `parse="text"` never reach a
parser at all.

```go
r, err := xslt.NewFileResolver("/srv/xsl")
if err != nil { return err }
r.UnparsedText = true
r.MaxBytes = 4 << 20   // this deployment's files are small
```

### xslt.StreamingDocumentResolver

```go
type StreamingDocumentResolver interface {
    OpenDocument(uri, base string) (rc io.ReadCloser, docURI string, err error)
}
```

An optional interface for the `TransformOptions.Documents` resolver. When the
resolver implements it, a streamable `xsl:source-document` or a streamed
`xsl:merge-source` reads the document from `OpenDocument`'s reader as it parses
it, instead of building the tree `ResolveDocument` returns. A resolver that
does not implement it keeps the tree. `uri` and `base` are `ResolveDocument`'s.

- **`docURI`** is the document's absolute URI: its base URI and document URI,
  and the URI XTDE1500 records as read, as `fn:doc`'s tree's document URI is.
  A document opened with an empty `docURI`, or one that fails to open, is read
  as a tree, so `ResolveDocument` reports the error.
- **Closing.** The reader is closed once read, on an error and on
  cancellation, and when the stream is declined after it was opened.
- **Limits.** The reader is parsed with the zero `xdm.ParseOptions`' limits
  (64 MB, 10M nodes, depth 1,000, no DOCTYPE) and the transform's entity
  allowance, whatever the resolver's own parse allows. A document the stream
  refuses (a DOCTYPE, a limit, a malformed tail) re-runs the instruction on
  the tree, which calls `ResolveDocument`; a cancelled context does not.
- **Stability.** A streamed document is not cached: a later `fn:doc` of the
  same URI asks `ResolveDocument`, and gets other nodes. XSLT 3.0 §18.1.2
  allows it: `xsl:source-document` "offers no guarantee that the resulting
  document will be stable".

`xslt.FileResolver` implements it: `OpenDocument` opens the file confined to
`Roots` by `os.Root`, as `ResolveDocument` does, and reads nothing. Its own
streaming reads with its `MaxBytes`, `MaxNodes` and `AllowDOCTYPE`, and
declines a document its cache already holds, so `fn:doc` stays stable.

```go
type memDocs map[string]string

func (m memDocs) ResolveDocument(uri, base string) (*xdm.Tree, error) {
    return xdm.ParseString(m[uri], xdm.ParseOptions{DocumentURI: "mem:/" + uri})
}

func (m memDocs) OpenDocument(uri, base string) (io.ReadCloser, string, error) {
    return io.NopCloser(strings.NewReader(m[uri])), "mem:/" + uri, nil
}
```

### XInclude

Off unless asked for, and asked for per call rather than per process. XInclude
is not a parsing option: XInclude 1.0 §4 defines it as a transformation from
one infoset to another, so it runs as a pass over an already-parsed tree.

```go
tree, err := xdm.ParseString(src, opts)
if err != nil { return err }
tree, err = xdm.ProcessXInclude(tree, xdm.XIncludeOptions{
    Resolver: resolver, // an *xslt.FileResolver, or your own
    Parse:    opts,     // the included documents get the same limits
    Context:  ctx,      // optional: cancellation, nil for none
})
```

`ProcessXInclude` returns the included document as a new tree, built
top-down as every tree is; the tree it is given is left as it was, and node
identities do not carry over. A parsed tree with no XInclude element has
nothing to replace and is returned as it is.

| `XIncludeOptions` field | Meaning |
|---|---|
| `Resolver` | reads each `href`; nil refuses every inclusion (see below) |
| `Parse` | the `ParseOptions` included XML resources are parsed with; `BaseURI` and `DocumentURI` are set per resource. Its entity limits bind each included document, and `MaxTotalEntityBytes` is charged once for the whole pass |
| `MaxFetches` | resources one pass reads in total. Zero: 200; negative: no limit |
| `MaxDepth` | how deeply inclusions nest. Zero or negative: 40; above 200 reads as 200, since each level recurses in Go once per level and once per element of the included document |
| `Context` | cancellation, checked before each inclusion, before each fetch and every 1024 nodes (`xincludeCheckEvery`) a local xpointer search visits. Once it is done the pass returns an error wrapping `ctx.Err()` and no tree; no `xi:fallback` recovers from it, and the input tree is never modified. Nil means no cancellation |

**The resolver is the whole of the confinement.** `xdm` has no filesystem and
no network; it can read only what a resolver hands it. `xslt.FileResolver`
implements `xdm.IncludeResolver` through the same `resolvePath` that gates
`fn:doc`, `xsl:include` and external entities — a non-file scheme is rejected
before the filesystem is touched, confinement is enforced at the open by
`os.Root`, and a path outside the roots is refused. An inclusion therefore reaches
nothing `fn:doc` could not already reach. A **nil** resolver refuses every
inclusion, which is not the same as doing nothing: the include still fails, so
it still uses its `xi:fallback` or is a fatal error.

Implemented: `parse="xml"` and `parse="text"` (honouring `encoding`), an
absent or empty `href` meaning the including document, `xi:fallback` on any
failure, the `xml:base` fixup of §4.5.5, the `xml:lang` fixup of §4.5.6 (a
top-level included element whose language differs from its include parent's,
case-insensitively, gets `xml:lang`, or `xml:lang=""` when it has none),
recursive inclusion, and loop detection. Neither fixup can be suppressed:
§4.5 makes that a user option a processor *may* offer. For `xpointer`, the two forms XInclude requires — a **shorthand**
pointer (an ID) and the **element()** scheme (a child sequence) — are
supported. `xpointer()`/`xpath()` are not: they are not required by XInclude,
and they would invert this package's dependency on the XPath evaluator.
RFC 5147 text fragments (`line=`, `char=`, `search=`) are **not** implemented
either; they are a DocBook convention layered on `parse="text"`, not part of
XInclude, and an unsupported pointer part falls through by the XPointer
Framework's own rule rather than being an error.

Three resource budgets apply to one pass: at most 200 resources are read in
total (`MaxFetches`), inclusions may nest at most 40 deep (`MaxDepth`), and everything the inclusions copy
in (fetched documents and href-less xpointer selections alike) counts against
`Parse.MaxNodes` (zero: `DefaultMaxNodes`; negative: no bound). All report
`resource limit exceeded`, and none substitutes for the others — a fan-out of a
thousand distinct files repeats nothing and still costs a thousand parses, and
a local xpointer re-including an earlier, already-expanded sibling reads
nothing and nests nothing, so only the node budget stops it.

None is loop detection. An inclusion loop is caught by URI, on the path of
inclusions currently in progress, and reported as `circular xi:include loop`
naming the URI — at depth one for a document that includes itself, rather than
after forty fetches. The path is keyed on the URI the resolver reports, so two
spellings of one file are one entry, and it is popped on the way out, so a
diamond of inclusions is legal. The fetch and depth budgets are not configurable: they bound one
pass of an opt-in transformation, and the switch that decides whether
inclusions happen at all is the resolver the caller supplies.

The `go-xml` command exposes this as `-xinclude`, reading from the
`-allow-dir` roots; its `-timeout` covers the XInclude pass as well as the
transform.

### Regular-expression backreferences

Not configurable, and deliberately so. `fn:matches` resolves a backreference
when every group it names has a **fixed** width, and so does everything before
it (since round SM-b the whole head is checked on the parsed pattern, and a
referenced group may not sit under alternation or repetition; `^` only leads,
`\N*` only trails, and `$` under the `m` flag is refused):

```
matches("aa", "(a)\1")              → true
matches("Mum", "([md])[aeiou]\1", "i") → true
matches("A", "([A-Z])\1*")           → true
```

A group whose width can vary, or a variable-width head, raises `FORX0002`
instead (before round SM-b the second answered false):

```
matches("aa", "(a*)\1")             → FORX0002
matches("aa", "a*(a)\1")            → FORX0002
```

The reason is that Go's `regexp` is RE2, which returns a *single* submatch
assignment — the greedy one. For a fixed-width group that is the only possible
assignment, so comparing the captured text is exact and runs in linear time.
For a variable-width group there are several splits and RE2 reports one, so a
comparison would answer confidently and wrongly: `(a*)` against `"aa"` does
match, by the split `"a"` + `"a"`, but the greedy assignment leaves nothing for
the backreference.

The default refuses rather than guesses: an engine that answers correctly or
says it cannot is safe to point at untrusted patterns, and one that guesses is
not safe at any setting. `xpath.SetBacktrackingRegex(true)` decides the general
case with a backtracking matcher, bounded by a step budget whose exhaustion is
an error rather than a silent "no match". It is off by default — `fn:matches`
takes its pattern from the stylesheet, and `matches($s, $node/@pattern)` takes
one from document data. See
[security.md](security.md#regular-expressions-cannot-backtrack-catastrophically).

Both of the backtracking matcher's bounds can be changed, process-wide like the
switch itself. Each refusal is `XPDY0130` wrapping `xdm.ErrResourceLimit`, and
nothing is cached on either value, so the next match uses the new one.

| Function | Zero | Negative | What it does |
|---|---|---|---|
| `xpath.SetBacktrackBudget(steps int)` | 40,000,000 steps | no step bound | Match steps one call may take: about a fifth of a second on the pathological `(a*)*\1b`. Unbounded is for trusted patterns only: the matcher has no cancellation, so an exponential pattern then runs until it finishes. |
| `xpath.SetBacktrackMaxDepth(depth int)` | 50,000 levels | the default | Matcher levels active at once, which bounds the subject: about 25,000 characters under `.*`, 12,500 under a repeated group. There is no unlimited setting, because each level is Go stack and a stack overflow is fatal. Values over 500,000 are clamped to it; at that ceiling the deepest shapes measured ran within a 256 MB maximum stack and overflowed a 128 MB one, a quarter of Go's default 1 GB at most. A host that lowers `debug.SetMaxStack` keeps this under that maximum / 512 bytes. |

The XML Schema pattern facet has no backreference at all — Appendix F's grammar
has no form for one — so `xsd` rejects them outright under both versions.

---

## dtd.LoadOptions

Passed to `dtd.Load`, which reads a DOCTYPE and, when one is named and a
resolver permits it, the external subset too. `dtd.Parse` takes no options and
fetches nothing; `Load` with the zero value fetches nothing either.

```go
d, err := dtd.Load(tree.DocType, dtd.LoadOptions{
    Resolver: &dtd.FileResolver{Root: "/srv/dtds"},
    BaseURI:  "file:///srv/docs/order.xml",
})
```

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `Resolver` | `Resolver` | none configured | How an external subset's system identifier becomes bytes. Nothing is fetched unless you supply one, and a DOCTYPE naming an external subset is then **refused** with an error wrapping `dtd.ErrNoResolver` — not validated against the internal half. Off by default because a resolver hands control of what this process reads to whoever wrote the DOCTYPE. `FileResolver` reads from one directory; `MapResolver` reads from memory and touches no disk. |
| `BaseURI` | `string` | empty | The URI the DOCTYPE's own system identifier resolves against, normally the document's. A module declared *inside* the external subset resolves against **that subset's** URI instead, per XML 1.0 §4.4.3, which is what makes a modular DTD in a subdirectory find its siblings. |
| `InternalSubsetOnly` | `bool` | off | Validates against the internal subset alone, fetching nothing and without the `ErrNoResolver` refusal. It exists so the pre-external-subset reading is still reachable — but only by asking for it. `DTD.HasExternalSubset` still reports that the result is partial, and `Options.AllowUndeclared` is the companion that makes a partial subset usable. |
| `MaxExternalDocuments` | `int` | `DefaultMaxExternalDocuments` = 64 | How many external resources one load may read — the subset itself and every parameter-entity module it pulls in. Follows `xsd.MaxDocuments` in shape. |
| `MaxExternalBytes` | `int64` | `DefaultMaxExternalBytes` = 4 MB | Total bytes read from external resources. A bound on the whole load rather than on one file, because a hundred 512 KB files is the same exhaustion as one 50 MB file and only a total sees both. |
| `MaxEntityBytes` | `int64` | `DefaultMaxEntityBytes` = 1 MB | Total **expanded** size of parameter entities, **across both subsets**. This is the billion-laughs bound, and the shared counter is the point: a ladder cut in half between the internal and external subsets meets one budget rather than one per subset. What is charged is the size substitution produces, not the `%a8;%a8;…` that produces it. |
| `MaxParameterDepth` | `int` | `DefaultMaxParameterDepth` = 40 | How deep parameter-entity references may nest, a reference inside a replacement text being one level. A cycle is refused by name at any depth, so this bounds only long legitimate chains. |
| `MaxConditionalDepth` | `int` | `DefaultMaxConditionalDepth` = 40 | How deep `INCLUDE` sections may nest (§3.4 sets no limit; DocBook nests three or four). An `IGNORE` section is not expanded and does not count. |

The three byte and document limits follow the house rule — `0` is the default,
`n` is your number, `-1` is no limit. The two depth limits do not, because
substitution recurses in Go and a stack overflow ends the process: zero **or a
negative value** means the default, and a value above 1000 is clamped to 1000.
Exceeding any of them raises an error wrapping `xdm.ErrResourceLimit`, and
there is no path on which a subset that could not be read or could not be
bounded becomes an empty one that the document then validates cleanly
against.

`FileResolver` has one field of its own, `MaxBytes` (zero means
`DefaultMaxResolverBytes` = 4 MB, negative means no limit), bounding what a
single call puts in memory. `Root` is not optional in practice: an empty one
means the process's working directory, which is almost never what you want for
a document that arrived over the wire.

---

## dtd.Options

Passed to `dtd.Validate`.

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `MaxErrors` | `int` | `DefaultMaxErrors` = 100 | Stops after this many failures; negative means no limit. Since round SM the walk itself stops there, not only the report. |
| `AllowUndeclared` | `bool` | off | Skips elements and attributes the DTD does not declare, for a DTD known to be partial. |
| `MaxContentModelPositions` | `int` | 8192 (`xsd.DefaultMaxContentModelPositions`) | Positions one element content model may compile to. |
| `MaxContentModelEdges` | `int` | 1<<20 | Follow entries one content model may store: a repeated choice of n costs about 2n, a dense `(a?,a?,…)` about n²/2, so the default refuses the dense form at about 1450 positions. Since round SM one call holds one compiled element-only model at a time (they are matched per declaration after the walk), so this and `MaxContentModelPositions` also bound what one `Validate` holds. |
| `MaxMatchStates` | `int` | 4096 (`xsd.DefaultMaxMatchStates`) | Simultaneous automaton states while matching one element's children. |

The three content-model limits follow the house rule (`-1` is no limit) and
bound what one declaration can cost; `dtd.Validate` hands them to
`xsd.NewSequenceMatcherWith` as an `xsd.SequenceMatcherOptions` with fields
`MaxPositions`, `MaxEdges` and `MaxMatchStates`, which a caller compiling a
bare particle can use directly. A model over the first two is reported as a
validity error on every element that uses it; an element needing more states
than `MaxMatchStates` is reported as not matching. Raise them only for a DTD
you trust: the dense form costs memory quadratic in its length. Lowering them
can turn a valid document into a reported failure.

---

## relaxng.Options

Passed to `relaxng.CompileWithOptions` and `relaxng.CompileCompact`;
`relaxng.Compile` is the zero value. Every limit applies to the whole
compilation, `<externalRef>` and nested `<grammar>` compilations included.

| Field | Type | Zero value | What it does |
|---|---|---|---|
| `Resolver` | `Resolver` | refuse | Supplies the documents `<externalRef>` and `<include>` name; nil refuses both. |
| `BaseURI` | `string` | empty | Where the schema was read from; relative hrefs resolve against it. |
| `MaxIncludeDepth` | `int` | `DefaultMaxIncludeDepth` = 40 | How deeply includes and externalRefs may nest. A cycle is refused by href at any depth. |
| `MaxSchemaFetches` | `int` | `DefaultMaxSchemaFetches` = 10,000 | Fetches per compilation, counted over every route: a diamond fetched twice counts twice, which is what bounds F^depth fan-out. |
| `MaxFetchedNodes` | `int` | `xdm.DefaultMaxNodes` | Nodes of every fetched document together, since each stays reachable until the compile ends. |
| `MaxFetchedBytes` | `int64` | `xdm.DefaultMaxBytes` | Text and attribute bytes of every fetched document together. |
| `MaxRefExpansions` | `int` | `DefaultMaxRefExpansions` = 200,000 | `<ref>` expansions per grammar compilation (each definition is compiled once, so DocBook 5.2 needs about 1,900); an externalRef's grammar counts afresh. |

`MaxSchemaFetches`, `MaxFetchedNodes`, `MaxFetchedBytes` and
`MaxRefExpansions` follow the house rule (`-1` is no limit). `MaxIncludeDepth`
does not: each level is a Go recursion through a fetch, a parse and a compile,
so zero or a negative value means the default and a value above 1000 is
clamped to 1000. Exceeding a fetch limit raises an error wrapping
`xdm.ErrResourceLimit`; the include depth and expansion refusals say
"resource limit exceeded" or name the count. Validation has its own limits,
`ValidateOptions.MaxDepth` and `MaxPatternSize`.

---

## xquery.Options

The zero value is the specification's defaults, so `xquery.Options{}` is a
conformant starting point. Every field is the caller's way of saying what the
query's prolog could have said itself — and if the prolog *does* say it, the
prolog wins.

```go
q, err := xquery.Compile(`<a>{ 1 + 2 }</a>`, xquery.Options{})
seq, err := q.Eval(xpath.NewContext(nil, xpath.Builtins()))
```

| Field | Type | Prolog equivalent | What it does |
|---|---|---|---|
| `BaseURI` | `string` | `declare base-uri` | Stamped on constructed elements; what a relative reference resolves against. |
| `BoundarySpace` | `BoundarySpace` | `declare boundary-space` | `StripSpace` (zero) discards whitespace that only separates markup; `PreserveSpace` keeps it. |
| `Construction` | `Construction` | `declare construction` | `PreserveTypes` (zero) keeps a copied node's type annotation; `StripTypes` replaces it with `xs:untyped`. |
| `DefaultElementNamespace` | `string` | `declare default element namespace` | Applied to an unprefixed *element* name. Never to an attribute name. |
| `Namespaces` | `map[string]string` | `declare namespace` | Extra prefix bindings. |
| `Modules` | `[]Module` | *(the module store)* | Library modules `import module` may find, registered by target namespace with their source. Consulted before `ModuleResolver`, and reads nothing. |
| `ModuleResolver` | `ModuleResolver` | *(none)* | Locates a module `Modules` does not have. **Nil by default: with no resolver an `at` location is never opened** and an import that cannot be answered is `XQST0059`. |
| `MaxModules` | `int` | *(none)* | Modules one compilation may load, transitively. Zero means `DefaultMaxModules` (512). Exceeding it fails the compilation with `xdm.ErrResourceLimit`. |
| `MaxModuleBytes` | `int64` | *(none)* | Total module source one compilation may read, cumulatively. Zero means `DefaultMaxModuleBytes` (16 MB). Exceeding it fails the compilation with `xdm.ErrResourceLimit`. |
| `Schemas` | `[]Schema` | *(the schema store)* | Schemas `import schema` may find, registered by target namespace with their source or their assembled `*xsd.Schema` components. Consulted before `SchemaResolver`, and reads nothing. |
| `SchemaResolver` | `xsd.Resolver` | *(none)* | Locates a schema `Schemas` does not have. **Nil by default: with no resolver an `at` location is never opened** and an import that cannot be answered is `XQST0059`. The same resolver is handed to `xsd` for the imported schema's own `xs:include` and `xs:import`. |
| `SchemaParseOptions` | `xdm.ParseOptions` | refuses a DOCTYPE | Parser options for every schema document `import schema` reads, from the store's source text or a resolver, and for its includes and imports; shared by library modules and `fn:load-xquery-module`. A document a `CatalogResolver` answers from its own table may carry a DOCTYPE regardless. |
| `MaxSchemaBytes` | `int64` | *(none)* | Total schema source one compilation may read, cumulatively across every import, every document its `xs:include`/`xs:import`/`xs:redefine` closure reaches, and every library module. Zero means `DefaultMaxSchemaBytes` (16 MB). Exceeding it fails the compilation with `xdm.ErrResourceLimit`. |

Nine prefixes are bound before `Namespaces` is consulted and never need to be
listed: `xml`, `xs`, `xsi`, `fn`, `local`, `math`, `map` and `array` from
§4.1, plus `err` from §3.16, which is what makes `catch err:FODC0002` work
with no declaration of its own.

`BoundarySpace` is the default most likely to surprise. Whitespace between
markup is **stripped**, so `<a>  <b/>  </a>` constructs `<a><b/></a>`.

A query is *code*, not data. The sandbox is the same as everywhere else in
this library — `fn:doc`, `fn:collection` and `fn:unparsed-text` all refuse
without a resolver, and so does `import module` — but an untrusted query can
still spend arbitrary CPU and memory, so bound it with `Env.Ctx` and a timeout
the way [server.md](server.md) does for stylesheets.

`import module` and `import schema` follow that rule exactly.
`ModuleResolver` and `SchemaResolver` are nil in the zero value, so an `at`
location is **never opened** and a query cannot read a file by naming one;
`Modules`, `MapModuleResolver` and `Schemas` supply what an import needs from
memory without reading anything. See [security.md](security.md) for why the
bounds refuse the compilation rather than compiling against the modules — or
the half of a schema — that fitted.

See [xquery.md](xquery.md) for the guide.

---

## c14n.Options and c14n.MaxDepth

The one option struct with no usable zero value: `Algorithm` is required, and
`c14n.Options{}` fails with `ErrNoAlgorithm`. Every specification that uses
canonicalization names its algorithm, so the choice is always the caller's.

```go
out, err := c14n.Bytes(elem, c14n.Options{
	Algorithm:                  c14n.Exclusive10,
	InclusiveNamespacePrefixes: c14n.ParsePrefixList("#default xsi"),
})
```

| Field | Type | What it does |
|---|---|---|
| `Algorithm` | `c14n.Algorithm` | **Required.** One of the six W3C URIs, as constants (`Inclusive10`, `Exclusive10`, `Inclusive11`, each with a `WithComments` twin). A value read from a `ds:CanonicalizationMethod` passes through unchanged; anything else is `ErrUnsupportedAlgorithm`. |
| `InclusiveNamespacePrefixes` | `[]string` | The Exclusive C14N `PrefixList`: prefixes to render even where not visibly used. `""` is the default namespace (`#default` on the wire; `ParsePrefixList` maps it). Ignored by the inclusive algorithms, so a caller forwarding a transform's parameters need not branch. |

`c14n.MaxDepth` is the package's one limit, a package variable rather than a
field. It bounds element nesting below the node canonicalization starts from;
deeper input fails with `c14n.ErrDepthExceeded`. The default is
`c14n.DefaultMaxDepth` (500), and zero or negative means that default, as it
does for `xdm.ParseOptions.MaxDepth`. There is no unlimited setting — the walk
recurses — so raise it with a number, before canonicalizing and not
concurrently with a canonicalization. The parser's own `MaxDepth` applies
first.

An XPath node set takes a context: `c14n.FromXPathContext(ctx, doc, expr, ns)`
and `c14n.FromXPathFilterContext(ctx, doc, filter, ns)` stop when `ctx` is
done, and a filter's per-node evaluations spend one shared `xpath.MaxItems` and
`xpath.MaxBytes` budget. `FromXPath` and `FromXPathFilter` are these with
`context.Background()`; use the context forms for a filter that arrives in a
signature. `c14n.FromXPathFilterHere(ctx, doc, here, filter, ns)` and
`c14n.FromXPathHere(ctx, doc, here, expr, ns)` also bind XML-DSig's `here()` to
`here`, the node bearing the expression (a text node maps to its parent
element; a node outside `doc` is refused); a nil `here` makes them the context
forms.

See [c14n.md](c14n.md) for the guide.

---

## Putting it together: a validating service

Everything a server handling untrusted uploads should set.

```go
// Once, at startup. Compilation is the expensive step.
schema, err := xsd.LoadFile("schemas/main.xsd", xsd.Options{
    Version:      xsd.Version11,
    Resolver:     &xsd.FileResolver{Root: "schemas"},
    ParseOptions: xdm.ParseOptions{AllowDOCTYPE: true}, // trusted, ours
})
if err != nil {
    log.Fatal(err)
}

// Per request. The *Schema is safe to share across goroutines.
func handle(w http.ResponseWriter, r *http.Request) {
    ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
    defer cancel()

    // Belt and braces: MaxBytes bounds the parse, MaxBytesReader bounds
    // the read, and one of them will fire before the other wastes work.
    body := http.MaxBytesReader(w, r.Body, 4<<20)

    tree, err := xdm.Parse(body, xdm.ParseOptions{
        MaxBytes:       4 << 20,
        MaxNodes:       200_000,
        MaxDepth:       200,
        TrackPositions: true,   // so errors name a line
        // AllowDOCTYPE stays off: this document is not ours.
    })
    if err != nil {
        http.Error(w, err.Error(), http.StatusBadRequest)
        return
    }

    if err := schema.Validate(tree.Root, xsd.ValidateOptions{
        MaxErrors: 25,
    }); err != nil {
        http.Error(w, err.Error(), http.StatusUnprocessableEntity)
        return
    }
    _ = ctx
    w.WriteHeader(http.StatusNoContent)
}
```

[server.md](server.md) develops this into a complete service with
hot-reloading rule sets. [security.md](security.md) explains what each of these
settings defends against, and the two things this checklist cannot do for you.
