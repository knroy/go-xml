// Command go-xml applies an XSLT 2.0 stylesheet to XML documents.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strings"
	"sync"
	"time"

	"github.com/knroy/go-xml/v2/xdm"
	"github.com/knroy/go-xml/v2/xpath"
	"github.com/knroy/go-xml/v2/xsd"
	"github.com/knroy/go-xml/v2/xslt"
)

func main() {
	lowerGC()
	// "validate" and "xquery" are subcommands; everything else keeps the original
	// invocation, so a command line that worked before still works.
	if len(os.Args) > 1 && (os.Args[1] == "validate" || os.Args[1] == "xquery") {
		sub := runValidate
		if os.Args[1] == "xquery" {
			sub = runXQuery
		}
		if err := sub(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "go-xml:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "go-xml:", err)
		os.Exit(1)
	}
}

// cliGCPercent is the GOGC the command runs with when the environment sets
// none. A run is a parse and a compile that only grow the heap, then one
// transform, query or validation, and at the default of 100 the collector
// spent half the CPU of a cold run re-marking a heap that was all live:
// 200 cut CPU by a quarter to a third on CEN, DocBook and XMark q1, at the
// cost of peak RSS (DocBook chapter.003 114 -> 161 MB). It is set here and
// never in the library, whose callers own their process's GC policy.
const cliGCPercent = 200

// cliGCBigHeap is the live heap, in bytes, past which the command drops to
// GOGC=100. At 200 the heap may reach three times what is live, and past this
// size that is what costs: peak RSS on DocBook table-cals.049 was 1,160 MB at
// 200 and 789 MB at 100, and on a 100 MB identity transform 1,840-1,956 MB
// against 1,360-1,400, for the same wall time and 5-10% more CPU. Below it a
// small heap is cheap to hold and the extra CPU is what 200 saves. The size of
// the input is no guide -- DocBook's is small -- so it is the live heap that
// is read.
const cliGCBigHeap = 128 << 20

// lowerGC applies cliGCPercent unless GOGC is set, so a user who tunes the
// collector keeps their setting, and watches the live heap to relax it.
func lowerGC() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(cliGCPercent)
		watchLiveHeap.Do(armGCSentinel)
	}
}

var watchLiveHeap sync.Once

type gcSentinel struct{ _ [16]byte }

// armGCSentinel runs relaxGC after each collection until it has acted. A
// finalizer on an unreachable object runs once the cycle that found it has
// marked, so the live-heap metric it reads is that cycle's.
func armGCSentinel() {
	runtime.SetFinalizer(new(gcSentinel), func(*gcSentinel) {
		s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		metrics.Read(s)
		if s[0].Value.Kind() == metrics.KindUint64 && relaxGC(s[0].Value.Uint64()) {
			return
		}
		armGCSentinel()
	})
}

// relaxGC drops to GOGC=100 when live bytes are past cliGCBigHeap, and
// reports whether it did.
func relaxGC(live uint64) bool {
	if live <= cliGCBigHeap {
		return false
	}
	debug.SetGCPercent(100)
	return true
}

// paramFlag collects repeated -p name=value flags.
type paramFlag map[string]string

func (p paramFlag) String() string { return "" }

func (p paramFlag) Set(v string) error {
	name, val, ok := strings.Cut(v, "=")
	if !ok {
		return fmt.Errorf("expected name=value, got %q", v)
	}
	p[name] = val
	return nil
}

// registerAllowDir declares -allow-dir on fs and returns its target.
//
// It is a function rather than an inline flag.String call so that the help
// text has exactly one source: TestAllowDirHelpMatchesRoots reads the sentence
// from here and checks it against what readableRoots actually grants. A copy
// of the wording in the test would let the two drift, which is the defect the
// test exists to prevent.
func registerAllowDir(fs *flag.FlagSet) *string {
	return fs.String("allow-dir", "",
		"comma-separated roots that xsl:include, xsl:import, "+
			"xsl:import-schema, fn:doc, fn:document and fn:load-xquery-module "+
			"may read, each covering its "+
			"subdirectories to any "+
			"depth. The stylesheet's own directory is always one of them, "+
			"flag or no flag, since a stylesheet that cannot read the "+
			"modules beside it is useless; empty adds nothing further. It "+
			"says where, not what: reading raw text, an external entity or "+
			"an xi:include also needs the flag for that")
}

// readableRoots is the complete list of directories the stylesheet resolver
// may read: the stylesheet's own directory, then whatever -allow-dir named.
//
// The stylesheet's own directory is always readable, since a stylesheet that
// includes a sibling module is the normal case; anything beyond that must be
// named explicitly.
//
// Note what this grants: the directory is one root list shared by xsl:include
// and by doc()/document(), so a stylesheet can also *read* any file sitting
// beside it, not only include one. That is wider than -allow-dir alone
// suggests, and it matters when the stylesheet lives in a directory holding
// anything the caller would not hand over — put the stylesheet somewhere of
// its own if that is a concern. Containment is still enforced: nothing outside
// these roots is reachable, symlinks are resolved before the check, and the
// roots are the only paths the resolver will open.
//
// The -allow-dir help text states this grant, and TestAllowDirHelpMatchesRoots
// pins the two together so neither can drift from the other.
func readableRoots(sheetPath, allowDirs string) []string {
	var roots []string
	if dir := filepath.Dir(sheetPath); dir != "" {
		roots = append(roots, dir)
	}
	// An empty segment (a trailing or doubled comma, an unset variable) names
	// no directory, and must not reach filepath.Abs, which would turn it into
	// the working directory.
	for _, d := range strings.Split(allowDirs, ",") {
		if strings.TrimSpace(d) != "" {
			roots = append(roots, d)
		}
	}
	return roots
}

func run() error {
	var (
		sheetPath    = flag.String("xsl", "", "stylesheet to apply (required)")
		outPath      = flag.String("o", "", "write output to this file instead of stdout")
		allowDirs    = registerAllowDir(flag.CommandLine)
		catalog      = registerCatalog(flag.CommandLine)
		allowDoctype = flag.Bool("allow-doctype", false,
			"permit a DOCTYPE in the source document and expand the entities it "+
				"declares internally; external entities still require "+
				"-allow-external-entities")
		allowExternalEnts = flag.Bool("allow-external-entities", false,
			"let the source document read entities declared SYSTEM or PUBLIC, and "+
				"an external DTD subset, from the -allow-dir roots (this is the "+
				"XXE surface; it also requires -allow-doctype)")
		allowUnparsedText = flag.Bool("allow-unparsed-text", false,
			"let fn:unparsed-text read files from the -allow-dir roots as raw text")
		xinclude = flag.Bool("xinclude", false,
			"process xi:include elements in the source document, reading the "+
				"included resources from the -allow-dir roots")
		xpathVersion = flag.String("xpath-version", "",
			"XPath version for the stylesheet's expressions: 2.0, 3.0 or 3.1. "+
				"Empty derives it from the stylesheet's own version attribute, "+
				"which is what conformance requires; setting it overrides the "+
				"stylesheet in either direction")

		backtrackRegex = flag.Bool("backtracking-regex", false,
			"evaluate regular expressions whose backreferences the default "+
				"engine cannot decide, using a backtracking matcher that has no "+
				"linear-time guarantee; bounded by a step budget, but enable it "+
				"only for patterns you trust, since a pattern taken from "+
				"document data can be made expensive on purpose")
		timeout = flag.Duration("timeout", 60*time.Second, "abort a transform after this long")
		initial = flag.String("initial-template", "",
			"start at this named template instead of applying templates to a "+
				"source document; no input document is then needed")
		mode            = flag.String("mode", "", "initial mode for apply-templates")
		showMsgs        = flag.Bool("messages", false, "print xsl:message output to stderr")
		compatDropAttrs = flag.Bool("compat-drop-attributes-on-document", false,
			"discard an attribute that reaches the content of a document node "+
				"instead of raising XTDE0420; the specified behaviour is the "+
				"error, and this matches Saxon instead, which stylesheets such "+
				"as DocBook xslTNG are written against")
		tzMin = flag.Int("timezone", 0,
			"implicit timezone in minutes east of UTC, for dates that carry none")
		nowStr = flag.String("now", "",
			"fix fn:current-dateTime to this xs:dateTime, making the run reproducible")
		trackPos = flag.Bool("track-positions", false,
			"record source line and column for each element, readable from a "+
				"stylesheet as gx:line-number() and gx:column-number() in the "+
				"namespace https://github.com/knroy/go-xml")

		resultDir = flag.String("result-dir", "",
			"write xsl:result-document outputs with an href into this directory; "+
				"without it a stylesheet that produces such results is an error. "+
				"An xsl:result-document with no href names no file and goes to "+
				"the principal output, needing no flag")

		maxDepth = flag.Int("max-depth", 0,
			"bound template recursion; 0 uses the default, negative removes the "+
				"bound (the default guards against a stylesheet that recurses "+
				"without a base case)")
		maxItems = flag.Int("max-items", 0, maxItemsUsage)
		maxBytes = flag.Int64("max-bytes", 0, maxBytesUsage)
		maxNodes = flag.Int("max-nodes", 0,
			"bound the nodes of the input document; 0 uses the default "+
				"(10,000,000), negative removes the bound. A streamed input "+
				"is held to it too, though its nodes are not all held at once")

		validate = flag.String("validate", "",
			"validate each source document against the schema the stylesheet "+
				"imports with xsl:import-schema, before the transform: strict "+
				"requires the document element to be declared, lax checks it "+
				"only if it is. Validated nodes carry their schema types, so "+
				"they atomise to typed values. Empty does not validate")

		keepGoing = flag.Bool("keep-going", false,
			"with several inputs, report failures and continue instead of stopping")
		params = paramFlag{}
	)
	flag.Var(params, "p", "stylesheet parameter, name=value or {uri}name=value "+
		"(repeatable). Sets a static or a non-static xsl:param; the value "+
		"is supplied as xs:untypedAtomic and converted to the parameter's "+
		"declared type")

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr,
			"usage: go-xml -xsl STYLESHEET [flags] INPUT.xml [INPUT.xml ...]\n"+
				"       go-xml -xsl STYLESHEET -initial-template NAME [flags]\n"+
				"       go-xml validate -xsd SCHEMA.xsd [flags] INPUT.xml ...\n"+
				"       go-xml validate -rng SCHEMA.rng|SCHEMA.rnc [flags] INPUT.xml ...\n"+
				"       go-xml xquery -q QUERY.xq [flags] [INPUT.xml]\n\n")
		flag.PrintDefaults()
		fmt.Fprintf(os.Stderr, `
Security defaults: xsl:include, xsl:import, xsl:import-schema, fn:doc and
fn:document read only the stylesheet's own directory, plus whatever -allow-dir
names. The stylesheet's
directory is granted unconditionally because a stylesheet that cannot read the
modules beside it is useless -- but it is one root list shared by every reader,
so a file merely sitting beside the stylesheet can also be read by doc(). Give
the stylesheet a directory of its own if that matters. A DOCTYPE in
the source document is rejected unless -allow-doctype is given, and even then
only its internal declarations are expanded: reading an external entity, an
external DTD subset, or a file through fn:unparsed-text each needs its own
flag as well. Every one of those reads is confined to the -allow-dir roots,
with symlinks resolved before the check.

Exit status: 0 if every input transformed, 1 otherwise.
`)
	}
	flag.Parse()

	if *sheetPath == "" {
		flag.Usage()
		return fmt.Errorf("-xsl is required")
	}
	inputs := flag.Args()
	// A transform that starts at a named template needs no source document:
	// there is no context node to apply templates to, and the stylesheet
	// generates its own content. XSLT 2.0 section 2.3 makes the source
	// optional in exactly that case. Requiring a document anyway forced the
	// caller to invent one that would never be read.
	//
	// With no -initial-template and no input either, the stylesheet may still
	// declare an xsl:initial-template, which Transform honours as the default
	// entry point. Deciding that here would need the CLI to see inside the
	// compiled stylesheet, so the empty batch is passed through and Transform
	// reports it if there is no such template.
	sourceless := len(inputs) == 0
	if len(inputs) > 1 && *outPath != "" {
		return fmt.Errorf("-o cannot be used with more than one input")
	}
	if sourceless && *mode != "" {
		return fmt.Errorf(
			"-mode selects the mode for apply-templates over a source document, " +
				"so it needs an input document")
	}

	resolver, err := xslt.NewFileResolver(readableRoots(*sheetPath, *allowDirs)...)
	if err != nil {
		return err
	}
	// Both are off unless asked for, and both read only inside the roots
	// above: the resolver rejects a non-file scheme before touching the
	// filesystem and resolves symlinks before checking containment.
	resolver.ExternalEntities = *allowExternalEnts
	resolver.UnparsedText = *allowUnparsedText
	// An external entity is read while the *document* is parsed, so admitting
	// one without admitting a DOCTYPE would leave the flag with nothing to
	// act on. Saying so is better than silently ignoring it.
	if *allowExternalEnts && !*allowDoctype {
		return fmt.Errorf(
			"-allow-external-entities needs -allow-doctype: external entities are " +
				"declared in a DOCTYPE, which is refused without it")
	}

	// Process-wide rather than per-transform, because the regex functions are
	// registered once and the compiled-pattern cache is shared. The cache is
	// keyed on the setting, so this cannot serve a stale compilation.
	xpath.SetBacktrackingRegex(*backtrackRegex)

	schemas, err := schemaCatalog(*catalog, schemaFiles{resolver})
	if err != nil {
		return err
	}
	// Parameters arrive as strings and are supplied as xs:untypedAtomic, which
	// the function conversion rules cast to the type a parameter declares:
	// -p n=5 reaches an as="xs:integer" parameter as an integer. The same
	// values go to the static phase and to the transform, since a command
	// line cannot know which kind of xsl:param a name belongs to; each phase
	// ignores a name the other owns.
	tparams := map[string]xdm.Sequence{}
	for k, v := range params {
		tparams[k] = xdm.One(xdm.NewUntypedAtomic(v))
	}

	sheet, err := compileStylesheet(*sheetPath, resolver, schemas, *xpathVersion,
		tparams, xslt.Compatibility{
			DropAttributesOnDocumentNode: *compatDropAttrs,
		})
	if err != nil {
		return err
	}
	switch *validate {
	case "", "strict", "lax":
	default:
		return fmt.Errorf("-validate %q: expected strict or lax", *validate)
	}
	if *validate != "" && sheet.Schema() == nil {
		return fmt.Errorf("-validate needs a schema, and the stylesheet " +
			"imports none with xsl:import-schema")
	}

	// A fixed clock makes a run reproducible, which is what a golden-file
	// comparison needs; without it fn:current-dateTime follows wall time.
	var now time.Time
	if *nowStr != "" {
		var err error
		if now, err = time.Parse(time.RFC3339, *nowStr); err != nil {
			return fmt.Errorf("-now %q: expected an xs:dateTime such as "+
				"2024-01-15T09:00:00Z: %w", *nowStr, err)
		}
	}

	cfg := transformCfg{
		resolver:     resolver,
		params:       tparams,
		timeout:      *timeout,
		initial:      *initial,
		mode:         *mode,
		showMessages: *showMsgs,
		allowDoctype: *allowDoctype,
		timezone:     *tzMin,
		now:          now,
		multiple:     len(inputs) > 1,
		resultDir:    *resultDir,
		trackPos:     *trackPos,
		externalEnts: *allowExternalEnts,
		xinclude:     *xinclude,
		maxDepth:     *maxDepth,
		maxItems:     *maxItems,
		maxBytes:     *maxBytes,
		maxNodes:     *maxNodes,
		validate:     *validate,

		baseOutputURI: baseOutputURI(*outPath, *resultDir),
	}

	// A batch is processed to the end by default only when asked: stopping at
	// the first failure is right for a one-off, but a validator run over a
	// directory should report every document rather than hide the rest behind
	// the first bad one.
	// A sourceless run is one transform with no input document, so the batch
	// loop is given a single empty name rather than being special-cased.
	if sourceless {
		inputs = []string{""}
	}
	var failed int
	for _, in := range inputs {
		err := transformOne(sheet, in, *outPath, cfg)
		if err == nil {
			continue
		}
		if !*keepGoing {
			if in == "" {
				return err
			}
			return fmt.Errorf("%s: %w", in, err)
		}
		if in == "" {
			fmt.Fprintf(os.Stderr, "go-xml: %v\n", err)
		} else {
			fmt.Fprintf(os.Stderr, "go-xml: %s: %v\n", in, err)
		}
		failed++
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d input(s) failed", failed, len(inputs))
	}
	return nil
}

func compileStylesheet(path string, resolver *xslt.FileResolver, schemas xsd.Resolver,
	xpathVersion string, static map[string]xdm.Sequence,
	compat xslt.Compatibility) (*xslt.Stylesheet, error) {
	// Parsed from the file as it is read, rather than read whole and copied
	// to a string: the two copies were live together through the parse.
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	abs := realFileURI(path)
	tree, err := xdm.Parse(f, xdm.ParseOptions{BaseURI: abs})
	if err != nil {
		return nil, fmt.Errorf("parsing stylesheet: %w", err)
	}
	v, err := parseXPathVersion(xpathVersion)
	if err != nil {
		return nil, err
	}
	sheet, err := xslt.Compile(tree.Root, xslt.CompileOptions{
		Resolver:       resolver,
		SchemaResolver: schemas,
		BaseURI:        abs,
		XPathVersion:   v,
		Compat:         compat,
		StaticParams:   static,
	})
	if err != nil {
		return nil, fmt.Errorf("compiling stylesheet: %w", err)
	}
	return sheet, nil
}

// validateSource assesses a source document against the stylesheet's imported
// schema and returns its typed copy, which is what makes a validated <price>
// atomise to an xs:decimal rather than to xs:untypedAtomic: the document
// itself is only read, and the stylesheet would see it untyped.
// Lax assessment skips a document element the schema does not declare, as
// validation="lax" does in a stylesheet, and returns doc as it is.
func validateSource(schema *xsd.Schema, doc *xdm.Node, mode string) (*xdm.Node, error) {
	if mode == "strict" {
		return schema.ValidateCopy(doc, xsd.ValidateOptions{})
	}
	for c := range doc.Children() {
		if c.Kind() == xdm.KindElement {
			typed, err := schema.ValidateElementLaxCopy(c, xsd.ValidateOptions{})
			if err != nil {
				return nil, err
			}
			return typed.Parent(), nil
		}
	}
	return doc, nil
}

// The usage strings of the two limit flags the transform and the xquery
// subcommand share.
const (
	maxItemsUsage = "bound the items an evaluation may materialise; 0 uses the " +
		"default (5,000,000), negative removes the bound (the default guards " +
		"against a runaway expression exhausting memory)"
	maxBytesUsage = "bound the size of the input document in bytes; 0 uses the " +
		"default (64 MB), negative removes the bound"
)

type transformCfg struct {
	resolver     *xslt.FileResolver
	params       map[string]xdm.Sequence
	timeout      time.Duration
	initial      string
	mode         string
	showMessages bool
	allowDoctype bool
	timezone     int
	now          time.Time
	multiple     bool
	resultDir    string
	trackPos     bool
	externalEnts bool
	xinclude     bool
	maxDepth     int
	maxItems     int
	maxBytes     int64
	maxNodes     int
	validate     string
	// baseOutputURI is where this run's output is actually going, as a URI.
	// Unlike the library, the CLI knows that destination, so it supplies one
	// rather than leaving fn:current-output-uri absent everywhere.
	baseOutputURI string
}

func transformOne(sheet *xslt.Stylesheet, inPath, outPath string, cfg transformCfg) error {
	// An empty path is a transform with no source document, which is how a
	// run that starts at a named template is expressed. Transform takes a nil
	// source for exactly that case, so the parse is simply skipped.
	//
	// The -timeout context starts here, before the parse, so that it covers
	// the XInclude pass as well as the transform.
	ctx, cancel := context.WithTimeout(context.Background(), cfg.timeout)
	defer cancel()
	opts := xslt.TransformOptions{
		Params:           cfg.params,
		Documents:        cfg.resolver,
		InitialTemplate:  cfg.initial,
		InitialMode:      cfg.mode,
		ImplicitTimezone: cfg.timezone,
		Now:              cfg.now,
		MaxDepth:         cfg.maxDepth,
		MaxItems:         cfg.maxItems,
		// Texts is the same resolver, which refuses every read unless
		// -allow-unparsed-text turned it on. Passing it unconditionally keeps
		// the gate in one place rather than two.
		Texts: cfg.resolver,
		// fn:load-xquery-module reads modules through the same confined
		// resolver, as "import module" does in the xquery subcommand.
		Modules: moduleFiles{cfg.resolver},
		// Section 19.1 leaves the base output URI implementation-defined, and
		// notes that it "will often be convenient" for it to be "the same as
		// the location to which the principal result document is serialized".
		// The library defaults to none because it never writes files; the CLI
		// does know where the output goes, so it says so.
		BaseOutputURI: cfg.baseOutputURI,
	}
	// -validate is the library's source validation, so that a streamed
	// input is validated as it is read rather than built as a tree first.
	switch cfg.validate {
	case "strict":
		opts.SourceValidation = xslt.SourceStrict
	case "lax":
		opts.SourceValidation = xslt.SourceLax
	}

	label := ""
	if outPath == "" && cfg.multiple {
		// With several inputs going to stdout, label each result so the
		// output is not an undifferentiated run of documents.
		label = fmt.Sprintf("<!-- %s -->\n", inPath)
	}
	out, err := openPrincipal(outPath, label)
	if err != nil {
		return err
	}
	if err := transformTo(ctx, sheet, inPath, cfg, opts, out); err != nil {
		out.abort()
		return err
	}
	return out.commit()
}

// transformTo runs the transform with its principal result written to out
// as it is produced, then writes what follows it: the href-less result
// documents, and the -result-dir ones.
func transformTo(ctx context.Context, sheet *xslt.Stylesheet, inPath string,
	cfg transformCfg, opts xslt.TransformOptions, out *principalOutput) error {
	opts.Output = out
	var res *xslt.Result
	if inPath == "" {
		var err error
		if res, err = sheet.Transform(ctx, nil, opts); err != nil {
			return err
		}
	} else {
		// Read from the file as it is parsed, as the stylesheet is (see
		// compileStylesheet).
		f, err := os.Open(inPath)
		if err != nil {
			return err
		}
		defer f.Close()
		abs := realFileURI(inPath)
		popts := xdm.ParseOptions{
			BaseURI: abs,
			// The document URI is what fn:document-uri returns, and it is a
			// separate property from the base URI: a base URI is inherited
			// and can be overridden by xml:base, while the document URI names
			// where this document came from and nothing below it changes.
			DocumentURI:    abs,
			AllowDOCTYPE:   cfg.allowDoctype,
			TrackPositions: cfg.trackPos,
			MaxBytes:       cfg.maxBytes,
			MaxNodes:       cfg.maxNodes,
		}
		if cfg.externalEnts {
			popts.ExternalEntities = cfg.resolver
		}
		if !cfg.xinclude {
			// TransformReader streams the document when the stylesheet's
			// initial mode is streamable (xsl:mode streamable="yes") and its
			// rules pass the streamability analysis, and otherwise parses it
			// and runs Transform on the tree, so every stylesheet takes it.
			opts.SourceParseOptions = popts
			if res, err = sheet.TransformReader(ctx, f, opts); err != nil {
				return err
			}
		} else {
			// XInclude is a transformation of the parsed document rather
			// than a parsing option — XInclude 1.0 section 4 defines it over
			// a finished infoset — so it needs the tree, and the input is not
			// streamed. It runs between the parse and the transform, and only
			// when asked for. The resolver doing the reading is the same one
			// that gates fn:doc and xsl:include, so an inclusion is confined
			// to the -allow-dir roots on exactly the same terms.
			tree, err := xdm.Parse(f, popts)
			if err != nil {
				return err
			}
			included, err := xdm.ProcessXInclude(tree, xdm.XIncludeOptions{
				Resolver: cfg.resolver,
				// The included documents are held to the same limits as the
				// including one: an inclusion becomes part of the document,
				// so it must not be a way around a bound the document itself
				// was held to.
				Parse:   popts,
				Context: ctx,
			})
			if err != nil {
				return err
			}
			if res, err = sheet.Transform(ctx, included.Root, opts); err != nil {
				return err
			}
		}
	}

	if cfg.showMessages {
		for _, m := range res.Messages {
			fmt.Fprintln(os.Stderr, "message:", m)
		}
	}

	// An xsl:result-document with no href writes to the principal output, not
	// to a file. XSLT 3.0 section 24.3 changes the current output URI only
	// "during execution of an xsl:result-document instruction with an href
	// attribute"; with no href it stays the base output URI, which is the
	// principal result. So those documents are split out here and serialized
	// below alongside the principal tree rather than demanding -result-dir.
	// The engine already raises XTDE1490 when the principal tree also has
	// content, or when a second href-less instruction runs, so at most one
	// reaches this point and it never collides with the principal result.
	principal, secondary := splitSecondary(res.Secondary)
	if err := writeSecondary(secondary, cfg.resultDir); err != nil {
		return err
	}

	// Each href-less result document is serialized with its own settings —
	// its @format names an xsl:output declaration that the principal tree's
	// settings would not honour — so it is written through its own Serialize
	// rather than folded into the principal result. That result was empty
	// (XTDE1490 above), and what it wrote is still held: discard drops it.
	if len(principal) > 0 {
		if err := out.discard(); err != nil {
			return err
		}
		for i := range principal {
			if err := principal[i].Serialize(out, nil); err != nil {
				return err
			}
			fmt.Fprintln(out)
		}
		return nil
	}
	_, err := fmt.Fprintln(out)
	return err
}

// splitSecondary separates the href-less result documents from those that
// name a file.
//
// Section 24.3 leaves the current output URI at the base output URI for an
// xsl:result-document with no href, so those belong to the principal output
// and never reach the -result-dir machinery below.
func splitSecondary(results []xslt.SecondaryResult) (principal, secondary []xslt.SecondaryResult) {
	for _, r := range results {
		if r.Href == "" {
			principal = append(principal, r)
		} else {
			secondary = append(secondary, r)
		}
	}
	return principal, secondary
}

// writeSecondary writes the documents produced by xsl:result-document that
// name an href. An href-less one goes to the principal output instead and is
// filtered out by splitSecondary before it gets here.
//
// Without -result-dir a stylesheet that produces secondary results is an
// error rather than a silent drop: the author asked for several documents, and
// printing only the principal one would look like a successful transform while
// discarding most of its output.
//
// Each href is resolved inside dir and checked for containment, because an
// href is stylesheet-controlled and "../../etc/thing" would otherwise let a
// transform write anywhere the process can reach.
// isPlatformAbsolute reports whether an href is absolute on ANY platform,
// spelled textually so the answer does not change with the host.
//
// filepath.IsAbs answers for the operating system it was compiled for, which
// is the wrong question for a stylesheet: "C:/out.xml" is absolute on Windows
// and, on Unix, an ordinary relative name. Left to IsAbs alone the same
// stylesheet was refused on one platform and, on the other, quietly made a
// directory called "C:" inside the result directory -- writing a file nobody
// named rather than reporting the href it could not honour.
//
// Three spellings are absolute somewhere: a leading slash (POSIX), a
// drive-letter prefix, and a UNC path. The check is on the href as written
// rather than on the filesystem, so a host with no C: drive answers the same
// as one with.
func isPlatformAbsolute(href string) bool {
	if strings.HasPrefix(href, "/") || strings.HasPrefix(href, `\\`) {
		return true
	}
	// A drive letter: one ASCII letter, a colon, then a separator or nothing.
	if len(href) >= 2 && href[1] == ':' {
		c := href[0]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' {
			return true
		}
	}
	return false
}

// hasURIScheme reports whether href is an absolute URI: it opens with a
// scheme, ALPHA *( ALPHA / DIGIT / "+" / "-" / "." ) ":". Joined as a path,
// "http://example.org/x.xml" became <result-dir>/http:/example.org/x.xml.
func hasURIScheme(href string) bool {
	for i := 0; i < len(href); i++ {
		c := href[i]
		switch {
		case c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
		case i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.'):
		default:
			return i > 0 && c == ':'
		}
	}
	return false
}

func writeSecondary(results []xslt.SecondaryResult, dir string) error {
	if len(results) == 0 {
		return nil
	}
	if dir == "" {
		return fmt.Errorf(
			"the stylesheet produced %d xsl:result-document output(s); "+
				"pass -result-dir to say where they should be written",
			len(results))
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	// Resolve symlinks so that containment is checked against the real
	// location, not a link that points outside it.
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}

	for _, r := range results {
		// An absolute href is refused rather than joined. filepath.Join would
		// silently reinterpret "/tmp/x.xml" as "<root>/tmp/x.xml", which is
		// safely contained but writes somewhere the stylesheet did not name —
		// and a caller reading the href back would look in the wrong place.
		href := filepath.FromSlash(r.Href)
		if filepath.IsAbs(href) || isPlatformAbsolute(r.Href) || hasURIScheme(r.Href) {
			return fmt.Errorf(
				"xsl:result-document href %q is absolute; it must be relative to -result-dir",
				r.Href)
		}
		dest := filepath.Join(root, href)
		clean := filepath.Clean(dest)
		if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
			return fmt.Errorf(
				"xsl:result-document href %q resolves outside %s", r.Href, root)
		}
		// The prefix test above decides which names are permitted; it does
		// not decide what gets written. A symlink at the destination -- or
		// at any directory component of it -- is followed by os.Create, so
		// the string check passes and the bytes land outside the root. This
		// is the only path in the program that opens by name after a check,
		// and it is a WRITE: every read resolver in the library was moved to
		// os.OpenRoot for exactly this reason. The href may also come from
		// the source document through an attribute value template, so the
		// name being joined is not necessarily the stylesheet author's.
		rel, err := filepath.Rel(root, clean)
		if err != nil {
			return err
		}
		rt, err := os.OpenRoot(root)
		if err != nil {
			return err
		}
		if err := mkdirAllIn(rt, filepath.Dir(rel)); err != nil {
			rt.Close()
			return fmt.Errorf(
				"xsl:result-document href %q: %w", r.Href, err)
		}
		f, err := rt.Create(rel)
		if err != nil {
			rt.Close()
			return fmt.Errorf(
				"xsl:result-document href %q: %w", r.Href, err)
		}
		defer rt.Close()
		err = r.Serialize(f, nil)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// mkdirAllIn is os.MkdirAll confined to a root.
//
// os.Root deliberately has no MkdirAll: each component must be created
// through the root so that a symlink planted part-way down is refused rather
// than followed. Walking them here keeps that property. An existing directory
// is not an error; an existing *file* is, and Mkdir reports it.
func mkdirAllIn(rt *os.Root, rel string) error {
	if rel == "." || rel == "" {
		return nil
	}
	var built string
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		built = path.Join(built, part)
		if err := rt.Mkdir(filepath.FromSlash(built), 0o755); err != nil &&
			!errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// parseXPathVersion reads the -xpath-version flag.
//
// The empty string is nil rather than a default version, because "derive it
// from the stylesheet" is a different instruction from "use 2.0": a
// version="3.0" stylesheet must get XPath 3.1 when the flag is unset.
func parseXPathVersion(s string) (*xpath.Version, error) {
	if s == "" {
		return nil, nil
	}
	var v xpath.Version
	switch s {
	case "2.0":
		v = xpath.XPath20
	case "3.0":
		v = xpath.XPath30
	case "3.1":
		v = xpath.XPath31
	default:
		return nil, fmt.Errorf("-xpath-version %q: expected 2.0, 3.0 or 3.1", s)
	}
	return &v, nil
}

// baseOutputURI is the URI the principal result is destined for.
//
// Section 19.1 makes the base output URI implementation-defined, noting that
// "it will often be convenient for the base output URI to be the same as the
// location to which the principal result document is serialized". The CLI
// knows that location, so it reports it: fn:current-output-uri then answers
// the destination rather than the empty sequence, and section 24.3 leaves it
// there for an xsl:result-document with no href, which is exactly the case
// issue #3 was reduced from.
//
// A directory is spelled with a trailing slash. That is not cosmetic: a
// relative @href resolved against "file:///d/out" names a sibling of "out",
// while against "file:///d/out/" it names a file inside it, which is the
// containment -result-dir promises.
func baseOutputURI(outPath, resultDir string) string {
	if outPath != "" {
		return fileURI(outPath)
	}
	dir := resultDir
	if dir == "" {
		// With neither flag the principal result goes to stdout, which has no
		// URI of its own. The working directory is the location a relative
		// href written on that command line would mean, and it is what Saxon
		// reports for the same invocation.
		wd, err := os.Getwd()
		if err != nil {
			return ""
		}
		dir = wd
	}
	return dirURI(dir)
}

// dirURI is fileURI for a directory, which differs only in the trailing
// slash that makes a relative reference resolve inside it.
func dirURI(path string) string {
	if path == "" || strings.HasPrefix(path, "file:") {
		return dirSlash(fileURI(path))
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return slashedDirURI(filepath.ToSlash(abs))
}

// dirSlash appends the single trailing slash that distinguishes a directory
// URI from a file one, leaving an already-slashed value alone.
func dirSlash(u string) string {
	if u != "" && !strings.HasSuffix(u, "/") {
		u += "/"
	}
	return u
}

// slashedDirURI is dirURI for a path that is already absolute and already
// slash-separated -- dirURI's rule with filepath.Abs already applied. It is
// split out for the same reason absPathToFileURI is: Abs is host-relative, so
// a C:/... or D:/... spelling can only be tested off Windows at the layer
// below it.
func slashedDirURI(slashed string) string {
	return dirSlash(absPathToFileURI(slashed))
}

// fileURI turns a filesystem path into an absolute file: URI.
//
// A base URI is a URI, not a path. XPath's fn:resolve-uri and fn:static-base-uri
// are defined over RFC 3986 references, so handing them a bare path like
// /home/u/s.xsl makes resolve-uri(rel, static-base-uri()) raise FORG0002 —
// the path has no scheme, so it is not an absolute URI. Real stylesheets do
// exactly that to locate a file beside themselves, so the path has to be
// spelled as a URI before it ever reaches the evaluator.
//
// url.URL does the escaping, so a directory containing a space or any other
// character that is not URI-safe survives the round trip.
//
// The leading slash is added rather than left to url.URL because a Windows
// path does not have one. filepath.Abs gives C:\dir\s.xsl, which ToSlash makes
// C:/dir/s.xsl, and url.URL writes a path that does not begin with "/" without
// one -- producing file://C:/dir/s.xsl, where C: is the *authority* rather than
// the drive. Parsing that back gives host "C:" and path "/dir/s.xsl", so the
// drive letter is silently gone and every URI resolved against it names a file
// that is not there. RFC 8089 spells a local path with an empty authority, and
// Saxon agrees: file:///C:/dir/s.xsl.
func fileURI(path string) string {
	if path == "" || strings.HasPrefix(path, "file:") {
		return path
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return absPathToFileURI(filepath.ToSlash(abs))
}

// realFileURI is fileURI of the path with its symlinks resolved, for a file
// the command line names as input. Every module and document the resolver
// reads is identified by its resolved path (FileResolver.resolvePath), so a
// principal spelled through a link was a second identity for one file:
// XSpec's issue-987 imported its own parent twice under the two URIs. A path
// with no link in it is unchanged; one that does not resolve is left as given.
func realFileURI(path string) string {
	if !strings.HasPrefix(path, "file:") {
		if abs, err := filepath.Abs(path); err == nil {
			if r, err := filepath.EvalSymlinks(abs); err == nil {
				path = r
			}
		}
	}
	return fileURI(path)
}

// absPathToFileURI spells an already-absolute, already-slash-separated path as
// a file: URI. It is separate from fileURI so that both platforms' spellings
// can be tested on either platform: filepath.Abs and ToSlash are what make
// fileURI itself answer differently on Windows and Unix.
func absPathToFileURI(slashed string) string {
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{Scheme: "file", Path: slashed}
	return u.String()
}
