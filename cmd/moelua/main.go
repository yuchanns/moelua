// Command moelua is the standalone pure-Go Lua 5.5.1 interpreter CLI,
// implementing PUC-Rio lua.c flags (-e, -l, -i, -v, -W, -E, --, -),
// LUA_INIT_5_5/LUA_INIT, arg table, interactive REPL, and SIGINT handling.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/chzyer/readline"
	"github.com/yuchanns/moelua/vm"
)

const luaReleaseBanner = "MoeLua (Lua 5.5.1)  Copyright (C) 2026 MoeLua Contributors"

type cliFlags struct {
	hasE    bool
	hasI    bool
	hasV    bool
	hasNoE  bool // -E
	hasJIT  bool // -jit
	script  int  // index in os.Args of first script/non-option arg (0 if none)
	badOpt  string
	needArg string
}

func collectArgs(argv []string) cliFlags {
	var f cliFlags
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "-") {
			f.script = i
			return f
		}
		if arg == "--" {
			if i+1 < len(argv) {
				f.script = i + 1
			}
			return f
		}
		if arg == "-" {
			f.script = i
			return f
		}
		if arg == "-jit" {
			f.hasJIT = true
			continue
		}
		switch arg[1] {
		case 'E':
			if len(arg) > 2 {
				f.badOpt = arg
				return f
			}
			f.hasNoE = true
		case 'W':
			if len(arg) > 2 {
				f.badOpt = arg
				return f
			}
		case 'i':
			if len(arg) > 2 {
				f.badOpt = arg
				return f
			}
			f.hasI = true
			f.hasV = true
		case 'v':
			if len(arg) > 2 {
				f.badOpt = arg
				return f
			}
			f.hasV = true
		case 'e':
			f.hasE = true
			if len(arg) == 2 {
				i++
				// lua.c:collectargs rejects a missing separated argument or one that is another option.
				if i >= len(argv) || strings.HasPrefix(argv[i], "-") {
					f.needArg = "-e"
					return f
				}
			}
		case 'l':
			if len(arg) == 2 {
				i++
				// lua.c:collectargs rejects a missing separated argument or one that is another option.
				if i >= len(argv) || strings.HasPrefix(argv[i], "-") {
					f.needArg = "-l"
					return f
				}
			}
		default:
			f.badOpt = arg
			return f
		}
	}
	return f
}

func printUsage(progName, badOpt, needArg string) {
	if needArg != "" {
		fmt.Fprintf(os.Stderr, "%s: '%s' needs argument\n", progName, needArg)
	} else if badOpt != "" {
		fmt.Fprintf(os.Stderr, "%s: unrecognized option '%s'\n", progName, badOpt)
	}
	fmt.Fprintf(os.Stderr, "usage: %s [options] [script [args]]\n"+
		"Available options are:\n"+
		"  -e stat   execute string 'stat'\n"+
		"  -i        enter interactive mode after executing 'script'\n"+
		"  -l mod    require library 'mod' into global 'mod'\n"+
		"  -l g=mod  require library 'mod' into global 'g'\n"+
		"  -v        show version information\n"+
		"  -E        ignore environment variables\n"+
		"  -W        turn warnings on\n"+
		"  --        stop handling options\n"+
		"  -         stop handling options and execute stdin\n", progName)
}

func createArgTable(s *vm.State, argv []string, script int) error {
	narg := max(0, len(argv)-(script+1))
	argTbl, err := s.NewTable(narg, script+1)
	if err != nil {
		return err
	}
	for i := 0; i < len(argv); i++ {
		str1, err := s.Intern(argv[i])
		if err != nil {
			return err
		}
		argTbl.RawSetInt(s, int64(i-script), vm.StringValue(str1))
	}
	s.SetGlobal("arg", vm.TableValue(argTbl))
	return s.ConsumeMemErr()
}

var intrFlag atomic.Bool

func armInterruptHandler(s *vm.State) func() {
	intrFlag.Store(false)
	sigCh := make(chan os.Signal, 2)
	done := make(chan struct{})
	signal.Notify(sigCh, os.Interrupt)
	s.SetInterruptFlag(&intrFlag)
	go func() {
		gotFirst := false
		for {
			select {
			case <-done:
				return
			case <-sigCh:
				// While os.execute runs a child process, ignore SIGINT in the parent
				// (matching POSIX system(3) / lua.c) so Ctrl-C only interrupts the child.
				if s.InChildExec() {
					continue
				}
				// Match lua.c:laction: first SIGINT interrupts Lua; second SIGINT terminates
				// immediately (even if Lua caught the first via pcall, or if POSIX '&'
				// started this process with SIGINT=SIG_IGN where signal.Reset would restore SIG_IGN).
				if gotFirst {
					os.Exit(130)
				}
				gotFirst = true
				intrFlag.Store(true)
			}
		}
	}()
	return func() {
		s.SetInterruptFlag(nil)
		signal.Stop(sigCh)
		close(done)
		intrFlag.Store(false)
	}
}

func lMessage(progName, msg string) {
	if progName != "" {
		fmt.Fprintf(os.Stderr, "%s: %s\n", progName, msg)
	} else {
		fmt.Fprintf(os.Stderr, "%s\n", msg)
	}
}

func luaToStringErr(s *vm.State, err error) string {
	var le *vm.LuaError
	if errors.As(err, &le) {
		if le.Val.IsString() || le.Val.IsNumber() {
			return s.FormatValue(le.Val)
		}
		return "(null)"
	}
	return err.Error()
}

func reportErrorValue(s *vm.State, v vm.Value) string {
	if v.IsString() || v.IsNumber() {
		return s.FormatValue(v)
	}
	return "(error message not a string)"
}

func reportError(s *vm.State, err error) string {
	var le *vm.LuaError
	if errors.As(err, &le) {
		return reportErrorValue(s, le.Val)
	}
	return err.Error()
}

type cliState struct {
	s        *vm.State
	msgh     vm.Value
	progName string
}

func newCLIState(noEnv, jit bool) (*cliState, error) {
	var s *vm.State
	if noEnv {
		s = vm.NewStateNoEnv()
	} else {
		s = vm.NewState()
	}
	if jit {
		s.SetJITEnabled(true)
	}
	// Match luaL_newstate (lauxlib.c:1201): warnings start ON so LUA_INIT warnings are emitted;
	// runArgs turns them off after handleLuaInit unless -W is passed.
	s.SetWarnings(true)
	// Match lua.c:754: stand-alone interpreter switches GC to generational mode at startup.
	s.SetGCGenerational()

	// Native message handler matching lua.c:142-154 (msghandler) without pushing a Lua wrapper frame.
	var msghNF *vm.NativeFunc
	msghNF = &vm.NativeFunc{
		Name: "msghandler",
		Fn: func(s *vm.State, args []vm.Value) ([]vm.Value, error) {
			errVal := vm.NilValue()
			if len(args) > 0 {
				errVal = args[0]
			}
			var msg string
			if errVal.IsString() || errVal.IsNumber() {
				msg = s.FormatValue(errVal)
			} else {
				if mt := s.GetMetatableOf(errVal); mt != nil {
					str1, err := s.Intern("__tostring")
					if err != nil {
						return nil, err
					}
					tm := mt.RawGetStr(s, str1)
					if !tm.IsNil() {
						r, err := s.Call(tm, errVal)
						if err != nil {
							return nil, err
						}
						if len(r) > 0 && r[0].IsString() {
							return []vm.Value{r[0]}, nil
						}
					}
				}
				msg = fmt.Sprintf("(error object is a %s value)", errVal.TypeName())
			}
			tb := s.TracebackFromNative(msg, msghNF)
			str2, err := s.Intern(tb)
			if err != nil {
				return nil, err
			}
			return []vm.Value{vm.StringValue(str2)}, nil
		},
	}
	msgh, err := s.NewNative(msghNF)
	if err != nil {
		s.Close()
		return nil, err
	}
	s.Ref(msgh)
	return &cliState{s: s, msgh: msgh}, nil
}

func (c *cliState) doCall(progName string, fn vm.Value, args ...vm.Value) ([]vm.Value, bool) {
	disarm := armInterruptHandler(c.s)
	defer disarm()
	res, errVal, ok, callErr := c.s.CallProtected(fn, c.msgh, args...)
	if callErr != nil {
		lMessage(progName, c.s.FormatError(callErr))
		return nil, false
	}
	if !ok {
		msg := "(error message not a string)"
		if errVal.IsString() || errVal.IsNumber() {
			msg = c.s.FormatValue(errVal)
		}
		lMessage(progName, msg)
		return nil, false
	}
	return res, true
}

func (c *cliState) doChunkString(progName, chunkName, src string) bool {
	// Match lua.c:215 (dostring): luaL_loadbufferx(..., "t") with no BOM/# stripping and text-only mode.
	fn, err := c.s.LoadTextChunk([]byte(src), chunkName)
	if err != nil {
		lMessage(progName, c.s.FormatError(err))
		return false
	}
	_, ok := c.doCall(progName, fn)
	return ok
}

func (c *cliState) doChunkFile(progName, path string, literalFile, passArgs bool) (bool, error) {
	var fn vm.Value
	var err error
	if path == "-" && !literalFile {
		fn, err = c.s.LoadChunkReader(c.s.StdinReader(), "=stdin")
	} else {
		f, oerr := os.Open(path)
		if oerr != nil {
			reason := oerr.Error()
			var pe *os.PathError
			if errors.As(oerr, &pe) {
				reason = pe.Err.Error()
			}
			lMessage(progName, fmt.Sprintf("cannot open %s: %s", path, reason))
			return false, nil
		}
		if info, serr := f.Stat(); serr == nil && info.IsDir() {
			_ = f.Close()
			lMessage(progName, fmt.Sprintf("cannot read %s", path))
			return false, nil
		}
		fn, err = c.s.LoadChunkReader(f, "@"+path)
		_ = f.Close()
		if err != nil {
			var pe *os.PathError
			if errors.As(err, &pe) {
				lMessage(progName, fmt.Sprintf("cannot read %s: %s", path, pe.Err.Error()))
				return false, nil
			}
		}
	}
	if err != nil {
		lMessage(progName, c.s.FormatError(err))
		return false, nil
	}
	var args []vm.Value
	if passArgs {
		mark := c.s.PinTempMark()
		var perr error
		args, perr = c.pushArgs(fn)
		if perr != nil {
			// Keep fn/argVal rooted until CallProtected(pmainFn, ...) finishes __close unwind.
			return false, perr
		}
		// Match lua.c:259 (lua_remove): release fn/argVal temp roots before doCall.
		c.s.UnpinTemp(mark)
	}
	_, ok := c.doCall(progName, fn, args...)
	return ok, nil
}

func (c *cliState) pushArgs(fn vm.Value) ([]vm.Value, error) {
	// Match lua.c:251-261 (pushargs): unprotected inside pmain (caught by lua_pcall in main).
	c.s.PinTemp(fn)
	u := c.s.Unprotected()
	argVal, gerr := u.GetGlobalMM("arg")
	if gerr != nil {
		return nil, gerr
	}
	if !argVal.IsTable() {
		return nil, fmt.Errorf("'arg' is not a table")
	}
	c.s.PinTemp(argVal)
	n, lerr := u.TableLen(argVal)
	if lerr != nil {
		return nil, lerr
	}
	if n > 1_000_000 {
		return nil, fmt.Errorf("too many arguments to script")
	}
	if n <= 0 {
		return nil, nil
	}
	argTbl := c.s.AsTable(argVal)
	args := make([]vm.Value, n)
	for i := int64(1); i <= n; i++ {
		args[i-1] = argTbl.RawGetInt(c.s, i)
	}
	return args, nil
}

func (c *cliState) doLibrary(progName, spec string) (bool, error) {
	globName := spec
	modName := spec
	if eq := strings.IndexByte(spec, '='); eq >= 0 {
		globName = spec[:eq]
		modName = spec[eq+1:]
	} else if dash := strings.IndexByte(globName, '-'); dash >= 0 {
		// Lua 5.5 lua.c:dolibrary: strip version suffix after '-' from implicit global name.
		globName = globName[:dash]
	}
	// Match lua.c:236-243 (dolibrary): lua_getglobal / lua_setglobal run unprotected inside pmain.
	u := c.s.Unprotected()
	reqFn, gerr := u.GetGlobalMM("require")
	if gerr != nil {
		return false, gerr
	}
	module, err := c.s.Intern(modName)
	if err != nil {
		return false, err
	}
	res, ok := c.doCall(progName, reqFn, vm.StringValue(module))
	if !ok {
		return false, nil
	}
	val := vm.NilValue()
	if len(res) > 0 {
		val = res[0]
	}
	if serr := u.SetGlobalMM(globName, val); serr != nil {
		// setGlobalMM unpins val on return; keep it rooted until CallProtected(pmainFn) finishes __close.
		c.s.PinTemp(val)
		return false, serr
	}
	return true, nil
}

func (c *cliState) handleLuaInit(progName string) (bool, error) {
	name := "LUA_INIT_5_5"
	val, ok := os.LookupEnv(name)
	if !ok {
		name = "LUA_INIT"
		val, ok = os.LookupEnv(name)
	}
	if !ok || val == "" {
		return true, nil
	}
	if strings.HasPrefix(val, "@") {
		return c.doChunkFile(progName, val[1:], true, false)
	}
	return c.doChunkString(progName, "="+name, val), nil
}

func (c *cliState) runArgs(progName string, argv []string, n int) (bool, error) {
	// Match lua.c:runargs: reset warnings off after LUA_INIT before processing CLI options.
	c.s.SetWarnings(false)
	for i := 1; i < n; i++ {
		arg := argv[i]
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		if arg == "--" || arg == "-" {
			break
		}
		if arg == "-jit" {
			continue
		}
		switch arg[1] {
		case 'W':
			c.s.SetWarnings(true)
		case 'e':
			chunk := arg[2:]
			if chunk == "" {
				i++
				chunk = argv[i]
			}
			if !c.doChunkString(progName, "=(command line)", chunk) {
				return false, nil
			}
		case 'l':
			spec := arg[2:]
			if spec == "" {
				i++
				spec = argv[i]
			}
			ok, err := c.doLibrary(progName, spec)
			if err != nil {
				return false, err
			}
			if !ok {
				return false, nil
			}
		}
	}
	return true, nil
}

func getPrompt(s *vm.State, firstLine bool) (string, error) {
	name := "_PROMPT2"
	dflt := ">> "
	if firstLine {
		name = "_PROMPT"
		dflt = "> "
	}
	// Match lua.c:554-562 (get_prompt): unprotected lua_getglobal + luaL_tolstring inside pmain.
	u := s.Unprotected()
	v, err := u.GetGlobalMM(name)
	if err != nil {
		return "", err
	}
	if v.IsNil() {
		return dflt, nil
	}
	// Match lua.c:559 / lauxlib.c:913-918: keep v rooted across __tostring and on error unwind
	// until CallProtected(pmainFn) finishes __close; release immediately on success.
	mark := s.PinTempMark()
	s.PinTemp(v)
	p, serr := u.ToStringValue(v)
	if serr != nil {
		return "", serr
	}
	s.UnpinTemp(mark)
	return p, nil
}

func isIncompleteError(err error) bool {
	if err == nil {
		return false
	}
	return strings.HasSuffix(err.Error(), "near <eof>")
}

// hasLeadingLocalKeyword matches lua.c:621-630 (checklocal): skip space/tab, match "local"
// followed by space, tab, or end-of-line.
func hasLeadingLocalKeyword(line string) bool {
	trimmed := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(trimmed, "local") {
		return false
	}
	if len(trimmed) == len("local") {
		return true
	}
	next := trimmed[len("local")]
	return next == ' ' || next == '\t'
}

func (c *cliState) doREPL(noEnv bool) error {
	s := c.s
	oldProgName := c.progName
	// Match lua.c:700-711: clear progname during doREPL; on unprotected error exit,
	// progname stays empty so main's report omits the program prefix.
	c.progName = ""
	input, err := newREPLInput(s)
	if err != nil {
		lMessage("", err.Error())
		c.progName = oldProgName
		return nil
	}
	if input.editor != nil {
		defer input.editor.Close()
	}
	if !noEnv {
		if rl, ok := os.LookupEnv("LUA_READLINELIB"); ok && rl != "" {
			// Match lua.c:531-533: emitted via lua_warning (visible only when warnings are on).
			s.EmitWarning(fmt.Sprintf("unable to load readline library '%s'", rl))
		}
	}
repl:
	for {
		prompt, perr := getPrompt(s, true)
		if perr != nil {
			return perr
		}
		line, err := input.readLine(prompt)
		if errors.Is(err, readline.ErrInterrupt) {
			continue
		}
		if err != nil && line == "" {
			fmt.Fprintln(os.Stdout)
			c.progName = oldProgName
			return nil
		}
		line = strings.TrimRight(line, "\r\n")

		// Match lua.c:611-612 (addreturn): try "return <line>;" in text-only mode first.
		fn, lerr := s.LoadTextChunk([]byte("return "+line+";"), "=stdin")
		if lerr != nil {
			// Fall back to statement mode with multi-line continuation on <eof>.
			buf := line
			if hasLeadingLocalKeyword(line) {
				fmt.Fprintln(os.Stderr, "warning: locals do not survive across lines in interactive mode")
			}
			for {
				fn, lerr = s.LoadTextChunk([]byte(buf), "=stdin")
				if lerr == nil || !isIncompleteError(lerr) {
					break
				}
				prompt2, perr := getPrompt(s, false)
				if perr != nil {
					return perr
				}
				more, rerr := input.readLine(prompt2)
				if errors.Is(rerr, readline.ErrInterrupt) {
					continue repl
				}
				if rerr != nil && more == "" {
					break
				}
				buf += "\n" + strings.TrimRight(more, "\r\n")
			}
		}
		if lerr != nil {
			// Match lua.c:701: progname = NULL inside doREPL (no progname prefix on REPL errors).
			lMessage("", s.FormatError(lerr))
			continue
		}
		res, ok := c.doCall("", fn)
		if !ok {
			continue
		}
		if len(res) > 0 {
			mark := s.PinTempMark()
			for _, v := range res {
				s.PinTemp(v)
			}
			// Match lua.c:685: lua_getglobal(L, "print") runs unprotected outside lua_pcall.
			// On lookup error, keep res rooted until CallProtected(pmainFn) finishes __close.
			printFn, gerr := s.Unprotected().GetGlobalMM("print")
			if gerr != nil {
				return gerr
			}
			// Match lua.c:686-688: release caller temp roots before calling print.
			s.UnpinTemp(mark)
			if _, perr := s.Call(printFn, res...); perr != nil {
				lMessage("", fmt.Sprintf("error calling 'print' (%s)", luaToStringErr(s, perr)))
			}
		}
	}
}

func (c *cliState) pmain(argv []string, flags cliFlags) (bool, error) {
	s := c.s
	progName := c.progName
	if flags.hasV {
		fmt.Fprintln(os.Stdout, luaReleaseBanner)
	}

	if err := createArgTable(s, argv, flags.script); err != nil {
		return false, err
	}

	if !flags.hasNoE {
		ok, err := c.handleLuaInit(progName)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}

	optEnd := flags.script
	if optEnd == 0 {
		optEnd = len(argv)
	}
	if ok, err := c.runArgs(progName, argv, optEnd); err != nil {
		return false, err
	} else if !ok {
		return false, nil
	}

	if flags.script > 0 {
		literalFile := flags.script > 1 && argv[flags.script-1] == "--"
		if ok, err := c.doChunkFile(progName, argv[flags.script], literalFile, true); err != nil {
			return false, err
		} else if !ok {
			return false, nil
		}
	}

	if flags.hasI {
		if err := c.doREPL(flags.hasNoE); err != nil {
			return false, err
		}
	} else if flags.script == 0 && !flags.hasE && !flags.hasV {
		if isStdinTerminal() {
			fmt.Fprintln(os.Stdout, luaReleaseBanner)
			if err := c.doREPL(flags.hasNoE); err != nil {
				return false, err
			}
		} else {
			// Match lua.c:770: piped stdin with no script reports errors but exits 0.
			if _, err := c.doChunkFile(progName, "-", false, false); err != nil {
				return false, err
			}
		}
	}

	return true, nil
}

func main() {
	argv := os.Args
	progName := "moelua"
	if len(argv) > 0 && argv[0] != "" {
		progName = argv[0]
	}

	flags := collectArgs(argv)
	if flags.badOpt != "" || flags.needArg != "" {
		printUsage(progName, flags.badOpt, flags.needArg)
		os.Exit(1)
	}

	c, err := newCLIState(flags.hasNoE, flags.hasJIT)
	if err != nil {
		lMessage(progName, err.Error())
		os.Exit(1)
	}
	c.progName = progName
	s := c.s

	// Match lua.c:785-792: invoke pmain via CallProtected (lua_pcall(L, 2, 1, 0)) passing
	// (argc, argv) and honoring the returned boolean (including Return hook mutations).
	var argvToken uint64 = 1
	if len(argv) > 0 {
		argvToken = uint64(uintptr(unsafe.Pointer(&argv[0])))
	}
	pmainFn, nerr := s.NewNative(&vm.NativeFunc{
		Fn: func(_ *vm.State, _ []vm.Value) ([]vm.Value, error) {
			ok, perr := c.pmain(argv, flags)
			if perr != nil {
				return nil, perr
			}
			if !ok {
				return nil, nil
			}
			return []vm.Value{vm.TrueValue()}, nil
		},
	})
	if nerr != nil {
		lMessage(c.progName, reportError(s, nerr))
		s.Close()
		os.Exit(1)
	}
	pmainMark := s.PinTempMark()
	res, errVal, callOK, callErr := s.CallProtected(pmainFn, vm.NilValue(), vm.IntValue(int64(len(argv))), vm.LightUDTokenValue(argvToken))
	s.UnpinTemp(pmainMark)
	if callErr != nil {
		lMessage(c.progName, reportError(s, callErr))
		s.Close()
		os.Exit(1)
	}
	if !callOK {
		lMessage(c.progName, reportErrorValue(s, errVal))
		s.Close()
		os.Exit(1)
	}
	result := len(res) > 0 && !res[0].IsFalsy()

	s.Close()
	if !result {
		os.Exit(1)
	}
}
