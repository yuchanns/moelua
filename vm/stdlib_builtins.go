package vm

import "math"

// Immutable process-wide table of Lua 5.5.1 standard library builtins (1-based index).
// Populated exclusively during package init(); never mutated at runtime, requiring zero locks
// or atomics across concurrent States.
var (
	staticNatives     = []*NativeFunc{nil} // index 0 is unused sentinel
	staticMathSqrtIdx uint32
	staticMathAbsIdx  uint32
)

func initStaticNative(nf *NativeFunc) *NativeFunc {
	idx := uint32(len(staticNatives))
	nf.staticIdx = idx
	staticNatives = append(staticNatives, nf)
	switch nf.Intrinsic {
	case intrMathSqrt:
		staticMathSqrtIdx = idx
	case intrMathAbs:
		staticMathAbsIdx = idx
	}
	return nf
}

func lookupStaticNative(idx uint32) *NativeFunc {
	if int(idx) < len(staticNatives) {
		return staticNatives[idx]
	}
	return nil
}

func staticNativeValue(idx uint32) Value {
	return Value{bits: uint64(idx), tag: tagStaticNative}
}

func (s *State) registerStdFunc(tbl *Table, nf *NativeFunc) {
	if s.memExceeded {
		return
	}
	tbl.RawSetStr(s, s.intern.Intern(nf.Name), staticNativeValue(nf.staticIdx))
}

// Package-level immutable stdlib builtin descriptors.
var (
	// Base library
	stdBuiltinPrint          = initStaticNative(&NativeFunc{Name: "print", Fn: nativePrint})
	stdBuiltinAssert         = initStaticNative(&NativeFunc{Name: "assert", Fn: nativeAssert})
	stdBuiltinError          = initStaticNative(&NativeFunc{Name: "error", Fn: nativeError})
	stdBuiltinPCall          = initStaticNative(&NativeFunc{Name: "pcall", Fn: nativePCall, Intrinsic: intrPCall})
	stdBuiltinXPCall         = initStaticNative(&NativeFunc{Name: "xpcall", Fn: nativeXPCall, Intrinsic: intrXPCall})
	stdBuiltinType           = initStaticNative(&NativeFunc{Name: "type", Fn: nativeType, Intrinsic: intrType})
	stdBuiltinToString       = initStaticNative(&NativeFunc{Name: "tostring", Fn: nativeToString})
	stdBuiltinToNumber       = initStaticNative(&NativeFunc{Name: "tonumber", Fn: nativeToNumber})
	stdBuiltinSelect         = initStaticNative(&NativeFunc{Name: "select", Fn: nativeSelect, Intrinsic: intrSelect})
	stdBuiltinRawGet         = initStaticNative(&NativeFunc{Name: "rawget", Fn: nativeRawGet, Intrinsic: intrRawGet})
	stdBuiltinRawSet         = initStaticNative(&NativeFunc{Name: "rawset", Fn: nativeRawSet, Intrinsic: intrRawSet})
	stdBuiltinRawEqual       = initStaticNative(&NativeFunc{Name: "rawequal", Fn: nativeRawEqual})
	stdBuiltinRawLen         = initStaticNative(&NativeFunc{Name: "rawlen", Fn: nativeRawLen, Intrinsic: intrRawLen})
	stdBuiltinSetMetatable   = initStaticNative(&NativeFunc{Name: "setmetatable", Fn: nativeSetMetatable})
	stdBuiltinGetMetatable   = initStaticNative(&NativeFunc{Name: "getmetatable", Fn: nativeGetMetatable})
	stdBuiltinCollectGarbage = initStaticNative(&NativeFunc{Name: "collectgarbage", Fn: nativeCollectGarbage})
	stdBuiltinNext           = initStaticNative(&NativeFunc{Name: "next", Fn: nativeNext, Intrinsic: intrNext})
	stdBuiltinIPairsIter     = initStaticNative(&NativeFunc{Name: "ipairs_iter", Fn: nativeIPairsIter, Intrinsic: intrIPairsIter})
	stdBuiltinPairs          = initStaticNative(&NativeFunc{Name: "pairs", Fn: nativePairs, Intrinsic: intrPairs})
	stdBuiltinIPairs         = initStaticNative(&NativeFunc{Name: "ipairs", Fn: nativeIPairs})
	stdBuiltinWarn           = initStaticNative(&NativeFunc{Name: "warn", Fn: nativeWarn})
	stdBuiltinLoad           = initStaticNative(&NativeFunc{Name: "load", Fn: nativeLoad})
	stdBuiltinLoadFile       = initStaticNative(&NativeFunc{Name: "loadfile", Fn: nativeLoadFile})
	stdBuiltinDoFile         = initStaticNative(&NativeFunc{Name: "dofile", Fn: nativeDoFile, Intrinsic: intrDoFile})

	// Math library
	stdBuiltinMathFloor      = initStaticNative(&NativeFunc{Name: "floor", Fn: nativeMathFloor, Intrinsic: intrMathFloor})
	stdBuiltinMathCeil       = initStaticNative(&NativeFunc{Name: "ceil", Fn: nativeMathCeil, Intrinsic: intrMathCeil})
	stdBuiltinMathAbs        = initStaticNative(&NativeFunc{Name: "abs", Fn: nativeMathAbs, Intrinsic: intrMathAbs})
	stdBuiltinMathSqrt       = initStaticNative(&NativeFunc{Name: "sqrt", Fn: nativeMathSqrt, Intrinsic: intrMathSqrt})
	stdBuiltinMathSin        = initStaticNative(&NativeFunc{Name: "sin", Fn: nativeMathSin, Intrinsic: intrMathSin})
	stdBuiltinMathCos        = initStaticNative(&NativeFunc{Name: "cos", Fn: nativeMathCos, Intrinsic: intrMathCos})
	stdBuiltinMathTan        = initStaticNative(&NativeFunc{Name: "tan", Fn: nativeMathUnaryFloat(math.Tan)})
	stdBuiltinMathAsin       = initStaticNative(&NativeFunc{Name: "asin", Fn: nativeMathUnaryFloat(math.Asin)})
	stdBuiltinMathAcos       = initStaticNative(&NativeFunc{Name: "acos", Fn: nativeMathUnaryFloat(math.Acos)})
	stdBuiltinMathAtan       = initStaticNative(&NativeFunc{Name: "atan", Fn: nativeMathAtan})
	stdBuiltinMathDeg        = initStaticNative(&NativeFunc{Name: "deg", Fn: nativeMathUnaryFloat(func(x float64) float64 { return x * (180.0 / math.Pi) })})
	stdBuiltinMathRad        = initStaticNative(&NativeFunc{Name: "rad", Fn: nativeMathUnaryFloat(func(x float64) float64 { return x * (math.Pi / 180.0) })})
	stdBuiltinMathExp        = initStaticNative(&NativeFunc{Name: "exp", Fn: nativeMathUnaryFloat(math.Exp)})
	stdBuiltinMathLog        = initStaticNative(&NativeFunc{Name: "log", Fn: nativeMathLog})
	stdBuiltinMathFmod       = initStaticNative(&NativeFunc{Name: "fmod", Fn: nativeMathFmod})
	stdBuiltinMathModf       = initStaticNative(&NativeFunc{Name: "modf", Fn: nativeMathModf})
	stdBuiltinMathFrexp      = initStaticNative(&NativeFunc{Name: "frexp", Fn: nativeMathFrexp})
	stdBuiltinMathLdexp      = initStaticNative(&NativeFunc{Name: "ldexp", Fn: nativeMathLdexp})
	stdBuiltinMathMin        = initStaticNative(&NativeFunc{Name: "min", Fn: nativeMathMin, Intrinsic: intrMathMin})
	stdBuiltinMathMax        = initStaticNative(&NativeFunc{Name: "max", Fn: nativeMathMax, Intrinsic: intrMathMax})
	stdBuiltinMathToInteger  = initStaticNative(&NativeFunc{Name: "tointeger", Fn: nativeMathToInteger})
	stdBuiltinMathType       = initStaticNative(&NativeFunc{Name: "type", Fn: nativeMathType})
	stdBuiltinMathUlt        = initStaticNative(&NativeFunc{Name: "ult", Fn: nativeMathUlt})
	stdBuiltinMathRandom     = initStaticNative(&NativeFunc{Name: "random", Fn: nativeMathRandom})
	stdBuiltinMathRandomSeed = initStaticNative(&NativeFunc{Name: "randomseed", Fn: nativeMathRandomSeed})

	// Table library
	stdBuiltinTableCreate = initStaticNative(&NativeFunc{Name: "create", Fn: nativeTableCreate})
	stdBuiltinTableInsert = initStaticNative(&NativeFunc{Name: "insert", Fn: nativeTableInsert, Intrinsic: intrTableInsert})
	stdBuiltinTableRemove = initStaticNative(&NativeFunc{Name: "remove", Fn: nativeTableRemove, Intrinsic: intrTableRemove})
	stdBuiltinTableConcat = initStaticNative(&NativeFunc{Name: "concat", Fn: nativeTableConcat})
	stdBuiltinTableMove   = initStaticNative(&NativeFunc{Name: "move", Fn: nativeTableMove})
	stdBuiltinTablePack   = initStaticNative(&NativeFunc{Name: "pack", Fn: nativeTablePack})
	stdBuiltinTableUnpack = initStaticNative(&NativeFunc{Name: "unpack", Fn: nativeTableUnpack})
	stdBuiltinTableSort   = initStaticNative(&NativeFunc{Name: "sort", Fn: nativeTableSort})

	// String library & string arithmetic metamethods
	stdBuiltinStringLen      = initStaticNative(&NativeFunc{Name: "len", Fn: nativeStringLen, Intrinsic: intrStringLen})
	stdBuiltinStringByte     = initStaticNative(&NativeFunc{Name: "byte", Fn: nativeStringByte, Intrinsic: intrStringByte})
	stdBuiltinStringChar     = initStaticNative(&NativeFunc{Name: "char", Fn: nativeStringChar})
	stdBuiltinStringSub      = initStaticNative(&NativeFunc{Name: "sub", Fn: nativeStringSub})
	stdBuiltinStringRep      = initStaticNative(&NativeFunc{Name: "rep", Fn: nativeStringRep})
	stdBuiltinStringReverse  = initStaticNative(&NativeFunc{Name: "reverse", Fn: nativeStringReverse})
	stdBuiltinStringLower    = initStaticNative(&NativeFunc{Name: "lower", Fn: nativeStringLower})
	stdBuiltinStringUpper    = initStaticNative(&NativeFunc{Name: "upper", Fn: nativeStringUpper})
	stdBuiltinStringFormat   = initStaticNative(&NativeFunc{Name: "format", Fn: nativeStringFormatStdlib})
	stdBuiltinStringFind     = initStaticNative(&NativeFunc{Name: "find", Fn: nativeStringFind})
	stdBuiltinStringMatch    = initStaticNative(&NativeFunc{Name: "match", Fn: nativeStringMatch})
	stdBuiltinStringGMatch   = initStaticNative(&NativeFunc{Name: "gmatch", Fn: nativeStringGMatch})
	stdBuiltinStringGSub     = initStaticNative(&NativeFunc{Name: "gsub", Fn: nativeStringGSub})
	stdBuiltinStringPack     = initStaticNative(&NativeFunc{Name: "pack", Fn: nativeStringPack})
	stdBuiltinStringUnpack   = initStaticNative(&NativeFunc{Name: "unpack", Fn: nativeStringUnpack})
	stdBuiltinStringPackSize = initStaticNative(&NativeFunc{Name: "packsize", Fn: nativeStringPackSize})
	stdBuiltinStringDump     = initStaticNative(&NativeFunc{Name: "dump", Fn: nativeStringDump})

	stdBuiltinStrAdd  = initStaticNative(&NativeFunc{Name: "__add", Fn: makeStrBinArith(TMAdd, "add", func(a, b int64) (int64, error) { return a + b, nil }, func(a, b float64) float64 { return a + b }, false)})
	stdBuiltinStrSub  = initStaticNative(&NativeFunc{Name: "__sub", Fn: makeStrBinArith(TMSub, "sub", func(a, b int64) (int64, error) { return a - b, nil }, func(a, b float64) float64 { return a - b }, false)})
	stdBuiltinStrMul  = initStaticNative(&NativeFunc{Name: "__mul", Fn: makeStrBinArith(TMMul, "mul", func(a, b int64) (int64, error) { return a * b, nil }, func(a, b float64) float64 { return a * b }, false)})
	stdBuiltinStrMod  = initStaticNative(&NativeFunc{Name: "__mod", Fn: makeStrBinArith(TMMod, "mod", IntMod, FloatMod, false)})
	stdBuiltinStrPow  = initStaticNative(&NativeFunc{Name: "__pow", Fn: makeStrBinArith(TMPow, "pow", nil, math.Pow, true)})
	stdBuiltinStrDiv  = initStaticNative(&NativeFunc{Name: "__div", Fn: makeStrBinArith(TMDiv, "div", nil, func(a, b float64) float64 { return a / b }, true)})
	stdBuiltinStrIDiv = initStaticNative(&NativeFunc{Name: "__idiv", Fn: makeStrBinArith(TMIDiv, "idiv", IntDiv, func(a, b float64) float64 { return math.Floor(a / b) }, false)})
	stdBuiltinStrUnm  = initStaticNative(&NativeFunc{Name: "__unm", Fn: nativeStrUnm})

	// UTF8 library
	stdBuiltinUTF8Char      = initStaticNative(&NativeFunc{Name: "char", Fn: nativeUTF8Char})
	stdBuiltinUTF8Codepoint = initStaticNative(&NativeFunc{Name: "codepoint", Fn: nativeUTF8Codepoint})
	stdBuiltinUTF8Len       = initStaticNative(&NativeFunc{Name: "len", Fn: nativeUTF8Len})
	stdBuiltinUTF8Codes     = initStaticNative(&NativeFunc{Name: "codes", Fn: nativeUTF8Codes})
	stdBuiltinUTF8Offset    = initStaticNative(&NativeFunc{Name: "offset", Fn: nativeUTF8Offset})

	// Package library & searchers
	stdBuiltinSearcherPreload   = initStaticNative(&NativeFunc{Name: "searcher_preload", Fn: nativeSearcherPreload})
	stdBuiltinSearcherLua       = initStaticNative(&NativeFunc{Name: "searcher_lua", Fn: nativeSearcherLua})
	stdBuiltinSearcherC         = initStaticNative(&NativeFunc{Name: "searcher_c", Fn: nativeSearcherC})
	stdBuiltinSearcherCRoot     = initStaticNative(&NativeFunc{Name: "searcher_croot", Fn: nativeSearcherCroot})
	stdBuiltinPackageSearchPath = initStaticNative(&NativeFunc{Name: "searchpath", Fn: nativePackageSearchPath})
	stdBuiltinPackageLoadLib    = initStaticNative(&NativeFunc{Name: "loadlib", Fn: nativePackageLoadLib})
	stdBuiltinRequire           = initStaticNative(&NativeFunc{Name: "require", Fn: nativeRequire})

	// Coroutine library
	stdBuiltinCoroCreate      = initStaticNative(&NativeFunc{Name: "create", Fn: nativeCoroCreate})
	stdBuiltinCoroResume      = initStaticNative(&NativeFunc{Name: "resume", Fn: nativeCoroResume})
	stdBuiltinCoroYield       = initStaticNative(&NativeFunc{Name: "yield", Fn: nativeCoroYield})
	stdBuiltinCoroStatus      = initStaticNative(&NativeFunc{Name: "status", Fn: nativeCoroStatus})
	stdBuiltinCoroRunning     = initStaticNative(&NativeFunc{Name: "running", Fn: nativeCoroRunning})
	stdBuiltinCoroIsYieldable = initStaticNative(&NativeFunc{Name: "isyieldable", Fn: nativeCoroIsYieldable})
	stdBuiltinCoroWrap        = initStaticNative(&NativeFunc{Name: "wrap", Fn: nativeCoroWrap})
	stdBuiltinCoroClose       = initStaticNative(&NativeFunc{Name: "close", Fn: nativeCoroClose})

	// IO library & file handle methods
	stdBuiltinFileRead     = initStaticNative(&NativeFunc{Name: "read", Fn: nativeFileRead})
	stdBuiltinFileWrite    = initStaticNative(&NativeFunc{Name: "write", Fn: nativeFileWrite})
	stdBuiltinFileClose    = initStaticNative(&NativeFunc{Name: "close", Fn: nativeFileClose})
	stdBuiltinFileFlush    = initStaticNative(&NativeFunc{Name: "flush", Fn: nativeFileFlush})
	stdBuiltinFileSeek     = initStaticNative(&NativeFunc{Name: "seek", Fn: nativeFileSeek})
	stdBuiltinFileLines    = initStaticNative(&NativeFunc{Name: "lines", Fn: nativeFileLines})
	stdBuiltinFileSetvbuf  = initStaticNative(&NativeFunc{Name: "setvbuf", Fn: nativeFileSetvbuf})
	stdBuiltinFileToString = initStaticNative(&NativeFunc{Name: "__tostring", Fn: nativeFileToString})
	stdBuiltinFileGCClose  = initStaticNative(&NativeFunc{Name: "__close", Fn: nativeFileGCClose})
	stdBuiltinFileGC       = initStaticNative(&NativeFunc{Name: "__gc", Fn: nativeFileGCClose})
	stdBuiltinIOOpen       = initStaticNative(&NativeFunc{Name: "open", Fn: nativeIOOpen})
	stdBuiltinIOClose      = initStaticNative(&NativeFunc{Name: "close", Fn: nativeIOClose})
	stdBuiltinIOInput      = initStaticNative(&NativeFunc{Name: "input", Fn: nativeIOInput})
	stdBuiltinIOOutput     = initStaticNative(&NativeFunc{Name: "output", Fn: nativeIOOutput})
	stdBuiltinIORead       = initStaticNative(&NativeFunc{Name: "read", Fn: nativeIORead})
	stdBuiltinIOWrite      = initStaticNative(&NativeFunc{Name: "write", Fn: nativeIOWrite})
	stdBuiltinIOFlush      = initStaticNative(&NativeFunc{Name: "flush", Fn: nativeIOFlush})
	stdBuiltinIOLines      = initStaticNative(&NativeFunc{Name: "lines", Fn: nativeIOLines})
	stdBuiltinIOTmpfile    = initStaticNative(&NativeFunc{Name: "tmpfile", Fn: nativeIOTmpfile})
	stdBuiltinIOType       = initStaticNative(&NativeFunc{Name: "type", Fn: nativeIOType})
	stdBuiltinIOPopen      = initStaticNative(&NativeFunc{Name: "popen", Fn: nativeIOPopen})

	// OS library
	stdBuiltinOSClock     = initStaticNative(&NativeFunc{Name: "clock", Fn: nativeOSClock})
	stdBuiltinOSTime      = initStaticNative(&NativeFunc{Name: "time", Fn: nativeOSTime})
	stdBuiltinOSDiffTime  = initStaticNative(&NativeFunc{Name: "difftime", Fn: nativeOSDiffTime})
	stdBuiltinOSDate      = initStaticNative(&NativeFunc{Name: "date", Fn: nativeOSDate})
	stdBuiltinOSGetEnv    = initStaticNative(&NativeFunc{Name: "getenv", Fn: nativeOSGetEnv})
	stdBuiltinOSRemove    = initStaticNative(&NativeFunc{Name: "remove", Fn: nativeOSRemove})
	stdBuiltinOSRename    = initStaticNative(&NativeFunc{Name: "rename", Fn: nativeOSRename})
	stdBuiltinOSTmpName   = initStaticNative(&NativeFunc{Name: "tmpname", Fn: nativeOSTmpName})
	stdBuiltinOSSetLocale = initStaticNative(&NativeFunc{Name: "setlocale", Fn: nativeOSSetLocale})
	stdBuiltinOSExecute   = initStaticNative(&NativeFunc{Name: "execute", Fn: nativeOSExecute})
	stdBuiltinOSExit      = initStaticNative(&NativeFunc{Name: "exit", Fn: nativeOSExit})

	// Debug library (initialized in init() to avoid package-level var reference cycles)
	stdBuiltinDebugGetInfo       *NativeFunc
	stdBuiltinDebugTraceback     *NativeFunc
	stdBuiltinDebugGetLocal      *NativeFunc
	stdBuiltinDebugSetLocal      *NativeFunc
	stdBuiltinDebugGetUpvalue    = initStaticNative(&NativeFunc{Name: "getupvalue", Fn: nativeDebugGetUpvalue})
	stdBuiltinDebugSetUpvalue    = initStaticNative(&NativeFunc{Name: "setupvalue", Fn: nativeDebugSetUpvalue})
	stdBuiltinDebugUpvalueID     = initStaticNative(&NativeFunc{Name: "upvalueid", Fn: nativeDebugUpvalueID})
	stdBuiltinDebugUpvalueJoin   = initStaticNative(&NativeFunc{Name: "upvaluejoin", Fn: nativeDebugUpvalueJoin})
	stdBuiltinDebugGetMetatable  = initStaticNative(&NativeFunc{Name: "getmetatable", Fn: nativeDebugGetMetatable})
	stdBuiltinDebugSetMetatable  = initStaticNative(&NativeFunc{Name: "setmetatable", Fn: nativeDebugSetMetatable})
	stdBuiltinDebugGetRegistry   = initStaticNative(&NativeFunc{Name: "getregistry", Fn: nativeDebugGetRegistry})
	stdBuiltinDebugGetUserValue  = initStaticNative(&NativeFunc{Name: "getuservalue", Fn: nativeDebugGetUserValue})
	stdBuiltinDebugSetUserValue  = initStaticNative(&NativeFunc{Name: "setuservalue", Fn: nativeDebugSetUserValue})
	stdBuiltinDebugSetHook       *NativeFunc
	stdBuiltinDebugGetHook       = initStaticNative(&NativeFunc{Name: "gethook", Fn: nativeDebugGetHook})
	stdBuiltinDebugDebug         = initStaticNative(&NativeFunc{Name: "debug", Fn: nativeDebugDebug})

	// Preload loaders
	stdPreloadBase        = initStaticNative(&NativeFunc{Name: "luaopen_base", Fn: nativePreloadBase})
	stdPreloadBaseFull    = initStaticNative(&NativeFunc{Name: "luaopen_base", Fn: nativePreloadBaseFull})
	stdPreloadPackage     = initStaticNative(&NativeFunc{Name: "luaopen_package", Fn: nativePreloadPackage})
	stdPreloadPackageSafe = initStaticNative(&NativeFunc{Name: "luaopen_package", Fn: nativePreloadPackageSafe})
	stdPreloadCoroutine   = initStaticNative(&NativeFunc{Name: "luaopen_coroutine", Fn: nativePreloadCoroutine})
	stdPreloadString      = initStaticNative(&NativeFunc{Name: "luaopen_string", Fn: nativePreloadString})
	stdPreloadUTF8        = initStaticNative(&NativeFunc{Name: "luaopen_utf8", Fn: nativePreloadUTF8})
	stdPreloadTable       = initStaticNative(&NativeFunc{Name: "luaopen_table", Fn: nativePreloadTable})
	stdPreloadMath        = initStaticNative(&NativeFunc{Name: "luaopen_math", Fn: nativePreloadMath})
	stdPreloadIO          = initStaticNative(&NativeFunc{Name: "luaopen_io", Fn: nativePreloadIO})
	stdPreloadOS          = initStaticNative(&NativeFunc{Name: "luaopen_os", Fn: nativePreloadOS})
	stdPreloadDebug       = initStaticNative(&NativeFunc{Name: "luaopen_debug", Fn: nativePreloadDebug})
)

func init() {
	stdBuiltinDebugGetInfo = initStaticNative(&NativeFunc{Name: "getinfo", Fn: nativeDebugGetInfo})
	stdBuiltinDebugTraceback = initStaticNative(&NativeFunc{Name: "traceback", Fn: nativeDebugTraceback})
	stdBuiltinDebugGetLocal = initStaticNative(&NativeFunc{Name: "getlocal", Fn: nativeDebugGetLocal})
	stdBuiltinDebugSetLocal = initStaticNative(&NativeFunc{Name: "setlocal", Fn: nativeDebugSetLocal})
	stdBuiltinDebugSetHook = initStaticNative(&NativeFunc{Name: "sethook", Fn: nativeDebugSetHook})
}
