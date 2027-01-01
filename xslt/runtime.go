package xslt

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/knroy/go-xml/v2/internal/xpathleaf"
	"github.com/knroy/go-xml/v2/xdm"
	"github.com/knroy/go-xml/v2/xpath"
)

// runtime holds per-transform state.
//
// One runtime is created per Transform call and is never shared, which is what
// lets a single compiled Stylesheet serve concurrent transforms: everything
// mutable — the variable stack, the key index, the recursion depth — lives
// here, and the Stylesheet itself is read-only.
type runtime struct {
	// transformState is what every runtime of one transform shares. Only
	// the fields below it are copied on a focus, variable or selection
	// change, which happens per instruction.
	*transformState

	ctx *xpath.Context

	// bursts drives the loop of a streamable xsl:source-document running in
	// bursts; see streamburst.go.
	bursts *burstFeed

	// depth bounds apply-templates recursion, which the spec does not bound
	// and which a stylesheet with a cycle would otherwise run forever.
	depth int

	// absent records which groups of context components clearMergeContext,
	// withoutGroupingScope, clearRegexGroups and withOutputURI have already
	// bound to absent in ctx (or that nothing has bound yet), so that the clears every template and function call runs can
	// return rt unchanged instead of copying the runtime and the context
	// three times each. withVar drops a group's bit whenever one of its
	// variables is rebound, and the zero value claims nothing: code that
	// gives a runtime a context not derived from its own must zero it.
	absent uint8

	// temporary marks that the runtime is building a temporary tree — the
	// content of a variable, a function's body, or a grouping key — rather
	// than a final result tree.
	//
	// It exists for XTDE1480: xsl:result-document may not be evaluated in
	// temporary output state, because there is no final result tree for it
	// to be a sibling of. The flag is on the runtime rather than the output
	// builder because the state is inherited by everything the constructor
	// calls, however deeply.
	temporary bool

	// inTry marks the body of an xsl:try, under SecondaryOutput, whose
	// result-documents are written when they complete (secondaryout.go).
	inTry bool

	// tunnel holds tunnel parameters, which pass through templates that do
	// not declare them.
	tunnel map[string]xdm.Sequence

	// sel records how the currently-executing template was selected, so that
	// xsl:next-match and xsl:apply-imports in its body can resume the search
	// where it left off rather than starting over and picking the same
	// template forever. Held by pointer, so that the runtime copy every
	// focus and variable change makes does not carry it; nil is the zero
	// selection (see selected).
	sel *selection

	// ns is the innermost result element whose body is running in a deep
	// result, with what namespace lookups found for it (nsscope.go).
	ns *nsFrame
}

// transformState holds the fields of a runtime that are set once, when the
// transform starts, and shared by every runtime derived from it; the maps
// and pointers among them are written through, never replaced. deferredErr
// and globalCtx are the exception in timing only: they are filled in while
// newRuntime binds the globals, before any template runs. globalActive
// changes whenever a global is evaluated, which is on first use. Keeping them here rather than on the runtime keeps the runtime copy
// that every focus, variable and selection change makes small.
type transformState struct {
	sheet *Stylesheet
	// noGlobal says the global context item is absent (streamglobal_l7.go).
	noGlobal bool

	// mergeOpen counts the documents streamed merges hold open at once
	// (streammerge.go), shared with the transform that started this one by
	// fn:transform: a merge action may run another streamed merge, so
	// mergeStreamsMax bounds the total, not each merge. Read and written
	// under the EvalLock, which nested transforms share. Nil counts nothing.
	mergeOpen *int

	// compileBudget is the module budget (see compileBudget) that every
	// stylesheet fn:transform compiles during this transform spends, shared
	// with the transform that started this one by fn:transform, and with the
	// Compile a static-phase runtime runs inside. One per transform, not one
	// per call: a fresh budget per nested compile bounded a stylesheet that
	// transforms B distinct stylesheets per level, MaxDepth levels deep, by
	// time alone. A cache hit (nestedCache) compiles nothing and spends
	// nothing. Read and written under the EvalLock, like mergeOpen.
	compileBudget *compileBudget

	// accumHeld holds the accumulator values of the snapshots of streamed
	// merge items (streammerge_accum.go) and of copies of streamed nodes
	// (streamaccum_ground_l4.go), each while the copy lives (copyTable).
	accumHeld copyTable[*heldAccum]

	// readerRoot is the principal input's document node when it was
	// supplied to TransformReader (accumdyn_l4.go), else nil.
	readerRoot *xdm.Node

	// globalsForced counts the global variables evaluated so far, so that a
	// streamed item that forced one keeps charged what it built (liveItem).
	globalsForced int

	// locals holds the local variables and parameters in scope; see
	// locals.go. A transform fn:transform starts shares its caller's.
	locals *xpathleaf.Locals

	// deferredErr holds the failure of a global whose evaluation is not by
	// itself the transform's failure -- an abstract variable, whose body
	// raises XTDE3052. The error is kept against the name so that a
	// reference to it raises what the reference deserves, and a transform
	// that never mentions the name raises nothing. See evalGlobals.
	deferredErr []deferredGlobal

	// globalCtx is the context as it stood once the global variables were
	// bound, holding those and nothing local. xsl:attribute-set bodies are
	// evaluated against it; see the comment where it is set.
	globalCtx *xpath.Context

	// evalLock keeps this transform's state to one goroutine at a time once
	// Transform has returned and shared it, after which a function item in
	// the result may reach it from any goroutine: force a global (the
	// globals' LazyVars take the same lock), build a key index or an
	// accumulator's values, memoise a function. Nil for a stand-in runtime
	// that never escapes.
	evalLock *xpath.EvalLock

	// globalActive names the global variables whose initialiser is currently
	// being evaluated, by declared local name.
	//
	// A global is not in scope within its own binding, so a reference to one
	// from inside its own evaluation resolves to nothing and is reported as
	// XPST0008. That is the right answer for a reference written in the
	// variable's own select expression, but not for one reached indirectly:
	// error-0640e's key match pattern reads $p while $p's initialiser is
	// building that very key's index, which is a circularity -- XTDE0640 --
	// rather than an undeclared name. Pattern matching recovers from an
	// ordinary error, so without knowing which names are mid-evaluation the
	// cycle was swallowed and the transform ran to completion.
	globalActive map[string]bool

	// blocking holds the elements whose body is running under
	// inherit-namespaces="no". blockNamespaceInheritance reads each child's
	// own namespace nodes when the body ends, so a child built inside one of
	// these must keep the bindings it would otherwise leave to its parent;
	// see parentSupplies. Shared with derived runtimes like treeAccums.
	blocking map[*xdm.Node]bool

	// readDocs is the set of absolute URIs the transformation has read, for
	// XTDE1500. A pointer for the same reason secondary and baseURIUsed are:
	// the runtime is copied on every focus change, and a document read in one
	// template must be visible to an xsl:result-document in another.
	readDocs *map[string]bool

	// writtenDocs is the set of absolute URIs xsl:result-document has
	// written, the twin of readDocs. XTDE1500 is order-independent -- the
	// spec says "write to an external resource and read from the same
	// resource during a single transformation" -- so the read side needs the
	// writes recorded just as the write side needs the reads. A pointer for
	// the same reason readDocs is: the runtime is copied on every focus
	// change, and a document written inside one template has to be visible
	// to a doc() evaluated anywhere else.
	writtenDocs *map[string]bool

	// goCtx is the caller's context.Context, kept so that a nested transform
	// started by fn:transform is cancelled with the outer one rather than
	// outliving it.
	goCtx context.Context

	// opts is the caller's TransformOptions, kept so that a nested transform
	// started by fn:transform inherits what this one was given -- above all
	// the resolvers, since a nested transform that could reach documents the
	// outer one could not would be a hole in the sandbox rather than a
	// feature. See fntransform.go. It is held by pointer and never written
	// after newRuntime: the runtime is copied on every focus and variable
	// change, and the options are most of its size.
	opts *TransformOptions

	// static marks the stand-in runtime the static phase builds so that a
	// static="yes" variable can call fn:transform. Section 9.7 gives a static
	// expression the whole F&O library and excludes nothing from it, so
	// fn:transform is in scope there; but the transformation it starts runs
	// while the outer stylesheet is still COMPILING, which is what the flag
	// records. Its one consequence is that the nested stylesheet is compiled
	// through compileNestedLocked rather than Compile, the outer compilation
	// already holding compileSlot. See staticPhase.staticRuntime.
	static bool

	// funcResults memoises the results of stylesheet functions declared
	// new-each-time="no". Section 10.3 makes that a promise that two calls
	// with the same arguments return the SAME result, which for a function
	// building nodes means the same nodes rather than merely equal ones --
	// so the promise is only kept by evaluating once and reusing. Keyed by
	// functionCallKey; see apply.go.
	funcResults map[callHash]xdm.Sequence
	// funcResultItems is the number of items funcResults holds.
	funcResultItems int64

	// itemIDs numbers the nodes and function items functionCallKey keys by
	// identity; see identityNumber.
	itemIDs map[any]int
	// keyBuf is the scratch buffer functionCallKey builds keys in.
	keyBuf []byte
	// keyDepth is how deep appendIdenticalKey has recursed.
	keyDepth int
	// nsPairs is the scratch list literalElemInstr.Execute collects an
	// element's namespace bindings in.
	nsPairs []string

	// keyIndex caches xsl:key lookups per document. Building an index is a
	// full document scan, so it is done once per (key, document) pair on
	// first use rather than eagerly for every declared key.
	keyIndex map[keyCacheKey]map[string]xdm.Sequence
	// keyItems is the number of entries keyIndex holds.
	keyItems int64

	// keyBuilding marks the (key, document) pairs whose index is currently
	// being built. keyIndex is only written once a build has *finished*, so
	// a key whose match or use expression calls key() for a name already
	// under construction would re-enter the builder and recurse until the
	// depth guard fired — reporting XPDY0001 where XTDE0640 is due. 5.7:
	// "it is a non-recoverable dynamic error if the use or match attribute
	// of an xsl:key declaration contains a call to the key function".
	keyBuilding map[keyCacheKey]bool

	// steps is package xpath's memo of step walks over parsed trees, kept for
	// this transform as keyIndex is (see xpathleaf.StepMemoHost).
	steps any

	// accumValues caches each accumulator's value at every node of a tree,
	// and accumBuilding holds the values recorded so far by a walk still in
	// progress. Both mirror keyIndex and keyBuilding, and for the same
	// reason: computing one value means walking everything before it, so
	// the walk is done once per pair. Unlike keyBuilding, the in-progress
	// entry is the partial table rather than a flag, because a rule is
	// allowed to read values the walk has already recorded (§18.2.4: an
	// end-phase rule may read the pre-descent value of its own node), and
	// only a value not yet recorded is circular.
	accumValues map[accumCacheKey]*accumulatorValues

	accumBuilding map[accumCacheKey]*accumulatorValues
	// accumSlots is the number of per-node slots accumValues holds.
	accumSlots int64

	// numberAny is each level="any" xsl:number's table over the tree it last
	// numbered (numberInstr.countAnyMemo).
	numberAny map[*numberInstr]*numberAnyMemo

	// accumOrigin maps a node produced by a copy-accumulators="yes" copy to
	// the node it was copied from, which is the only thing that can say what
	// an accumulator's value at the copy should be. It is a map on the
	// runtime rather than a field on the node so that copying leaves the
	// tree itself untouched.
	//
	// It is nil when no package of the stylesheet declares an accumulator:
	// accumulator-before and -after then fail XTDE3340 before they could
	// consult it. An entry lives while its copy does (copyTable). See
	// newAccumOrigin.
	accumOrigin *copyTable[*xdm.Node]

	// treeAccums records, per document root, which accumulators 18.2.2 makes
	// applicable to that tree. Only a document read by an
	// xsl:merge-source/@for-each-source populates it — that is the one place
	// this engine can say the set is anything narrower than "all of them" —
	// and a root that is absent from the map is unrestricted.
	//
	// The map is shared with every derived runtime because the runtime struct
	// is copied by value: a document loaded inside an xsl:merge must stay
	// restricted for the whole of the action that reads it.
	treeAccums map[*xdm.Node]*modeAccumulators

	// streamedTrees records the roots that xsl:source-document was asked to
	// read in streamed mode, which XTDE3362 bars a non-streamable accumulator
	// from being read over.
	streamedTrees map[*xdm.Node]bool

	// streamAccums are the accumulator observers of the streamed runs in
	// progress, innermost last (streamaccum.go).
	streamAccums []*streamAccums

	// maxDepth is the ceiling depth may reach, from TransformOptions.
	maxDepth int

	// baseOutputURI is TransformOptions.BaseOutputURI, kept for resolving a
	// relative xsl:result-document/@href and for the value
	// fn:current-output-uri reports while the principal result is being
	// written.
	baseOutputURI string

	// secondary collects xsl:result-document outputs. Like messages it is a
	// pointer, because the runtime struct is copied on every focus change:
	// a plain slice would leave a result-document written inside a template
	// appending to a copy that the caller never sees.
	secondary *[]SecondaryResult

	// secondaryOut is TransformOptions.SecondaryOutput's state, nil when it
	// is not set (secondaryout.go).
	secondaryOut *secondaryOutput

	// resultHrefs is the set of @href values, as written, that
	// xsl:result-document has produced, so that XTDE1490 is a lookup rather
	// than a scan of secondary. A pointer for the same reason secondary is.
	resultHrefs *map[string]bool

	// baseURIUsed records that an xsl:result-document claimed the base output
	// URI — the one an absent or empty @href names. The principal result tree
	// has that URI too, so a stylesheet that writes to both is producing two
	// documents at one URI, which is XTDE1490. It is a pointer for the same
	// reason secondary is: the runtime is copied on every focus change.
	baseURIUsed *bool

	// messages collects xsl:message output rather than writing to stderr.
	//
	// It is a pointer to a slice because the runtime struct is copied on
	// every focus change and template dispatch; a plain slice would leave
	// each copy appending to its own, and messages emitted inside a template
	// would never reach the caller.
	messages *[]string

	// warnings collects the recoverable-condition warnings xsl:mode asks for,
	// and is a pointer for the same reason messages is.
	warnings *[]string
}

// selection is the template-selection state of the enclosing apply-templates.
type selection struct {
	// template is the one currently running; nil outside any match template.
	template *Template
	// next is the index into Stylesheet.templates at which to resume.
	next int
	// mode, params and tunnels are carried so a resumed dispatch behaves
	// like the original one.
	mode    string
	params  paramValues
	tunnels paramValues
	// item is the item the rule matched, kept so xsl:next-match can tell
	// whether it is still looking at it. Section 6.7 makes the current
	// template rule and the context item two separate conditions, and an
	// instruction that changes the focus without ending the rule leaves the
	// first satisfied and the second not; see nextMatchInstr.Execute.
	item xdm.Item
}

// noSelection is what selected answers for a runtime no template rule has
// been selected for.
var noSelection selection

// selected returns how the running template was selected; see runtime.sel.
func (rt *runtime) selected() *selection {
	if rt.sel == nil {
		return &noSelection
	}
	return rt.sel
}

type keyCacheKey struct {
	name string
	tree *xdm.Tree
	// pkg is the package whose declarations of the name built this index.
	// 3.5.5 makes a key local to its package, so two packages declaring one
	// name index the same tree differently and an index cached on the name
	// alone returned whichever package asked first to both. override-misc-004
	// declares "k" over the element's content in the used package and over
	// its name in the using one.
	pkg int
}

// DefaultMaxDepth bounds template recursion when TransformOptions.MaxDepth is
// zero. It matches xdm.DefaultMaxDepth so that a document the parser accepts is
// one an identity transform can copy: the recursion counted here is the
// ordinary descent through the tree, not only a stylesheet calling itself.
const DefaultMaxDepth = 1000

func (rt *runtime) descend() error {
	rt.depth++
	if rt.maxDepth > 0 && rt.depth > rt.maxDepth {
		// Carries the sentinel for the same reason every other budget does:
		// a caller deciding whether to abort a walk or report bad input has
		// only errors.Is to ask with, and this is the limit a runaway
		// stylesheet actually reaches. fn:transform's nesting refusal in
		// this same package already wrapped it; this one did not, so the
		// commonest refusal in the package was the one a caller could not
		// classify.
		return fmt.Errorf("template recursion exceeded %d levels: %w",
			rt.maxDepth, xdm.ErrResourceLimit)
	}
	return nil
}

func (rt *runtime) ascend() { rt.depth-- }

// withFocus returns a runtime whose XPath context has a new focus.
//
// The runtime struct is copied rather than mutated so that a nested
// instruction cannot disturb its caller's focus — a bug that manifests as
// sibling elements being processed against the wrong context node.
func (rt *runtime) withFocus(item xdm.Item, pos, size int) *runtime {
	n := *rt
	n.ctx = rt.ctx.WithFocus(item, pos, size)
	return &n
}

// withCurrent sets the focus and records it as the value fn:current returns.
//
// Only instructions that establish a new "node being processed" call this —
// xsl:for-each, xsl:apply-templates, xsl:for-each-group. Predicate and step
// evaluation use withFocus, which deliberately leaves current() alone.
func (rt *runtime) withCurrent(item xdm.Item, pos, size int) *runtime {
	n := *rt
	if item != nil {
		n.ctx = withFocusCurrent(rt.ctx, item, pos, size, rt.depth)
	} else {
		n.ctx = rt.ctx.WithFocus(item, pos, size)
	}
	return &n
}

// withSelection records the template-selection state for the body about to run.
func (rt *runtime) withSelection(t *Template, next int, mode string,
	params, tunnels paramValues) *runtime {
	var item xdm.Item
	if rt.ctx != nil {
		item = rt.ctx.Item
	}
	return rt.withSel(selection{
		template: t, next: next, mode: mode,
		params: params, tunnels: tunnels, item: item,
	})
}

// withSel returns a copy of rt selected by s. The copy and the selection
// are one allocation, as they were when the selection was held by value.
func (rt *runtime) withSel(s selection) *runtime {
	p := &struct {
		n runtime
		s selection
	}{*rt, s}
	p.n.sel = &p.s
	return &p.n
}

func (rt *runtime) withVar(name xdm.QName, val xdm.Sequence) *runtime {
	n := *rt
	n.ctx = rt.ctx.WithVar(name, val)
	if name.URI == internalNS {
		g := absentGroupOf(name)
		n.absent &^= g
		if h := hostOf(n.ctx); h != nil && h.Unbound&g != 0 {
			setUnbound(n.ctx, h.Unbound&^g)
		}
	}
	return &n
}

// The groups of context components runtime.absent tracks.
const (
	absentMerge uint8 = 1 << iota
	absentGrouping
	absentRegex
	absentOutputURI
)

// absentGroupOf names the group a variable belongs to, or 0.
func absentGroupOf(name xdm.QName) uint8 {
	switch name {
	case currentMergeGroupVar, currentMergeKeyVar, currentMergeSourcesVar:
		return absentMerge
	case currentGroupVar, currentGroupingKeyVar, groupingScopeVar:
		return absentGrouping
	case regexGroupsVar:
		return absentRegex
	case outputURIVar:
		return absentOutputURI
	}
	return 0
}

// --- Output construction ----------------------------------------------------

// The result-tree builder now lives in xdmbuild, which knows nothing of
// XSLT: the construction rules in XSLT 3.0 §5.7.1 and XQuery 3.1 §3.9.1.3
// are the same text, and the handful of places the two languages differ
// arrive through xdmbuild.Policy. xsltPolicy below is that half.

// --- Instruction execution helpers -----------------------------------------

// execSequence runs a sequence constructor into out. The locals it declares
// go out of scope when it returns.
func execSequence(body []Instruction, rt *runtime, out *outputBuilder) error {
	n := rt.localsMark()
	err := execSequenceBody(body, rt, out)
	rt.localsPop(n)
	return err
}

func execSequenceBody(body []Instruction, rt *runtime, out *outputBuilder) error {
	// A constructor holding xsl:on-empty or xsl:on-non-empty cannot be run
	// left to right: whether either fires depends on what the whole
	// constructor produced, so it goes to the section 8.4.4 algorithm
	// instead. See onempty.go.
	if hasConditionalContent(body) {
		if err := execConditionalSequence(body, rt, out); err != nil {
			return err
		}
		return outputRefused(rt, out)
	}
	for _, instr := range body {
		if err := rt.ctx.Err(); err != nil {
			return err
		}
		// The result-tree budget is reported here rather than where it was
		// spent, because the constructing calls -- AppendText, StartElement
		// -- return no error and threading one through all of them would be a
		// far larger change than the bound is worth. This loop is the one
		// every sequence constructor runs through, so a refusal latched by
		// any of them is returned within one instruction of the node that
		// crossed the bound. See xdmbuild.Builder.Refused and xpath.MaxNodes.
		if err := outputRefused(rt, out); err != nil {
			return err
		}
		// A variable declared mid-sequence is in scope for the instructions
		// that follow it, so it rebinds the runtime for the rest of the loop
		// rather than only for its own execution.
		if v, ok := unwrapInstr(instr).(*varInstr); ok {
			if v.unused {
				// Nothing after this declaration can name the variable, so
				// section 5.2's permission not to evaluate it applies and
				// the binding is skipped entirely. Forcing it here made
				// param-0301 report XTDE0640 for a circularity its own
				// comment says must not be reported, because the value the
				// variable would have taken is never demanded.
				continue
			}
			val, err := evalVariable(v.v, rt)
			if err != nil {
				return err
			}
			rt = rt.bindLocal(v.v.Name, val)
			continue
		}
		if err := instr.Execute(rt, out); err != nil {
			// Where the error was raised, for $err:line-number. Only the
			// innermost instruction to see it records anything; see
			// srcpos.go.
			return stampPosition(err, instr)
		}
	}
	// What the last instruction latched is reported here, not lost: no
	// iteration follows to see it.
	return outputRefused(rt, out)
}

// outputRefused reports the result-tree budget latched on out and, for a
// sequence held at the top level, the item bound (topItemsRefused). Both are
// checked here, once per instruction, because this loop is where every
// instruction's output lands. The item bound used to be checked by
// xsl:sequence, xsl:copy-of and xsl:copy alone, so an instruction that built
// into a buffer of its own and appended it whole -- xsl:try, an as-typed
// template, xsl:perform-sort, xsl:evaluate, on-empty -- delivered MaxItems
// per turn of an enclosing xsl:for-each with nothing counting the total.
func outputRefused(rt *runtime, out *outputBuilder) error {
	if err := out.Refused(); err != nil {
		return err
	}
	return topItemsRefused(rt, out)
}

// evalVariable computes a variable's value from its select expression or its
// content.
func evalVariable(v *Variable, rt *runtime) (xdm.Sequence, error) {
	seq, err := evalVariableRaw(v, rt)
	if err != nil {
		return nil, err
	}
	// A variable or parameter whose value will not convert to its declared
	// type is XTTE0570, not the generic XPTY0004.
	return v.asType.convertAsLazy(seq, func() string { return "$" + v.Name.Lexical() }, "XTTE0570")
}

// evalVariableRaw computes the value before the "as" declaration is applied.
func evalVariableRaw(v *Variable, rt *runtime) (xdm.Sequence, error) {
	if v.Select != nil {
		return rt.evalStreamExpr(v.Select)
	}
	if len(v.Body) == 0 {
		// A variable with neither select nor content is the empty string, not
		// the empty sequence: this is what makes <xsl:variable name="x"/>
		// usable as "".
		//
		// With an "as" declaration the rule is the other way. Section 9.3's
		// table gives "value is an empty sequence, provided the as attribute
		// permits an empty sequence" for that row, so a zero-length string
		// would fail every declaration that is not a string type — including
		// the document-node()? that the empty body was written for.
		if v.asType != nil {
			return nil, nil
		}
		return xdm.One(xdm.NewString("")), nil
	}
	// Building a variable's content is temporary output state.
	sub := rt.temporaryOutput()
	// This builder is the one that turns a sequence constructor into the
	// document node a variable without "as" holds, so it is where
	// XTDE0420 is decided and where the compatibility switch has to reach.
	out := newOutputBuilderFor(rt, rt.sheet)
	if err := execSequence(v.Body, sub, out); err != nil {
		return nil, err
	}
	// Section 9.3's table: with an "as" attribute the value is the sequence
	// the constructor produced, adjusted to the required type. Only *without*
	// one is a document node built to hold it.
	//
	// The difference is observable and large. as="element()*" over a body of
	// three literal elements is those three elements; wrapping them in a
	// document node made the value a single node that does not match the
	// declared type at all, so the variable failed rather than binding.
	if v.asType != nil {
		return out.Sequence(), nil
	}
	// Content otherwise builds a temporary tree rooted at a document node,
	// whose base URI is the one in force at the declaration. Leaving it empty
	// made fn:base-uri return nothing for every node in a temporary tree.
	tree, err := out.ToDocument()
	if err != nil {
		return nil, err
	}
	tree.SetBaseURI(v.baseURI)
	// The document node's base is known only now, after its content was
	// built, so the children are rebased against it here rather than as they
	// were appended. Without this a copied element with a relative xml:base
	// keeps the base of the document it came from, and a copied element with
	// none keeps it too, instead of inheriting the temporary tree's.
	for ch := range tree.Children() {
		rebase(ch, tree.BaseURI())
	}
	return xdm.One(tree), nil
}

// clearCurrentRule returns a runtime with the current template rule cleared.
//
// Section 5.2's table names what clears it: "xsl:for-each,
// xsl:for-each-group, and xsl:analyze-string, and calls on stylesheet
// functions. Also cleared while evaluating global variables or default values
// of stylesheet parameters, and the sequence constructors contained in
// xsl:key and xsl:sort." XSLT 3.0 section 6.8 adds xsl:iterate,
// xsl:source-document, xsl:merge and "xsl:copy if and only if there is a
// select attribute".
//
// It exists for XTDE0560, which is an error "if xsl:apply-imports or
// xsl:next-match is evaluated when the current template rule is null". Both
// instructions resume the search that the current rule interrupted, and once
// an xsl:for-each has changed the focus there is no such search to resume —
// the node being processed is no longer the one any template rule matched.
func (rt *runtime) clearCurrentRule() *runtime {
	cur := rt.selected()
	return rt.withSel(selection{mode: cur.mode, tunnels: cur.tunnels})
}

// temporaryOutput returns a runtime in temporary output state.
//
// XSLT 3.0 section 19.1 lists which instructions switch it on: "xsl:variable,
// xsl:param, xsl:with-param, xsl:function, xsl:key, xsl:sort,
// xsl:accumulator-rule, and xsl:merge-key always evaluate the instructions in
// their contained sequence constructor in temporary output state." Each of
// those calls this before executing its body, so that an xsl:result-document
// anywhere beneath is XTDE1480 however deep the call chain.
//
// The copy is by value because the state is a property of the evaluation, not
// of the runtime: the caller's own state must be unchanged when the body
// returns.
func (rt *runtime) temporaryOutput() *runtime {
	sub := *rt
	sub.temporary = true
	return &sub
}

// temporaryOutputBefore30 is temporaryOutput for the six instructions XSLT
// 2.0 put in that list and XSLT 3.0 took out again: xsl:attribute,
// xsl:comment, xsl:processing-instruction, xsl:namespace, xsl:value-of and
// xsl:message.
//
// All six build a string rather than a tree, so there was never a final
// result tree for a nested xsl:result-document to be written to -- which is
// what XTDE1480 is about. 3.0 decided the restriction bought nothing, since
// the nested instruction's own output goes to its own destination, and
// result-document-1130 is the stylesheet that walks all of them.
func (rt *runtime) temporaryOutputBefore30() *runtime {
	if rt.sheet != nil && (rt.sheet.maxVersion == 0 || rt.sheet.maxVersion >= 3.0) {
		return rt
	}
	return rt.temporaryOutput()
}

// stringJoin renders a sequence as a separated string, which is what
// xsl:value-of and attribute value templates produce.
func stringJoin(seq xdm.Sequence, sep string) string {
	parts := make([]string, 0, len(seq))
	for _, it := range seq {
		switch v := it.(type) {
		case *xdm.Node:
			parts = append(parts, v.StringValue())
		case *xdm.Atomic:
			parts = append(parts, v.String())
		}
	}
	return strings.Join(parts, sep)
}

// constructedText renders a sequence constructor's result as the string
// content of an attribute, comment, processing instruction or namespace node.
//
// This is section 5.7.2 verbatim: zero-length text nodes are dropped,
// adjacent text nodes are merged, the sequence is atomized, and the resulting
// strings are joined with the separator. The merge step is what makes the
// separator behave as the specification's own example describes — five text
// nodes concatenate to "12345" while five atomic values become "1 2 3 4 5" —
// so it cannot be skipped by joining the raw items.
// constructedTextChecked is constructedText for a caller that must report the
// dynamic error step 3 allows rather than let a function item vanish.
//
// Section 5.8.2 builds simple content in seven steps, and the third is "the
// sequence is atomized (which may cause a dynamic error)". Atomizing a
// function item is FOTY0013, so xsl:attribute over a sequence holding one is
// required to fail. constructedText cannot say so — it has no error return and
// fourteen call sites — and its switch matched neither arm for a function
// item, so the item was dropped in silence and select="1, 2, false#0" built
// a="1 2" instead of failing.
//
// The arrays are flattened first under ctx, the transform's context, so that
// a host deadline stops a large flatten.
func constructedTextChecked(ctx context.Context, seq xdm.Sequence, sep string) (string, error) {
	seq, err := xdm.FlattenContext(ctx, seq)
	if err != nil {
		return "", err
	}
	if _, err := xdm.AtomizeChecked(nonTextItems(seq)); err != nil {
		return "", err
	}
	return constructedText(seq, sep), nil
}

// nonTextItems drops the text nodes from a sequence, leaving what step 3
// actually atomizes.
//
// Steps 1 and 2 handle text nodes on their own terms — dropped when empty,
// merged when adjacent — and constructedText already implements that. Passing
// them to AtomizeChecked would be harmless but pointless; what matters is that
// every other item is offered to it, so a function item anywhere in the
// sequence is reported.
func nonTextItems(seq xdm.Sequence) xdm.Sequence {
	out := make(xdm.Sequence, 0, len(seq))
	for _, it := range xdm.Flatten(seq) {
		if n, ok := it.(*xdm.Node); ok && n.Kind() == xdm.KindText {
			continue
		}
		out = append(out, it)
	}
	return out
}

func constructedText(seq xdm.Sequence, sep string) string {
	var parts []string
	inText := false
	// An array is one item holding a sequence of members, and it has to be
	// replaced by those members before any of the rules below apply: XDM 3.1
	// defines the atomization of an array as the atomization of its members,
	// flattened, so data([1,[2,3]]) is (1,2,3) and the three values are then
	// three separate strings for the joiner to put a separator between.
	//
	// Without this the switch below matched neither arm for an *ArrayItem and
	// dropped it in silence, so xsl:value-of over an array produced the empty
	// string -- and over ('a',[1,2],'b') produced "a b", losing the members
	// from the middle of the sequence without any error to say so.
	seq = xdm.Flatten(seq)
	for _, it := range seq {
		switch v := it.(type) {
		case *xdm.Node:
			if v.Kind() == xdm.KindText {
				if v.Value() == "" {
					continue
				}
				if inText {
					parts[len(parts)-1] += v.Value()
					continue
				}
				parts = append(parts, v.Value())
				inText = true
				continue
			}
			// The sequence is atomized and every atomic value is then cast
			// to a string (XSLT 2.0 section 11.4.3). For an UNTYPED node the
			// typed value is its string value, so reading StringValue()
			// directly was right; for a schema-annotated node it is not. An
			// attribute annotated xs:integer whose lexical form is "003" has
			// the typed value 3, and casting that to a string gives "3" —
			// the canonical form — not the "003" that was written. Reading
			// the string value skipped atomization entirely and so always
			// produced the lexical form.
			for _, a := range xdm.Atomize(xdm.Sequence{v}) {
				if at, ok := a.(*xdm.Atomic); ok {
					parts = append(parts, at.String())
				}
			}
			inText = false
		case *xdm.Atomic:
			parts = append(parts, v.String())
			inText = false
		}
	}
	return strings.Join(parts, sep)
}

// StepMemo implements xpathleaf.StepMemoHost. The transform does not change a
// parsed tree, so walks over one may be remembered until it ends.
func (rt *runtime) StepMemo() any { return rt.steps }

var _ xpathleaf.StepMemoHost = (*runtime)(nil)

// EvalLock implements xpath.EvalLocker.
func (rt *runtime) EvalLock() *xpath.EvalLock { return rt.evalLock }

// Locals implements xpathleaf.LocalsHost.
func (rt *runtime) Locals() *xpathleaf.Locals { return rt.locals }

// mergeOpenOf is the open merge document count of the transform whose
// evaluation ctx is, or a fresh one.
func mergeOpenOf(ctx *xpath.Context) *int {
	if ctx != nil {
		if p := runtimeOf(ctx); p != nil && p.mergeOpen != nil {
			return p.mergeOpen
		}
	}
	return new(int)
}

// compileBudgetOf is the nested-compile budget of the transform whose
// evaluation ctx is, or a fresh one under the bounds s was compiled with.
func compileBudgetOf(ctx *xpath.Context, s *Stylesheet) *compileBudget {
	if ctx != nil {
		if p := runtimeOf(ctx); p != nil && p.compileBudget != nil {
			return p.compileBudget
		}
	}
	if s != nil && s.budgetLimits != nil {
		return s.budgetLimits.limits()
	}
	return newCompileBudget(&CompileOptions{})
}

// newRuntime builds a runtime for one transform.
func newRuntime(s *Stylesheet, ctx context.Context, root *xdm.Node, opts TransformOptions) (*runtime, error) {
	maxDepth := opts.MaxDepth
	if maxDepth == 0 {
		maxDepth = DefaultMaxDepth
	}
	rt := &runtime{
		transformState: &transformState{
			sheet:     s,
			evalLock:  opts.nestedLock,
			noGlobal:  opts.noGlobalItem,
			mergeOpen: mergeOpenOf(opts.nestedBudget),
			// compileBudget is the caller's when fn:transform started this.
			compileBudget: compileBudgetOf(opts.nestedBudget, s),
			maxDepth:      maxDepth,
			keyIndex:      map[keyCacheKey]map[string]xdm.Sequence{},
			keyBuilding:   map[keyCacheKey]bool{},
			steps:         xpathleaf.NewStepMemo(),

			accumValues:   map[accumCacheKey]*accumulatorValues{},
			accumBuilding: map[accumCacheKey]*accumulatorValues{},
			accumOrigin:   newAccumOrigin(s),
			treeAccums:    map[*xdm.Node]*modeAccumulators{},
			streamedTrees: map[*xdm.Node]bool{},
			funcResults:   map[callHash]xdm.Sequence{},
			itemIDs:       map[any]int{},
			messages:      new([]string),
			warnings:      new([]string),
			secondary:     new([]SecondaryResult),
			resultHrefs:   &map[string]bool{},
			baseURIUsed:   new(bool),
			baseOutputURI: opts.BaseOutputURI,
			opts:          &opts,
			readerRoot:    readerRootOf(root, opts), // accumdyn_l4.go
			goCtx:         ctx,
			blocking:      map[*xdm.Node]bool{},
		},
		// A transform started by fn:transform continues its caller's
		// recursion count rather than restarting at zero; see
		// TransformOptions.nestedDepth for why the budget is inherited.
		depth:  opts.nestedDepth,
		tunnel: map[string]xdm.Sequence{},
	}
	if rt.evalLock == nil {
		rt.evalLock = &xpath.EvalLock{}
	}

	// A transform started from a named template has no source document, and
	// root is then a nil *xdm.Node. Handing that straight to NewContext puts
	// a non-nil interface holding a nil pointer in Context.Item: the "is
	// there a focus" tests all read true, and the first axis step to
	// dereference it panics instead of raising XPDY0002. The nil is widened
	// to a genuinely nil interface so that absence of a context item is
	// represented the one way the rest of the engine checks for it.
	var item xdm.Item
	if root != nil {
		item = root
	} else if opts.globalItem != nil {
		item = opts.globalItem
	}
	// xsl:global-context-item use="absent" declares that the transformation
	// reads no global context item, so the globals are evaluated without one
	// however the transform was invoked. 3.10 leaves it open whether
	// supplying an item anyway is itself an error, and this takes the option
	// of not making it one -- but ignoring the DECLARATION is a different
	// thing from ignoring the item, and doing both left the declaration
	// meaning nothing. glob-cxt-item-003 declares use="absent" over a global
	// selecting /doc and requires that global to fail; it accepts XPDY0002,
	// which is what a global with no focus raises on its own.
	if g := s.globalContextItem; g != nil && g.decl.use == "absent" {
		item = nil
	}
	// One clock reading per transform, so fn:current-dateTime is stable
	// across every call the stylesheet makes.
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	xctx := xpath.NewContext(item, s.funcs, func(e *xpath.Env) {
		// Set before AdoptBudget, which replaces it with the caller's bound.
		e.MaxItems = opts.MaxItems
		// A duplicate key in an XPath map constructor is XTDE3365 under XSLT,
		// not XQuery's XQDY0137: section 17.4 gives the MapExpr its own code,
		// the same one xsl:map raises for a duplicate among the maps it
		// merges. The two spellings of a map thus fail alike, which is what
		// si-fork-814 and sx-MapExpr-007 check.
		e.MapDuplicateCode = "XTDE3365"
		// The regular-expression dialect follows the processor, not the
		// module. A pattern is a string read by fn:matches at the point of
		// call rather than by the parser, so a version="2.0" stylesheet run
		// by a 3.0 processor may legitimately write "(?:...)" -- the
		// regex-syntax set is exactly that, 2.0 stylesheets scoped XSLT30+.
		// Raising RegexVersion rather than the version keeps every other 3.0
		// construct gated on the module's own declaration, which is what the
		// syntax rules require.
		if s.maxVersion == 0 || s.maxVersion >= 3.0 {
			e.RegexVersion = xpath.XPath31
			// Which functions exist follows the processor for the same
			// reason: calling one is ordinary syntax at every version, and
			// only the name has to resolve. A 3.0 processor running a
			// version="2.0" stylesheet must find fn:path for it, which
			// accessor-050 and its siblings require. The module's own version
			// still governs the grammar.
			e.LibraryVersion = xpath.XPath31
		}
		e.Ctx = ctx
		// TransformOptions.MaxDepth bounds recursion in the transform, and an
		// expression recurses as surely as a template does: a
		// continuation-passing function like higher-order-functions-068's
		// fibonacci nests one dynamic call per unit of the result, 707 levels
		// for fib(11). Left unset, the XPath side kept its own package
		// default of 500 whatever the caller asked for, so a caller that
		// raised the bound was refused at 500 and the message named a limit
		// it had not chosen. Passing it through is what makes the documented
		// option govern this path.
		e.MaxDepth = rt.maxDepth
		e.Docs = opts.Documents
		e.Collections = opts.Collections
		e.Texts = opts.Texts
		e.Environment = opts.Environment
		e.Modules = opts.Modules
		// fn:json-to-xml with validate=true needs the schema layer to type
		// the tree it builds, and reaches it through this hook rather than by
		// importing xsd from xpath, which the dependency direction forbids.
		// It is installed unconditionally: whether the processor *can*
		// validate is a property of the processor, and this one always can —
		// F&O 3.1 §17.5.3 reserves FOJS0004 for a processor that cannot.
		// Whether the stylesheet may then write "instance of
		// element(j:map, j:mapType)" is the separate question
		// xsl:import-schema answers.
		e.Validator = jsonTreeValidator{}
		e.ImplicitTimezone = opts.ImplicitTimezone
		e.Now, e.HasNow = now, true
		// A variable reference resolves against the package the expression
		// was written in, so that two packages' globals of one name stay
		// distinct. See globalBindingName.
		e.QualifyVar = func(c *xpath.Context, name xdm.QName) xdm.QName {
			return rt.qualifyGlobal(c, name)
		}
		// A reference to a global whose evaluation was deferred and failed
		// raises that failure, rather than the XPST0008 an unbound name would
		// otherwise report. See runtime.deferredErr.
		e.MissingVar = func(c *xpath.Context, name xdm.QName) error {
			return rt.deferredError(c, name)
		}
	})
	lim := xpathleaf.Limits{
		Nodes: int64(opts.MaxNodes), Bytes: opts.MaxBytes,
		NodesBuilt: opts.MaxNodesBuilt, BytesBuilt: opts.MaxBytesBuilt,
	}
	// fn:parse-xml parses on the stylesheet's behalf as fn:doc does, so a
	// FileResolver's entity limits bind it too: otherwise a stylesheet
	// refused a document through doc() would read it with
	// unparsed-text() and hand it to parse-xml() under the defaults.
	if fr, ok := callerDocuments(opts.Documents).(*FileResolver); ok {
		ent := fr.entityOptions()
		lim.Entities = &ent
	}
	xpathleaf.SetLimits(xctx, lim)
	// A transform started by fn:transform continues its caller's item and byte
	// allowances rather than restarting on fresh ones, the same policy the
	// recursion depth above follows. The item counter travels with its held
	// flag, and the byte counter arrives held, so HoldByteBudget below
	// continues an unheld caller's count instead of resetting it; see
	// xpath.Context.AdoptBudget.
	xctx = xctx.AdoptBudget(opts.nestedBudget)
	// The expression depth continues the count too. rt.depth alone bounds a
	// stylesheet that calls fn:transform on itself, but not one that leaves
	// XSLT on the way round -- fn:load-xquery-module into a query that calls
	// fn:transform again -- since the query sees only its Context, and a
	// Context starting at zero here restarted the count at every hop.
	xctx.Depth = int32(opts.nestedDepth)
	// The static base URI of every expression in the stylesheet. Without it
	// a relative reference in fn:doc or fn:resolve-uri has nothing to
	// resolve against when there is no context node — which is the case for
	// a transform started from a named template.
	xctx = xctx.WithStaticBaseURI(s.baseURI)
	// The static part almost every expression carries, so that evaluating
	// one does not copy the context to install it (xpath.Compiled's scope):
	// the top-level package, and under a 3.0 processor the XPath 3.1 that
	// xpathFloor gives every module. The code that reads the version off
	// this context rather than an expression's (errNoGrouping,
	// regexDialect) already floors it at the processor's 3.1, so it answers
	// as before.
	xctx = xctx.WithStaticHost(hostPackage(0))
	if s.maxVersion == 0 || s.maxVersion >= 3.0 {
		xctx = xctx.WithVersion(xpath.XPath31)
	}
	// One transform is the unit the byte budget is measured over. The chain
	// that defeats a narrower boundary is a run of SIBLING xsl:variable
	// declarations, each holding two xsl:value-of of the one before it: no
	// single variable is large, and Compiled.Eval's per-expression reset
	// clears the counter between every one of them, so a bound drawn at the
	// expression or at one constructed value never sees the doubling. The
	// transform is also the honest unit -- its constructed string content is
	// what has to fit in memory at once -- and it is far above what real work
	// reaches: the largest a whole document took through the DocBook xslTNG
	// and XSpec corpora was 1,031,269 bytes, and the largest in the XSLT 3.0
	// suite 14,516,346. See xpath.MaxBytes.
	rt.ctx = xctx.HoldByteBudget()

	// The key() and current() functions need the runtime, so they live in a
	// library of their own rather than the shared builtin one. It is built
	// once per stylesheet: the functions find the transform through the
	// context (rtFor), so every transform shares it and a call site's cached
	// resolution survives from one transform to the next.
	rt.ctx.Funcs = packageScopedLibrary{inner: s.runtimeLibrary(), sheet: s}

	// Global variables are bound here and evaluated when a reference first
	// needs one; see evalGlobals. Section 9.5 puts no ordering constraint on
	// declarations, so a global may legitimately be declared above the one it
	// refers to.
	// Bind the runtime before the globals are evaluated, not after. A global
	// variable's select expression may call a stylesheet function, and
	// xsl:function reaches the runtime through this binding — evaluating the
	// globals first left such a call reporting that it was made outside a
	// transform.
	rt.ctx = bindRuntime(rt.ctx, rt)
	// Nothing has bound a merge, grouping, regex or output-URI component
	// yet, so every one of them is already absent: the clears every
	// template and function call makes then return the runtime unchanged.
	rt.absent = absentMerge | absentGrouping | absentRegex | absentOutputURI
	setUnbound(rt.ctx, rt.absent)
	rt.locals = opts.nestedLocals
	if rt.locals == nil {
		rt.locals = &xpathleaf.Locals{}
	}

	if err := rt.evalGlobals(s, opts); err != nil {
		return nil, err
	}
	// Section 10.2: only top-level variables and parameters are in scope
	// within an xsl:attribute-set declaration — a set is a declaration, not
	// part of the template that uses it, so a local variable at the point of
	// use must not be visible inside it. Snapshotting the context here, once
	// the globals are bound and before any template has pushed a local scope,
	// is what lets the set body be evaluated in that scope.
	rt.globalCtx = rt.ctx
	return rt, nil
}

// runtimeLibrary is the stylesheet's runtime function library, built on first
// use.
func (s *Stylesheet) runtimeLibrary() *xpath.Library {
	s.rtLibOnce.Do(func() {
		lib := xpath.NewLibrary(s.funcs)
		// The functions that need a transform find it through the context;
		// this runtime answers only the static resolvers, which read nothing
		// but the stylesheet.
		registerRuntimeFuncs(lib, &runtime{transformState: &transformState{sheet: s}})
		registerOutputFuncs(lib)
		// The grouping, merge and position accessors go in here too, rather
		// than after the globals are bound, because a global may hold a
		// *reference* to one: for-each-group-078 writes `<xsl:variable
		// name="f" select="current-group#0"/>`, and a named function
		// reference resolves against the library in force where it is
		// written. Registered later, that was XPST0017 for a function this
		// engine has. They read their state through variable bindings that no
		// global has yet, so one *called* from a global still reports the
		// XTDE1061 it should.
		registerGroupingFuncs(lib)
		registerMergeFuncs(lib)
		registerFormatNumber(lib, s)
		registerPositionFuncs(lib)
		s.rtLib = lib
	})
	return s.rtLib
}

// evalGlobals binds every global variable, each one evaluated when a
// reference first needs it.
//
// Section 2.14 lets a processor evaluate only what it uses ("an
// implementation will signal the error only if it actually executes the
// instructions and expressions"), and a large stylesheet uses few of its
// globals: DocBook xslTNG declares 300-950 per transform and reads a
// fraction. The bindings are one map scope (xpath.Context.WithLazyVars)
// rather than a WithVar per name, so a reference that reaches them costs one
// map probe rather than a walk past every global bound after it.
//
// Some globals are still evaluated here, in declaration order and with the
// dependencies globalRefs names first, which is how every global was
// evaluated before (see Variable.eager):
//   - a deferred global (an abstract variable), whose failure is owed to a
//     reference rather than to the transform; see runtime.deferredErr;
//   - a global whose own select or content writes xsl:message, xsl:assert,
//     xsl:result-document or calls fn:trace, so that its effect does not
//     depend on whether anything reads it;
//   - a global that names itself, or depends on a cycle, so that the error
//     and the name it reports are the ones evaluating in that order gave.
//
// A missing required parameter is reported here too, since it needs no
// evaluation to detect.
func (rt *runtime) evalGlobals(s *Stylesheet, opts TransformOptions) error {
	byName := s.globalByName()

	// gs is the runtime every global is evaluated in: this one as it stands
	// once the bindings are in place, before any template has run. A later
	// reference reaches it through the closures below, never through the
	// runtime of the instruction that made the reference.
	var gs *runtime

	// state is per binding name; see globalBindingName. A failure is kept,
	// so that a second reference raises what the first did rather than
	// evaluating again. After newRuntime returns it is read and written only
	// inside a LazyVar's Force, which the scope's lock serialises, so a
	// function item that outlives the transform may force globals from
	// several goroutines (see xpath.LazyVar).
	//
	// A binding name's state and its cell are one gcell, and every gcell is
	// in the one slice: a map entry, a state and a LazyVar per global, every
	// run, were most of what binding the globals cost.
	type gcell struct {
		lv                   *xpath.LazyVar
		own                  xpath.LazyVar
		active, primed, done bool
		err                  error
	}
	cellBuf := make([]gcell, len(s.globals))
	cellOf := make(map[xdm.QName]*gcell, len(s.globals))
	stateOf := func(g *Variable) *gcell {
		return cellOf[globalBindingName(g.Name, g.pkg)]
	}
	circular := func(g *Variable) error {
		// XTDE0640: a global variable whose value depends on its own.
		return fmt.Errorf("XTDE0640: global variable $%s depends on itself",
			g.Name.Lexical())
	}

	// eval computes one global's value.
	eval := func(g *Variable) (xdm.Sequence, error) {
		// Its value outlives whatever streamed item forced it; see liveItem.
		rt.globalsForced++
		// The DECLARED local name, which is what a reference inside a match
		// pattern is written with and all recoverPatternError can compare.
		if rt.globalActive == nil {
			rt.globalActive = map[string]bool{}
		}
		rt.globalActive[g.Name.Local] = true
		defer delete(rt.globalActive, g.Name.Local)

		if g.selfRef {
			// A global variable is not in the scope of its own binding:
			// XSLT 3.0 §9.1 gives the scope of a global xsl:variable as
			// every stylesheet module in the package *except* the variable's
			// own select expression and sequence constructor. A reference to
			// the name from there is therefore a reference to nothing at
			// all, and the static error for an unbound variable reference is
			// XPST0008 rather than the XTDE0640 that a genuine circularity
			// between two distinct declarations raises.
			//
			// higher-order-functions-070 writes the case that makes the
			// distinction visible: $gcd's select is an inline function whose
			// body calls $gcd, which "would make sense" as recursion and is
			// still an error because the name is not in scope.
			return nil, fmt.Errorf(
				"XPST0008: undeclared variable $%s: a global variable is "+
					"not in scope within its own binding",
				g.Name.Lexical())
		}

		val, err := evalVariable(g, globalRuntimeFor(gs, g))
		if err == nil {
			return val, nil
		}
		if isGlobalError(err) {
			// Another global's failure, met through a reference: it is that
			// global's error and is reported as it stands.
			return nil, err
		}
		// globalRefs only reads the text, so a reference reached through a
		// sequence constructor, a match pattern or a function body can meet
		// a global still under evaluation. A global is out of scope while
		// it is evaluated (see xpath.LazyVar), so that shows up as XPST0008
		// for a name that is in fact declared: its value depends on itself.
		// Section 9.11 makes a circularity XTDE0640, and reporting the
		// reference as undeclared hid the cycle behind a static-error code.
		if dep, ok := unresolvedGlobal(err, byName); ok && stateOf(dep).active {
			return nil, circular(dep)
		}
		// A global xsl:param with an "as" type, no explicit default and no
		// supplied value takes the empty sequence as its default. Section
		// 10.1.1: if the empty sequence is not a valid instance of the
		// required type the parameter is treated as required, so the caller
		// supplying nothing is XTDE0610 rather than the type error the
		// conversion itself reports. This is the same rule that governs
		// template parameters in runTemplate.
		if g.IsParam && g.asType != nil && !hasExplicitDefault(g) {
			return nil, fmt.Errorf("%s: no value was supplied for parameter $%s, "+
				"and the empty sequence is not a valid instance of %s",
				missingParamCode(rt.sheet),
				g.Name.Lexical(), g.asType.source())
		}
		// Only a failure of the *type conversion itself* becomes XTTE0600.
		// Evaluating the default can fail for reasons that have nothing to
		// do with the declared type — a schema validation error inside the
		// default's sequence constructor carries its own code, and
		// rebranding that as a type error reported XTTE0600 where the suite
		// expects XTTE1510.
		if g.IsParam && g.asType != nil &&
			strings.HasPrefix(err.Error(), "XTTE0570") {
			return nil, fmt.Errorf("evaluating global $%s: %w",
				g.Name.Lexical(), recodeError(err, "XTTE0600"))
		}
		return nil, fmt.Errorf("evaluating global $%s: %w", g.Name.Lexical(), err)
	}

	// force is a global's LazyVar.Force.
	force := func(g *Variable) (xdm.Sequence, error) {
		st := stateOf(g)
		if st.done {
			return nil, st.err
		}
		st.active = true
		val, err := eval(g)
		st.active = false
		if err != nil {
			if !isGlobalError(err) {
				// Section 9.5: an error evaluating a global "cannot be
				// suppressed by use of xsl:try around a reference to the
				// global variable". Evaluated eagerly, it ended the
				// transform before any xsl:try ran.
				err = &globalError{err}
			}
			st.done, st.err = true, err
		}
		return val, err
	}

	// Every global is bound before any is evaluated, under its binding name
	// and, for a used package's global, under the plain name while no
	// top-level global or earlier used-package global has that. The plain
	// binding is what an expression carrying no package resolves against.
	// A duplicate binding name keeps the first declaration.
	vars := make(map[xdm.QName]*xpath.LazyVar, len(s.globals))
	for i, g := range s.globals {
		name := globalBindingName(g.Name, g.pkg)
		var lv *xpath.LazyVar
		if c, dup := cellOf[name]; dup {
			lv = c.lv
		} else {
			switch supplied, ok := opts.Params[g.Name.Clark()]; {
			case g.isStatic:
				// A static declaration was bound before static analysis
				// began. Its value cannot depend on anything the run
				// supplies, and a static xsl:param has already had its one
				// chance to be set — through CompileOptions.StaticParams.
				lv = xpath.ReadyVar(g.staticValue)
			case ok:
				// A caller names a parameter by its declared name, not by
				// the package-qualified one the binding uses.
				//
				// XSLT 3.0 section 9.2.1: a supplied value is converted to
				// the declared type by the function conversion rules, and
				// one that will not convert is XTTE0590 -- as a static
				// parameter's supplied value already is (static.go).
				supplied, err := g.asType.convertAsLazy(supplied,
					func() string { return "$" + g.Name.Lexical() }, "XTTE0590")
				if err != nil {
					return err
				}
				lv = xpath.ReadyVar(supplied)
			case g.Required:
				return fmt.Errorf("XTDE0050: required parameter $%s was not supplied",
					g.Name.Lexical())
			default:
				g := g
				lv = &cellBuf[i].own
				lv.Force = func() (xdm.Sequence, error) {
					// A global is evaluated wherever it is first read, and
					// must not see the locals in scope there.
					defer rt.leaveFrame(rt.enterFrame())
					return force(g)
				}
			}
			cellBuf[i].lv = lv
			cellOf[name] = &cellBuf[i]
		}
		vars[name] = lv
		if g.pkg != 0 {
			if _, taken := vars[g.Name]; !taken {
				vars[g.Name] = lv
			}
		}
	}
	rt.ctx = rt.ctx.WithLazyVars(vars, rt.evalLock)
	// The locals sit above the globals, so a local shadows a global of its
	// name.
	rt.ctx = xpathleaf.WithLocals(rt.ctx, rt.locals).(*xpath.Context)
	// Set here as well as in newRuntime, for the stylesheet functions an
	// initialiser calls (see globalBindings).
	rt.globalCtx = rt.ctx
	snapshot := *rt
	gs = &snapshot

	// prime evaluates g now, the dependencies globalRefs names first, which
	// is the order every global was evaluated in before evaluation became
	// lazy. A deferred global that fails is taken out of scope, as it was
	// never bound before.
	var prime func(g *Variable) error
	prime = func(g *Variable) error {
		st := stateOf(g)
		switch {
		case st.active:
			return circular(g)
		case st.primed:
			return nil
		}
		st.primed = true
		lv := st.lv
		if lv.Force != nil {
			st.active = true
			for _, dep := range globalRefs(g) {
				d, ok := byName[dep]
				if !ok {
					continue
				}
				if d == g {
					break // eval reports it
				}
				if err := prime(d); err != nil {
					st.active = false
					return err
				}
			}
			st.active = false
		}
		_, err := lv.Value()
		if err != nil && g.deferred {
			lv.Unbind()
		}
		return unwrapGlobalError(err)
	}
	for _, g := range s.globals {
		if !g.deferred && !g.eager {
			continue
		}
		if err := prime(g); err != nil {
			if !g.deferred {
				return err
			}
			// A deferred global's failure is not the transform's failure:
			// 3.5.3.2 makes XTDE3052 the error for an invocation that "is
			// evaluated", so a variable nothing refers to must raise
			// nothing. A reference to it raises the failure through
			// deferredError.
			//
			// accept-042 hides an abstract v1 and never mentions it, while
			// the v1-proxy that selects it is public and equally
			// unreferenced; accept-043b and -043c refer to the proxy and
			// still expect XTDE3052.
			rt.deferredErr = append(rt.deferredErr, deferredGlobal{
				name:     globalBindingName(g.Name, g.pkg),
				declared: g.Name,
				err:      err,
			})
		}
	}
	return nil
}

// globalError is a global variable's evaluation failure as a reference to
// the variable meets it. Section 9.5: the error "cannot be suppressed by use
// of xsl:try around a reference to the global variable", and evaluated
// eagerly it ended the transform before any xsl:try or pattern ran, so
// neither catchable nor recoverPatternError lets it through.
type globalError struct{ err error }

func (e *globalError) Error() string { return e.err.Error() }
func (e *globalError) Unwrap() error { return e.err }

// isGlobalError reports whether err is, or wraps, a globalError.
func isGlobalError(err error) bool {
	var ge *globalError
	return errors.As(err, &ge)
}

// unwrapGlobalError returns the error a globalError holds, or err itself.
func unwrapGlobalError(err error) error {
	if ge, ok := err.(*globalError); ok {
		return ge.err
	}
	return err
}

// unresolvedGlobal reports whether err is an XPST0008 naming a variable that
// the stylesheet does in fact declare globally, and if so returns that
// declaration.
//
// The name is recovered from the message rather than from a typed error
// because XPST0008 is raised in xpath, where nothing knows what an XSLT
// global is. A message that is not this shape, or that names something no
// global declares, yields false and is left to be reported as it stands.
func unresolvedGlobal(err error, byName map[string]*Variable) (*Variable, bool) {
	const marker = "XPST0008: undeclared variable $"
	msg := err.Error()
	i := strings.Index(msg, marker)
	if i < 0 {
		return nil, false
	}
	name := msg[i+len(marker):]
	if j := strings.IndexAny(name, " :\t\n"); j >= 0 {
		name = name[:j]
	}
	if name == "" {
		return nil, false
	}
	g, ok := byName[xdm.QName{Local: name}.Clark()]
	return g, ok
}

// qualifyGlobal is the VarQualifier that resolves a reference against the
// package it was written in.
//
// The reference and the binding need not carry the same package. A component
// of a used package is visible to the using package, so template "b" of
// use-package-175 -- declared in package B -- refers to a $v that B's copy of
// D declares. The reference carries B and the binding carries D.
//
// The search therefore starts at the referencing package and then tries the
// packages it uses, nearest first, which is the order visibility flows in.
// Falling off the end leaves the name unqualified, which is the top-level
// package's binding and the answer for an expression carrying no package.
func (rt *runtime) qualifyGlobal(c *xpath.Context, name xdm.QName) xdm.QName {
	pkg := packageOf(c)
	if pkg == 0 {
		return name
	}
	if q := globalBindingName(name, pkg); rt.hasGlobal(q) {
		return q
	}
	for _, used := range rt.sheet.packageUses[pkg] {
		if q := globalBindingName(name, used); rt.hasGlobal(q) {
			return q
		}
	}
	return name
}

// hasGlobal reports whether the stylesheet declares a global that binds under
// this exact name, which is what tells a qualified guess from a miss.
func (rt *runtime) hasGlobal(q xdm.QName) bool {
	for _, g := range rt.sheet.globals {
		if globalBindingName(g.Name, g.pkg) == q {
			return true
		}
	}
	return false
}

// deferredError answers the failure recorded for a global that a reference
// has just failed to resolve, or nil where the name is unbound for some other
// reason and the ordinary XPST0008 is right.
//
// The reference is qualified the same way resolution qualifies it, so that a
// package's copy of a name answers for that package.
func (rt *runtime) deferredError(c *xpath.Context, name xdm.QName) error {
	if len(rt.deferredErr) == 0 {
		return nil
	}
	want := rt.qualifyGlobal(c, name)
	for _, d := range rt.deferredErr {
		if d.name == want || d.name == name {
			return d.err
		}
	}
	// The reference and the record need not agree on the package: the
	// reference is written in the using package and the declaration belongs
	// to the used one, and qualifyGlobal only bridges the two for a name
	// that IS bound -- which a deferred global, by construction, is not. The
	// declared name is what both agree on.
	for _, d := range rt.deferredErr {
		if d.declared == name {
			return d.err
		}
	}
	return nil
}

// deferredGlobal is a global whose evaluation failed and whose failure is
// owed to a reference rather than to the transform. See runtime.deferredErr.
type deferredGlobal struct {
	// name is the binding name, which is what a resolvable reference would
	// have found.
	name xdm.QName
	// declared is the name as written, which is what a reference from
	// another package agrees with; see deferredError.
	declared xdm.QName
	err      error
}

// globalBindingName is the name a global variable is bound under.
//
// Two packages may each declare a variable of the same name, and a diamond
// -- one package used by two routes, each overriding the same variable --
// puts two live bindings of one name in one stylesheet. The runtime binds
// into a flat, name-keyed scope, so the later binding shadowed the earlier
// and both routes read one value: use-package-175 gave "bbbbb" for the
// branch that had overridden the variable to "ccccc".
//
// A global declared in a used package is therefore bound under a name
// qualified by that package, which no stylesheet can write and so cannot
// collide with a declared one. The top-level package keeps the plain name:
// its globals are what an external caller supplies parameters for, and what
// an expression carrying no package resolves against.
func globalBindingName(name xdm.QName, pkg int) xdm.QName {
	if pkg == 0 {
		return name
	}
	return xdm.QName{
		URI:   fmt.Sprintf("%s%d/%s", packageVarNS, pkg, name.URI),
		Local: name.Local,
	}
}

// packageVarNS is the namespace a used package's globals are bound in. Like
// originalNS it is a URI no stylesheet can write.
const packageVarNS = "http://go-xml.invalid/xslt/package/"

// globalRefs returns the names of the variables a global's select expression
// refers to.
//
// The scan is lexical rather than over the parsed tree. What it is for is
// *ordering*: binding a dependency before the variable that needs it. Naming
// one variable too many only evaluates something earlier than strictly
// necessary, which is harmless, and naming one too few leaves the old
// behaviour, which the cycle check still catches. A visitor over every
// expression node would be more precise and buy nothing.
//
// Names are returned unprefixed-Clark, because that is how a global is keyed
// when its name is in no namespace — the overwhelmingly common case. A
// prefixed reference simply does not match and is left to declaration order.
func globalRefs(g *Variable) []string {
	if g.Select == nil {
		// The value comes from a sequence constructor. Its references were
		// collected at compile time, where the namespace bindings were still
		// available -- see bodyVariableRefs.
		return g.bodyRefs
	}
	// The variables named by the xsl:functions it calls are dependencies of
	// this global just as much as the names it writes itself; see
	// foldFunctionRefsIntoGlobals.
	refs := ownGlobalRefs(g)
	if g.fdeps != nil {
		refs = g.fdeps.appendRefs(refs, g)
	}
	return refs
}

// ownGlobalRefs is globalRefs without what the functions g calls name.
func ownGlobalRefs(g *Variable) []string {
	if g.Select == nil {
		return g.bodyRefs
	}
	return append(variableRefsIn(g.Select.Source(), g.selectNS), g.bodyRefs...)
}

// variableRefsIn returns the variable names src refers to, expanded through
// ns, which maps a prefix to the URI bound to it where src was written.
func variableRefsIn(src string, ns map[string]string) []string {
	var out []string
	var quote byte
	for i := 0; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if c != '$' {
			continue
		}
		j := i + 1
		for j < len(src) && (src[j] == ':' || src[j] == '-' || src[j] == '_' ||
			src[j] == '.' ||
			(src[j] >= 'a' && src[j] <= 'z') ||
			(src[j] >= 'A' && src[j] <= 'Z') ||
			(src[j] >= '0' && src[j] <= '9')) {
			j++
		}
		if j > i+1 {
			ref := src[i+1 : j]
			if prefix, local, ok := strings.Cut(ref, ":"); ok {
				// A prefixed reference is expanded through the bindings in
				// force where it was written. Left unexpanded it matched no
				// global and fell back to declaration order, which is wrong
				// for $xsl:original: the renamed original is emitted after
				// the overriding declaration that refers to it.
				if uri, has := ns[prefix]; has {
					out = append(out, xdm.QName{URI: uri, Local: local}.Clark())
					i = j - 1
					continue
				}
			}
			out = append(out, xdm.QName{Local: ref}.Clark())
		}
		i = j - 1
	}
	return out
}

// bodyVariableRefs returns the globals a sequence constructor names, expanded
// to Clark names against the bindings in force where each was written.
//
// It walks the declaration's own subtree at compile time rather than the
// compiled []Instruction, because an Instruction's only method is Execute:
// recovering the expressions from it would mean a type switch over every
// instruction kind, and every new instruction would silently omit itself.
// The element tree still carries both the expression text and the namespace
// bindings it was written under, which is what expanding a prefix needs.
//
// Every attribute is scanned, not a list of the ones known to hold
// expressions. The scan exists to *order* bindings, and naming one variable
// too many only evaluates something earlier than it strictly had to be --
// harmless -- while naming one too few restores the bug this exists to fix.
// An attribute value template puts an expression inside braces in an
// attribute that holds no expression otherwise, so a list would have to
// enumerate those too.
func bodyVariableRefs(el *xdm.Node) []string {
	// A name the subtree binds for itself is not a dependency on a global of
	// that name, and treating it as one invents a circularity. param-0301 is
	// exactly that case: a global $x calls a function whose body declares a
	// local $x -- a circularity the specification requires to go unreported,
	// because nothing ever evaluates it.
	//
	// Collecting the bound names in a first pass over the whole subtree,
	// rather than tracking scope as the walk descends, is deliberately
	// blunt. Over-suppressing costs an ordering, which the runtime's
	// bind-on-demand retry then recovers; under-suppressing invents a cycle
	// that fails the transform outright.
	bound := map[string]bool{}
	var names func(n *xdm.Node)
	names = func(n *xdm.Node) {
		if n.Kind() == xdm.KindElement && isXSL(n, "variable") ||
			n.Kind() == xdm.KindElement && isXSL(n, "param") {
			if a := n.Attr("", "name"); a != nil {
				if qn, err := resolveQNameAttr(n, a.Value()); err == nil {
					bound[qn.Clark()] = true
				}
			}
		}
		for c := range n.Children() {
			names(c)
		}
	}
	for c := range el.Children() {
		names(c)
	}

	seen := map[string]bool{}
	var out []string
	var walk func(n *xdm.Node)
	walk = func(n *xdm.Node) {
		if n.Kind() == xdm.KindElement {
			ns := inScopeNamespacesShared(n)
			for a := range n.Attrs() {
				for _, ref := range variableRefsIn(a.Value(), ns) {
					if !seen[ref] && !bound[ref] {
						seen[ref] = true
						out = append(out, ref)
					}
				}
			}
		}
		for c := range n.Children() {
			walk(c)
		}
	}
	for c := range el.Children() {
		walk(c)
	}
	return out
}

// globalRuntimeFor is the runtime a global variable's initialiser is evaluated
// in, which differs from the transform's only in its focus.
//
// 5.4.3: "For a global variable or the default value of a stylesheet
// parameter, the expression or sequence constructor specifying the variable
// value is evaluated with a singleton focus as follows: If the declaration
// appears within the top-level package (including within an xsl:override
// element in the top-level package), then the focus is based on the global
// context item if supplied, or absent otherwise. If the declaration appears
// within a library package, then the focus is absent."
//
// So the global context item reaches the top-level package's globals and
// nothing else. package-912's library package initialises a public variable
// with count(//*), which without this took the transform's source document as
// its focus and quietly returned a number where XPDY0002 was due.
func globalRuntimeFor(rt *runtime, g *Variable) *runtime {
	if g.pkg == 0 && !rt.noGlobal { // streamglobal_l7.go
		return rt
	}
	// A declaration inside an xsl:override belongs to the package containing
	// the xsl:override, which is what overridingPackage already records on
	// the variable: a variable whose pkg is the top-level one reaches this
	// function only through the arm above.
	return rt.withFocus(nil, 0, 0)
}

// bodyFunctionCalls returns the Clark names of the functions a declaration's
// subtree calls, so a chain of calls can be followed when ordering globals.
//
// Like bodyVariableRefs the scan is lexical and deliberately generous: a name
// that is not really a function call costs a lookup in a map that does not
// hold it. What it must not do is miss one, because a missed call is a
// dependency that goes back to being ordered by luck.
func bodyFunctionCalls(el *xdm.Node) []string {
	seen := map[string]bool{}
	var out []string
	var walk func(n *xdm.Node)
	walk = func(n *xdm.Node) {
		if n.Kind() == xdm.KindElement {
			ns := inScopeNamespacesShared(n)
			for a := range n.Attrs() {
				for _, c := range functionCallsIn(a.Value(), ns) {
					if !seen[c] {
						seen[c] = true
						out = append(out, c)
					}
				}
			}
		}
		for c := range n.Children() {
			walk(c)
		}
	}
	walk(el)
	return out
}

// functionCallsIn returns the names written as "prefix:local(" in src,
// expanded through ns.
//
// Only a prefixed name is collected. An unprefixed call is a built-in, whose
// body is not a stylesheet's to depend on, and collecting it would mean
// matching every fn: name in every attribute for nothing.
func functionCallsIn(src string, ns map[string]string) []string {
	var out []string
	var quote byte
	for i := 0; i < len(src); i++ {
		c := src[i]
		if quote != 0 {
			if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			continue
		}
		if !isNameStartByte(c) {
			continue
		}
		j := i
		for j < len(src) && isNameByte(src[j]) {
			j++
		}
		name := src[i:j]
		// Skip whitespace between the name and the parenthesis: "f:x (1)" is
		// a call, and XPath permits the space.
		k := j
		for k < len(src) && (src[k] == ' ' || src[k] == '\t' ||
			src[k] == '\n' || src[k] == '\r') {
			k++
		}
		if k < len(src) && src[k] == '(' {
			if prefix, local, ok := strings.Cut(name, ":"); ok {
				if uri, has := ns[prefix]; has {
					out = append(out, xdm.QName{URI: uri, Local: local}.Clark())
				}
			}
		}
		i = j - 1
	}
	return out
}

// isNameStartByte is the ASCII subset of the characters an NCName may begin
// with. isNameByte, which pattern30.go already defines for the same kind of
// lexical scan, covers the rest.
func isNameStartByte(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// noteUnbound records on rt.ctx, which a clearing function has just made,
// that the components in bits are cleared there, so that runtimeFrom can
// carry the knowledge into a stylesheet function's body.
func (rt *runtime) noteUnbound(bits uint8) {
	if h := hostOf(rt.ctx); h != nil {
		setUnbound(rt.ctx, h.Unbound|bits)
	}
}

// markGlobalOrder sets Variable.selfRef and Variable.eager. It runs once
// every module has compiled and foldFunctionRefsIntoGlobals has recorded the
// functions each global calls, since globalRefs reads through those too.
//
// A global is eager when it has effects, names itself, or reaches a cycle of
// globalRefs dependencies: evaluated at the start, in declaration order and
// dependencies first, a circularity is reported naming the global it named
// when every global was evaluated that way.
//
// The walk is over globals and xsl:functions together, each function a node
// of its own, so a function many globals call is followed once rather than
// once per caller: time and space are linear in the references. globalRefs
// leaves a global's own name out of what its functions name, and that is the
// one difference from the globals-only graph: a cycle g -> f -> g through
// functions alone is not a dependency of g on itself. So a strongly connected
// component is a cycle of globalRefs exactly when it holds two globals or
// more, and a global reaches a cycle when its component is one or leads to
// one.
func (c *compiler) markGlobalOrder() {
	globals := c.sheet.globals
	byName := make(map[string]int32, len(globals))
	for i, g := range globals {
		if _, dup := byName[g.Name.Clark()]; !dup {
			byName[g.Name.Clark()] = int32(i)
		}
	}
	// Nodes 0..len(globals)-1 are the globals; a function gets the next
	// number the first time an edge reaches it.
	adj := make([][]int32, len(globals))
	fnID := map[string]int32{}
	var fnNames []string
	fn := func(name string) (int32, bool) {
		if id, ok := fnID[name]; ok {
			return id, true
		}
		if len(c.funcRefs[name]) == 0 && len(c.funcCalls[name]) == 0 {
			return 0, false
		}
		id := int32(len(adj))
		fnID[name] = id
		fnNames = append(fnNames, name)
		adj = append(adj, nil)
		return id, true
	}
	for i, g := range globals {
		for _, dep := range ownGlobalRefs(g) {
			d, ok := byName[dep]
			if !ok {
				continue
			}
			if d == int32(i) {
				g.selfRef = true
				continue
			}
			adj[i] = append(adj[i], d)
		}
		if g.fdeps != nil {
			for _, call := range g.calls {
				if f, ok := fn(call); ok {
					adj[i] = append(adj[i], f)
				}
			}
		}
	}
	for j := 0; j < len(fnNames); j++ {
		name, id := fnNames[j], int32(len(globals)+j)
		for _, ref := range c.funcRefs[name] {
			if d, ok := byName[ref]; ok {
				adj[id] = append(adj[id], d)
			}
		}
		for _, call := range c.funcCalls[name] {
			if f, ok := fn(call); ok {
				adj[id] = append(adj[id], f)
			}
		}
	}
	reaches := globalCycleReach(adj, len(globals))
	for i, g := range globals {
		g.eager = g.eager || g.selfRef || reaches[i]
	}
}

// globalCycleReach reports, for each of the first nGlobals nodes of adj,
// whether its strongly connected component holds two globals or more or
// leads to one that does. It is Tarjan's algorithm with an explicit stack,
// since the depth is the stylesheet's to choose; a component is complete
// only after every component it leads to, so each is decided as it closes.
func globalCycleReach(adj [][]int32, nGlobals int) []bool {
	n := len(adj)
	index := make([]int32, n) // 0: not yet visited
	low := make([]int32, n)
	comp := make([]int32, n)
	onStack := make([]bool, n)
	var compReach []bool
	var stack []int32
	type frame struct {
		v int32
		e int
	}
	var path []frame
	next := int32(1)
	visit := func(v int32) {
		index[v], low[v] = next, next
		next++
		stack = append(stack, v)
		onStack[v] = true
		path = append(path, frame{v: v})
	}
	for root := range n {
		if index[root] != 0 {
			continue
		}
		visit(int32(root))
		for len(path) > 0 {
			f := &path[len(path)-1]
			if f.e < len(adj[f.v]) {
				w := adj[f.v][f.e]
				f.e++
				if index[w] == 0 {
					visit(w)
				} else if onStack[w] {
					low[f.v] = min(low[f.v], index[w])
				}
				continue
			}
			v := f.v
			path = path[:len(path)-1]
			if len(path) > 0 {
				p := path[len(path)-1].v
				low[p] = min(low[p], low[v])
			}
			if low[v] != index[v] {
				continue
			}
			id := int32(len(compReach))
			start := len(stack)
			for {
				start--
				if stack[start] == v {
					break
				}
			}
			members := stack[start:]
			nG := 0
			for _, w := range members {
				comp[w], onStack[w] = id, false
				if int(w) < nGlobals {
					nG++
				}
			}
			reach := nG >= 2
			for _, w := range members {
				for _, x := range adj[w] {
					if comp[x] != id && compReach[comp[x]] {
						reach = true
					}
				}
			}
			compReach = append(compReach, reach)
			stack = stack[:start]
		}
	}
	out := make([]bool, nGlobals)
	for i := range out {
		out[i] = compReach[comp[i]]
	}
	return out
}

// hasEffects reports whether a global declaration's own select or content
// writes xsl:message, xsl:assert or xsl:result-document, or mentions trace
// or key( anywhere in an attribute, which is generous: a false hit only
// evaluates the global when the transform starts, as every global once was.
//
// key( is here for section 9.11's circularity through a key: a global
// that builds a key index whose match or use pattern reads that global.
// Evaluated at the start, the pattern meets the global out of scope and the
// circularity is reported against the global (error-0640e, -0640f), rather
// than against the key when a template happened to build the index first.
func hasEffects(el *xdm.Node) bool {
	if el.Kind() == xdm.KindElement {
		if isXSL(el, "message") || isXSL(el, "assert") || isXSL(el, "result-document") {
			return true
		}
		for a := range el.Attrs() {
			if v := a.Value(); strings.Contains(v, "trace") || strings.Contains(v, "key(") {
				return true
			}
		}
	}
	for c := range el.Children() {
		if hasEffects(c) {
			return true
		}
	}
	return false
}
