package mustclose

import (
	"go/token"
	"go/types"
	"sort"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/buildssa"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/ssa"
)

var closerType *types.Interface

func init() {
	namedErrorType := types.Universe.Lookup("error").Type()

	sig := types.NewSignatureType(nil, nil, nil, nil, types.NewTuple(types.NewVar(token.NoPos, nil, "", namedErrorType)), false)
	closeMethod := types.NewFunc(token.NoPos, nil, "Close", sig)
	closerType = types.NewInterfaceType([]*types.Func{closeMethod}, nil).Complete()
}

type Config struct {
	Names bool
}

func NewAnalyzer(cfg Config) *analysis.Analyzer {
	analyzer := &analysis.Analyzer{
		Name: "mustclose",
		Doc:  "reports values that implement io.Closer but for which Close is never called",
		Run:  run(&cfg),
	}
	if cfg.Names {
		// we need to build our own ssa with debug enabled
		analyzer.Requires = []*analysis.Analyzer{ctrlflow.Analyzer}
	} else {
		analyzer.Requires = []*analysis.Analyzer{buildssa.Analyzer}
	}

	return analyzer
}

func run(cfg *Config) func(pass *analysis.Pass) (interface{}, error) {
	return func(pass *analysis.Pass) (interface{}, error) {
		var srcFuncs []*ssa.Function
		if cfg.Names {
			srcFuncs = buildSSADebug(pass)
		} else {
			srcFuncs = pass.ResultOf[buildssa.Analyzer].(*buildssa.SSA).SrcFuncs
		}
		var diags []analysis.Diagnostic
		cleanupProducers := cleanupFunctionProducers(srcFuncs)
		wrapperProducers := closerWrapperProducers(srcFuncs)
		for _, fn := range srcFuncs {
			diags = append(diags, analyzeFunc(fn, cleanupProducers, wrapperProducers)...)
		}

		sort.Slice(diags, func(i, j int) bool { return diags[i].Pos < diags[j].Pos })
		for _, d := range diags {
			pass.Report(d)
		}
		return nil, nil
	}
}

// analyzeFunc reports closer values created in fn that are neither closed nor
// have their ownership transferred out of the function.
func analyzeFunc(fn *ssa.Function, cleanupProducers map[*ssa.Function]bool, wrapperProducers map[*ssa.Function]int) []analysis.Diagnostic {
	if fn.Blocks == nil {
		return nil // external or generic function without a body
	}

	// An Alloc that receives a whole closer value (`*alloc = closer`) is just the
	// addressable spill slot for that value (e.g. a type-switch binding), not a
	// fresh origin. The same applies when the stored value is a function
	// parameter that is closer-like (its type or pointer-to-type implements
	// io.Closer): ownership came from the caller, not this function.
	// Tracking the stored value alone avoids double-reporting and parameter
	// false positives.
	spill := map[ssa.Value]bool{}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if st, ok := instr.(*ssa.Store); ok {
				if alloc, ok := st.Addr.(*ssa.Alloc); ok {
					if implementsCloser(st.Val.Type()) {
						spill[alloc] = true
						continue
					}
					if parameterImplementsCloserOrPointer(st.Val) {
						spill[alloc] = true
					}
				}
			}
		}
	}

	valNames := sourceNames(fn)
	var diags []analysis.Diagnostic
	report := func(pos token.Pos, cleanup bool, name string) {
		message := "Close is not called"
		if cleanup {
			message = "Cleanup with Close is not called"
		}
		if name != "" {
			message = message + " on " + name
		}
		diags = append(diags, analysis.Diagnostic{Pos: pos, Message: message})
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			// A closer bound to a value (assigned, allocated, extracted, asserted)
			v := closerValueOrigin(instr)
			cleanup := false
			if v == nil {
				v = cleanupValueOrigin(instr, cleanupProducers)
				cleanup = v != nil
			}
			if v != nil {
				if spill[v] {
					continue // storage for a value already tracked
				}
				if isBorrowedPointerCloserOrigin(v) {
					continue // pointer closer borrowed from a parameter (e.g. w.(*os.File))
				}
				if !isHandled(v, wrapperProducers) {
					report(originPos(v), cleanup, valNames[v])
				}
				continue
			}
			// A closer result that is discarded and can never be closed
			// bare go/defer call, or a multi-value call whose returned closer is unused
			if pos, ok := discardedCloserResult(instr); ok {
				report(pos, false, valNames[v])
			}
		}
	}
	return diags
}

// cleanupValueOrigin returns a callback result whose producer is known to
// return a function that closes a resource captured by that producer.
func cleanupValueOrigin(instr ssa.Instruction, producers map[*ssa.Function]bool) ssa.Value {
	var call *ssa.Call
	var value ssa.Value
	switch item := instr.(type) {
	case *ssa.Call:
		call = item
		value = item
	case *ssa.Extract:
		call, _ = item.Tuple.(*ssa.Call)
		value = item
	}
	if call == nil || value == nil || !isCallbackType(value.Type()) {
		return nil
	}
	if producers[call.Common().StaticCallee()] {
		return value
	}
	return nil
}

func isCallbackType(t types.Type) bool {
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

// cleanupFunctionProducers identifies functions whose returned callback is a
// cleanup capability. This is intentionally limited to statically known
// producers so ordinary callbacks are not treated as cleanup obligations.
func cleanupFunctionProducers(functions []*ssa.Function) map[*ssa.Function]bool {
	producers := make(map[*ssa.Function]bool)
	for _, fn := range functions {
		results := fn.Signature.Results()
		hasCallback := false
		for i := 0; i < results.Len(); i++ {
			if isCallbackType(results.At(i).Type()) {
				hasCallback = true
				break
			}
		}
		if !hasCallback {
			continue
		}
		for _, block := range fn.Blocks {
			for _, instr := range block.Instrs {
				ret, ok := instr.(*ssa.Return)
				if !ok {
					continue
				}
				for _, result := range ret.Results {
					if isCallbackType(result.Type()) && callbackCloses(result, map[*ssa.Function]bool{}) {
						producers[fn] = true
						break
					}
				}
			}
		}
	}
	return producers
}

func callbackCloses(value ssa.Value, visited map[*ssa.Function]bool) bool {
	closure, ok := value.(*ssa.MakeClosure)
	if !ok {
		return false
	}
	fn, ok := closure.Fn.(*ssa.Function)
	if !ok || visited[fn] {
		return false
	}
	visited[fn] = true
	if fn.Blocks == nil {
		return false
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			if call, ok := instr.(ssa.CallInstruction); ok {
				common := call.Common()
				if common.Method != nil && common.Method.Name() == "Close" {
					return true
				}
				if callee, ok := common.Value.(*ssa.Function); ok && callee.Name() == "Close" && callee.Signature.Recv() != nil {
					return true
				}
			}
			if nested, ok := instr.(*ssa.MakeClosure); ok && callbackCloses(nested, visited) {
				return true
			}
		}
	}
	return false
}

// originPos returns the source position for a closer value
func originPos(v ssa.Value) token.Pos {
	if v.Pos() != token.NoPos {
		return v.Pos()
	}
	// ssa.Extract doesn't carry a position of its own. So return the one from the tuple.
	if ext, ok := v.(*ssa.Extract); ok {
		return ext.Tuple.Pos()
	}
	return token.NoPos
}

// closerValueOrigin returns the ssa.Value produced by instr that represents a
// freshly created io.Closer the current function is responsible for, or nil.
func closerValueOrigin(instr ssa.Instruction) ssa.Value {
	switch it := instr.(type) {
	case *ssa.Alloc:
		// Alloc.Type() is always *T. In SSA, both `var x T` (zero-value) and
		// `x := &T{}` (explicit allocation) appear as Alloc instructions.
		// Without source-level information, we can't distinguish them perfectly.
		// We treat all Allocs as potential allocations, which means
		// `var x io.Closer; use(&x)` will also be flagged as a leak
		if implementsCloser(it.Type()) {
			return it
		}
	case *ssa.Call:
		// A single closer return value (whether assigned or used as a bare
		// statement: both look identical after SSA lifting).
		// Skip no-op closer factories like io.NopCloser and transparent closer
		// wrappers, which do not introduce an independent close obligation.
		if implementsCloser(it.Type()) && !isNopCloser(it) && !isCloserWrapperCall(it.Common()) {
			return it
		}
	case *ssa.Extract:
		// One component of a multi-value result (e.g. os.Create's *os.File).
		if implementsCloser(it.Type()) {
			return it
		}
	case *ssa.TypeAssert:
		// z := y.(SomeCloser)
		if !it.CommaOk && implementsCloser(it.AssertedType) {
			return it
		}
	}
	return nil
}

// discardedCloserResult reports the position of a call whose io.Closer result is
// discarded and therefore can never be closed. This covers go/defer statements
// (whose results are always dropped) and multi-value calls whose closer
// component is never extracted. No-op closer factories are skipped.
func discardedCloserResult(instr ssa.Instruction) (token.Pos, bool) {
	switch it := instr.(type) {
	case *ssa.Go:
		if signatureReturnsCloser(it.Common()) && !isNopCloser(it) && !isCloserWrapperCall(it.Common()) {
			return it.Pos(), true
		}
	case *ssa.Defer:
		if signatureReturnsCloser(it.Common()) && !isNopCloser(it) && !isCloserWrapperCall(it.Common()) {
			return it.Pos(), true
		}
	case *ssa.Call:
		// Bare call statement with single-value closer result (no referrers)
		if implementsCloser(it.Type()) && !isNopCloser(it) && !isCloserWrapperCall(it.Common()) {
			refs := it.Referrers()
			if refs == nil || len(*refs) == 0 {
				return it.Pos(), true
			}
		}
		// Multi-value return. check for unextracted closer components
		tuple, ok := it.Type().(*types.Tuple)
		if !ok {
			return 0, false
		}
		for i := 0; i < tuple.Len(); i++ {
			if implementsCloser(tuple.At(i).Type()) && !hasExtract(it, i) {
				if !isNopCloser(it) && !isCloserWrapperCall(it.Common()) {
					return it.Pos(), true
				}
			}
		}
	}
	return 0, false
}

func signatureReturnsCloser(common *ssa.CallCommon) bool {
	results := common.Signature().Results()
	for i := 0; i < results.Len(); i++ {
		if implementsCloser(results.At(i).Type()) {
			return true
		}
	}
	return false
}

// hasExtract reports whether the multi-value call result at index is extracted
// by an Extract instruction. multi-value returns become tuples in ssa, and
// callers that want to use a specific component emit an Extract instruction at
// that index. If a closer result is never extracted, it was never retrieved,
// so it can never be closed (and should be flagged as an error).
func hasExtract(call *ssa.Call, index int) bool {
	refs := call.Referrers()
	if refs == nil {
		return false
	}
	for _, instr := range *refs {
		if ext, ok := instr.(*ssa.Extract); ok && ext.Index == index {
			return true
		}
	}
	return false
}

// isNopCloser reports whether a call or call instruction is to a known no-op
// closer factory (e.g. io.NopCloser), whose Close method does nothing and thus
// doesn't need to be invoked.
func isNopCloser(cc interface{}) bool {
	var common *ssa.CallCommon
	switch c := cc.(type) {
	case *ssa.Call:
		common = c.Common()
	case *ssa.Go:
		common = c.Common()
	case *ssa.Defer:
		common = c.Common()
	default:
		return false
	}
	return isNopCloserCall(common)
}

// todo: change this into a user configurable allowlist?
func isNopCloserCall(common *ssa.CallCommon) bool {
	// Allowlist of functions that return no-op closers.
	// Format: "package/path.FuncName"
	switch staticCalleeName(common) {
	case "io.NopCloser":
		return true
	}
	return false
}

// closerWrapperArgs lists transparent closer wrappers and the argument whose
// close obligation is represented by the result. Closing the result closes the
// argument; ignoring the result introduces no additional resource to close.
//
// External function bodies are unavailable to the analyzer's current
// per-package SSA pass, so this behavior cannot safely be inferred from a
// function's signature alone. This could be generalized by analyzing
// dependencies and exporting/importing analysis facts that describe which
// parameter's close obligation is represented by a function's result.
var closerWrapperArgs = map[string]int{
	"net/http.MaxBytesReader": 1,
}

func isCloserWrapperCall(common *ssa.CallCommon) bool {
	_, ok := closerWrapperArgs[staticCalleeName(common)]
	return ok
}

func wrappedCloserArg(common *ssa.CallCommon, wrapperProducers map[*ssa.Function]int) (ssa.Value, bool) {
	index, ok := closerWrapperArgs[staticCalleeName(common)]
	if !ok {
		if callee := common.StaticCallee(); callee != nil {
			index, ok = wrapperProducers[callee]
		}
	}
	if !ok || index >= len(common.Args) {
		return nil, false
	}
	return common.Args[index], true
}

func staticCalleeName(common *ssa.CallCommon) string {
	callee := common.StaticCallee()
	if callee == nil || callee.Pkg == nil {
		return ""
	}
	return callee.Pkg.Pkg.Path() + "." + callee.Name()
}

// closerWrapperProducers identifies functions whose closer result closes one of
// their closer-typed parameters, either by returning the parameter unchanged or
// by delegating Close on the result to that parameter.
func closerWrapperProducers(functions []*ssa.Function) map[*ssa.Function]int {
	producers := make(map[*ssa.Function]int)
	for _, fn := range functions {
		if idx, ok := transparentCloserWrapperParam(fn); ok {
			producers[fn] = idx
			continue
		}
		if idx, ok := delegatingCloserWrapperParam(fn, functions); ok {
			producers[fn] = idx
		}
	}
	return producers
}

func transparentCloserWrapperParam(fn *ssa.Function) (int, bool) {
	if fn.Blocks == nil {
		return 0, false
	}
	results := fn.Signature.Results()
	if results.Len() != 1 || !implementsCloser(results.At(0).Type()) {
		return 0, false
	}
	params := fn.Params
	if len(params) == 0 {
		return 0, false
	}
	var paramIndex int
	var found bool
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			ret, ok := instr.(*ssa.Return)
			if !ok {
				continue
			}
			if len(ret.Results) != 1 {
				return 0, false
			}
			idx, ok := parameterIndex(ret.Results[0], params)
			if !ok || !implementsCloser(params[idx].Type()) {
				return 0, false
			}
			if found && idx != paramIndex {
				return 0, false
			}
			paramIndex = idx
			found = true
		}
	}
	return paramIndex, found
}

func parameterIndex(v ssa.Value, params []*ssa.Parameter) (int, bool) {
	for {
		switch vv := v.(type) {
		case *ssa.Parameter:
			for i, p := range params {
				if p == vv {
					return i, true
				}
			}
			return 0, false
		case *ssa.MakeInterface:
			v = vv.X
		case *ssa.ChangeInterface:
			v = vv.X
		case *ssa.Convert:
			v = vv.X
		case *ssa.UnOp:
			if vv.Op != token.MUL {
				return 0, false
			}
			v = vv.X
		default:
			return 0, false
		}
	}
}

// delegatingCloserWrapperParam reports whether fn returns a closer that
// forwards its Close method to one of fn's closer-typed parameters.
func delegatingCloserWrapperParam(fn *ssa.Function, functions []*ssa.Function) (int, bool) {
	if fn.Blocks == nil {
		return 0, false
	}
	results := fn.Signature.Results()
	if results.Len() != 1 || !implementsCloser(results.At(0).Type()) {
		return 0, false
	}
	if len(fn.Params) == 0 {
		return 0, false
	}

	var paramIndex, fieldIndex int
	var aggregate *ssa.Alloc
	var found bool
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			store, ok := instr.(*ssa.Store)
			if !ok {
				continue
			}
			fieldAddr, ok := store.Addr.(*ssa.FieldAddr)
			if !ok {
				continue
			}
			alloc, ok := aggregateAlloc(fieldAddr.X)
			if !ok {
				continue
			}
			idx, ok := parameterIndex(store.Val, fn.Params)
			if !ok || !implementsCloser(fn.Params[idx].Type()) {
				continue
			}
			if found && (paramIndex != idx || fieldIndex != fieldAddr.Field || aggregate != alloc) {
				return 0, false
			}
			paramIndex = idx
			fieldIndex = fieldAddr.Field
			aggregate = alloc
			found = true
		}
	}
	if !found {
		return 0, false
	}
	for _, block := range fn.Blocks {
		for _, instr := range block.Instrs {
			ret, ok := instr.(*ssa.Return)
			if !ok {
				continue
			}
			if len(ret.Results) != 1 || !returnsAggregate(ret.Results[0], aggregate) {
				return 0, false
			}
		}
	}
	if !closeMethodDelegatesToField(functions, aggregate.Type(), fieldIndex) {
		return 0, false
	}
	return paramIndex, true
}

func aggregateAlloc(v ssa.Value) (*ssa.Alloc, bool) {
	for {
		switch vv := v.(type) {
		case *ssa.Alloc:
			return vv, true
		case *ssa.UnOp:
			if vv.Op != token.MUL {
				return nil, false
			}
			v = vv.X
		default:
			return nil, false
		}
	}
}

func returnsAggregate(v ssa.Value, alloc *ssa.Alloc) bool {
	for {
		switch vv := v.(type) {
		case *ssa.MakeInterface:
			v = vv.X
		case *ssa.ChangeInterface:
			v = vv.X
		case *ssa.Convert:
			v = vv.X
		default:
			a, ok := aggregateAlloc(v)
			return ok && a == alloc
		}
	}
}

func closeMethodDelegatesToField(functions []*ssa.Function, aggregateType types.Type, fieldIndex int) bool {
	receiverType := aggregateType
	if _, ok := receiverType.(*types.Pointer); !ok {
		receiverType = types.NewPointer(aggregateType)
	}
	for _, closeFn := range functions {
		if closeFn.Signature.Recv() == nil || closeFn.Name() != "Close" || closeFn.Blocks == nil {
			continue
		}
		if !types.Identical(closeFn.Signature.Recv().Type(), receiverType) {
			continue
		}
		recv := closeFn.Params[0]
		for _, block := range closeFn.Blocks {
			for _, instr := range block.Instrs {
				call, ok := instr.(ssa.CallInstruction)
				if !ok || !call.Common().IsInvoke() || call.Common().Method.Name() != "Close" {
					continue
				}
				if closesViaReceiverField(call.Common().Value, recv, fieldIndex) {
					return true
				}
			}
		}
		return false
	}
	return false
}

func closesViaReceiverField(v ssa.Value, recv ssa.Value, fieldIndex int) bool {
	seen := map[ssa.Value]bool{}
	var trace func(v ssa.Value) bool
	trace = func(v ssa.Value) bool {
		if seen[v] {
			return false
		}
		seen[v] = true
		switch vv := v.(type) {
		case *ssa.FieldAddr:
			return vv.Field == fieldIndex && fieldReceiver(vv.X, recv)
		case *ssa.Field:
			return vv.Field == fieldIndex && fieldReceiver(vv.X, recv)
		case *ssa.UnOp:
			return trace(vv.X)
		case *ssa.MakeInterface:
			return trace(vv.X)
		case *ssa.ChangeInterface:
			return trace(vv.X)
		default:
			return false
		}
	}
	return trace(v)
}

func wrapperValueIdentity(v ssa.Value) ssa.Value {
	for {
		switch vv := v.(type) {
		case *ssa.MakeInterface:
			v = vv.X
		case *ssa.ChangeInterface:
			v = vv.X
		default:
			return v
		}
	}
}

func fieldReceiver(base, recv ssa.Value) bool {
	if base == recv {
		return true
	}
	if un, ok := base.(*ssa.UnOp); ok && un.Op == token.MUL && un.X == recv {
		return true
	}
	return false
}

// isHandled reports whether the closer value is closed or its ownership escapes
// the current function, by walking the value's referrers
func isHandled(root ssa.Value, wrapperProducers map[*ssa.Function]int) bool {
	visited := map[ssa.Value]bool{}
	var walk func(v ssa.Value) bool

	// storeEscapes reports whether storing the tracked value into addr transfers
	// ownership away from the current function: either into a location that
	// outlives it (a global, parameter, receiver field, captured variable, or a
	// heap object obtained elsewhere), or into a local aggregate that is itself
	// closed, returned or captured. A store into a purely local aggregate that is
	// only handed to another function is NOT an escape, consistent with the
	// convention that a callee does not close what it receives.
	storeEscapes := func(addr ssa.Value) bool {
		base := addr
		for {
			switch a := base.(type) {
			case *ssa.FieldAddr:
				base = a.X
				continue
			case *ssa.IndexAddr:
				base = a.X
				continue
			}
			break
		}
		if _, ok := base.(*ssa.Alloc); ok {
			return walk(base) // local aggregate: handled only if it escapes/closes
		}
		return true // global / parameter / receiver / captured / heap object
	}

	walk = func(v ssa.Value) bool {
		if visited[v] {
			return false
		}
		visited[v] = true
		// Closing the wrapped argument also satisfies a wrapper call result.
		if call, ok := v.(*ssa.Call); ok {
			if wrapped, ok := wrappedCloserArg(call.Common(), wrapperProducers); ok {
				if walk(wrapperValueIdentity(wrapped)) {
					return true
				}
			}
		}
		refs := v.Referrers()
		if refs == nil {
			return false
		}
		for _, instr := range *refs {
			switch it := instr.(type) {
			case ssa.CallInstruction:
				// Close invoked on v, or v captured by a deferred/go closure.
				if isCloseCall(it.Common(), v) {
					return true
				}
				// A transparent wrapper transfers this value's close obligation
				// to its result. Follow that result so closing or returning the
				// wrapper also handles the wrapped closer.
				if wrapped, ok := wrappedCloserArg(it.Common(), wrapperProducers); ok && wrapperValueIdentity(wrapped) == wrapperValueIdentity(v) {
					if result, ok := instr.(ssa.Value); ok && walk(result) {
						return true
					}
				}
				// v is being invoked as a function value (e.g. a bound method value or
				// an anonymous closure that captures the closer). Conservatively treat
				// any invocation as closing the captured value.
				if isFunctionValueInvocation(it.Common(), v) {
					return true
				}
				/*
					// v is a closure/function value passed as a callback argument.
					// The callee may invoke it, which would execute the Close call captured
					// inside (e.g. tCleanup(func() { a.Close() })). Ownership is considered
					// transferred once the closure escapes to an external callee.
					if _, ok := v.Type().Underlying().(*types.Signature); ok {
						for _, arg := range it.Common().Args {
							if arg == v {
								return true
							}
						}
					}
				*/
			case *ssa.Return:
				return true // returned to the caller
			case *ssa.Store:
				if it.Val == v && storeEscapes(it.Addr) {
					return true // ownership moved to a persistent owner
				}
			case *ssa.MakeClosure:
				// A closure that captures the value. Follow the closure through
				// its referrers to see if it's invoked or stored/returned.
				if walk(it) {
					return true
				}
			case *ssa.TypeAssert:
				// A type assertion v.(T) extracts v as type T.
				// If T implements Closer, the extracted result is tracked separately,
				// and ownership of v transfers to that result (so v is handled).
				// If T does not implement Closer, the assertion doesn't extract a
				// closer, so v itself remains unhandled.
				if implementsCloser(it.AssertedType) {
					return true // ownership transferred to extracted closer
				}
			case *ssa.MakeInterface:
				if walk(it) {
					return true
				}
			case *ssa.ChangeType:
				if walk(it) {
					return true
				}
			case *ssa.ChangeInterface:
				if walk(it) {
					return true
				}
			case *ssa.Convert:
				if walk(it) {
					return true
				}
			case *ssa.UnOp:
				if walk(it) {
					return true // load of a value copy
				}
			case *ssa.Phi:
				if walk(it) {
					return true
				}
			case *ssa.FieldAddr:
				if walk(it) {
					return true // reached via a field of a tracked aggregate
				}
			case *ssa.IndexAddr:
				if walk(it) {
					return true // reached via an element of a tracked aggregate
				}
			case *ssa.Slice:
				if walk(it) {
					return true // aggregate re-sliced (e.g. before return)
				}
			}
		}
		return false
	}
	return walk(root)
}

func isFunctionValueInvocation(common *ssa.CallCommon, value ssa.Value) bool {
	if common.IsInvoke() || !isCallbackType(value.Type()) {
		return false
	}
	if common.Value == value {
		return true
	}
	return types.Identical(common.Signature(), value.Type())
}

// isCloseCall reports whether common is a call to Close with v as its receiver.
func isCloseCall(common *ssa.CallCommon, v ssa.Value) bool {
	if common.IsInvoke() {
		return common.Method.Name() == "Close" && common.Value == v
	}
	if fn, ok := common.Value.(*ssa.Function); ok {
		return fn.Signature.Recv() != nil && fn.Name() == "Close" && len(common.Args) > 0 && common.Args[0] == v
	}
	return false
}

func implementsCloser(t types.Type) bool {
	return types.Implements(t, closerType)
}

func parameterImplementsCloserOrPointer(v ssa.Value) bool {
	p, ok := v.(*ssa.Parameter)
	if !ok {
		return false
	}
	t := p.Type()
	if implementsCloser(t) {
		return true
	}
	if _, isPtr := t.(*types.Pointer); isPtr {
		return false
	}
	return implementsCloser(types.NewPointer(t))
}

func assertedTypeIsCloserPointer(t types.Type) bool {
	_, ok := t.(*types.Pointer)
	if !ok {
		return false
	}
	return implementsCloser(t)
}

// isBorrowedPointerCloserOrigin reports a closer value that only unwraps a pointer
// closer from a caller-owned interface parameter (e.g. w.(*os.File) where w is io.Writer).
func isBorrowedPointerCloserOrigin(v ssa.Value) bool {
	ext, ok := v.(*ssa.Extract)
	if !ok {
		return false
	}
	return isBorrowedPointerCloserExtract(ext)
}

func isBorrowedPointerCloserExtract(ext *ssa.Extract) bool {
	if ext.Index != 0 {
		return false
	}
	ta, ok := ext.Tuple.(*ssa.TypeAssert)
	if !ok {
		return false
	}
	if !assertedTypeIsCloserPointer(ta.AssertedType) {
		return false
	}
	if implementsCloser(ta.X.Type()) {
		return false
	}
	return valueFlowsFromParameter(ta.X)
}

func valueFlowsFromParameter(v ssa.Value) bool {
	visited := map[ssa.Value]bool{}
	var walk func(v ssa.Value) bool
	walk = func(v ssa.Value) bool {
		if v == nil || visited[v] {
			return false
		}
		visited[v] = true
		switch vv := v.(type) {
		case *ssa.Parameter:
			return true
		case *ssa.MakeInterface:
			return walk(vv.X)
		case *ssa.ChangeInterface:
			return walk(vv.X)
		case *ssa.Convert:
			return walk(vv.X)
		case *ssa.UnOp:
			return walk(vv.X)
		case *ssa.Phi:
			for _, edge := range vv.Edges {
				if walk(edge) {
					return true
				}
			}
			return false
		case *ssa.Alloc:
			refs := v.Referrers()
			if refs == nil {
				return false
			}
			for _, instr := range *refs {
				switch it := instr.(type) {
				case *ssa.Store:
					if it.Addr == v && walk(it.Val) {
						return true
					}
				case *ssa.UnOp:
					if walk(it) {
						return true
					}
				}
			}
			return false
		case *ssa.Call, *ssa.Extract:
			return false
		default:
			return false
		}
	}
	return walk(v)
}
