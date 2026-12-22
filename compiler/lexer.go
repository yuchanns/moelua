package compiler

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"slices"
	"strings"
	"unsafe"
)

const (
	eoz           = -1
	firstReserved = 256
)

// Token constants matching PUC-Rio Lua 5.5.1 llex.h (ORDER RESERVED).
const (
	tkAnd = firstReserved + iota
	tkBreak
	tkDo
	tkElse
	tkElseif
	tkEnd
	tkFalse
	tkFor
	tkFunction
	tkGlobal
	tkGoto
	tkIf
	tkIn
	tkLocal
	tkNil
	tkNot
	tkOr
	tkRepeat
	tkReturn
	tkThen
	tkTrue
	tkUntil
	tkWhile
	// other terminal symbols
	tkIdiv
	tkConcat
	tkDots
	tkEq
	tkGe
	tkLe
	tkNe
	tkShl
	tkShr
	tkDbColon
	tkEOS
	tkFlt
	tkInt
	tkName
	tkString
)

var tokenStrings = [...]string{
	"and", "break", "do", "else", "elseif",
	"end", "false", "for", "function", "global", "goto", "if",
	"in", "local", "nil", "not", "or", "repeat",
	"return", "then", "true", "until", "while",
	"//", "..", "...", "==", ">=", "<=", "~=",
	"<<", ">>", "::", "<eof>",
	"<number>", "<integer>", "<name>", "<string>",
}

// ReservedWords yields the 23 Lua 5.5.1 reserved words in llex.h ORDER RESERVED order
// so VM bootstrap can permanently intern them (matching lstate.c:219 / llex.c:luaX_init).
func ReservedWords() iter.Seq[string] {
	return slices.Values(tokenStrings[:tkWhile-firstReserved+1])
}

var reservedWords = func() map[string]int {
	kws := tokenStrings[:tkWhile-firstReserved+1]
	m := make(map[string]int, len(kws))
	for i, kw := range kws {
		m[kw] = firstReserved + i
	}
	return m
}()

type token struct {
	tok int
	num uint64 // float64 bits for tkFlt, int64 bits for tkInt (mirrors C SemInfo union)
	s   string
}

// parseAnchor tracks streaming per-parse anchored names beyond lexState.anchorFirst
// (matching llex.c:anchorstr) in a small inline buffer before spilling into an explicitly
// sized open-addressing string table whose exact backing capacity is accounted against
// CheckMem. Lookups match []byte directly and return the previously anchored string
// without reallocating.
const (
	anchorInlineCap = 7 // plus lexState.anchorFirst = 8 inline distinct names
	anchorInitSlots = 16
	anchorSlotSize  = int64(unsafe.Sizeof(""))
)

type parseAnchor struct {
	small  [anchorInlineCap]string
	slots  []string // power-of-2 linear-probing table; nil while nSmall <= anchorInlineCap
	nSmall int32
	count  int32
}

func hashAnchorBytes(b []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, c := range b {
		h ^= uint64(c)
		h *= prime64
	}
	return h
}

func hashAnchorStr(s string) uint64 {
	return hashAnchorBytes(unsafe.Slice(unsafe.StringData(s), len(s)))
}

func anchorInsertSlot(slots []string, s string) {
	mask := uint64(len(slots) - 1)
	i := hashAnchorStr(s) & mask
	for slots[i] != "" {
		i = (i + 1) & mask
	}
	slots[i] = s
}

func (a *parseAnchor) spill(ls *lexState, extraBytes int64) {
	ls.accountMem(anchorInitSlots*anchorSlotSize + extraBytes)
	slots := make([]string, anchorInitSlots)
	for i := int32(0); i < a.nSmall; i++ {
		anchorInsertSlot(slots, a.small[i])
		a.small[i] = ""
	}
	a.slots = slots
	a.count = a.nSmall
	a.nSmall = 0
}

func (a *parseAnchor) grow(ls *lexState, extraBytes int64) {
	oldCap := len(a.slots)
	newCap := oldCap * 2
	if ls.checkMem != nil {
		if err := ls.checkMem(ls.memUsed + int64(newCap)*anchorSlotSize + extraBytes); err != nil {
			panic(compilePanic{err: err})
		}
	}
	slots := make([]string, newCap)
	for _, s := range a.slots {
		if s != "" {
			anchorInsertSlot(slots, s)
		}
	}
	a.slots = slots
	if ls.checkMem != nil {
		ls.memUsed += int64(newCap-oldCap)*anchorSlotSize + extraBytes
		if err := ls.checkMem(ls.memUsed); err != nil {
			panic(compilePanic{err: err})
		}
	}
}

// anchor looks up or inserts a non-empty key (either an existing string when fromBytes is
// false, or b when fromBytes is true, copying b only on a miss). On a table miss without
// resize, the key is written directly to the probed empty slot without re-hashing.
func (a *parseAnchor) anchor(ls *lexState, name string, b []byte, fromBytes bool) string {
	charge := int64(0)
	if fromBytes {
		charge = int64(len(b))
	}
	if a.slots == nil {
		for i := int32(0); i < a.nSmall; i++ {
			cur := a.small[i]
			if (!fromBytes && cur == name) || (fromBytes && cur == string(b)) {
				return cur
			}
		}
		if int(a.nSmall) < anchorInlineCap {
			if fromBytes {
				ls.accountMem(charge)
				name = string(b)
			}
			a.small[a.nSmall] = name
			a.nSmall++
			if err := ls.checkGC(); err != nil {
				panic(compilePanic{err: err})
			}
			return name
		}
		a.spill(ls, charge)
		if fromBytes {
			name = string(b)
		}
		anchorInsertSlot(a.slots, name)
		a.count++
		if err := ls.checkGC(); err != nil {
			panic(compilePanic{err: err})
		}
		return name
	}
	var h uint64
	if fromBytes {
		h = hashAnchorBytes(b)
	} else {
		h = hashAnchorStr(name)
	}
	mask := uint64(len(a.slots) - 1)
	idx := h & mask
	for {
		cur := a.slots[idx]
		if cur == "" {
			break
		}
		if (!fromBytes && cur == name) || (fromBytes && cur == string(b)) {
			return cur
		}
		idx = (idx + 1) & mask
	}
	if (int(a.count)+1)*4 > len(a.slots)*3 {
		a.grow(ls, charge)
		if fromBytes {
			name = string(b)
		}
		anchorInsertSlot(a.slots, name)
	} else {
		if fromBytes {
			ls.accountMem(charge)
			name = string(b)
		}
		a.slots[idx] = name
	}
	a.count++
	if err := ls.checkGC(); err != nil {
		panic(compilePanic{err: err})
	}
	return name
}

// peekDiscarder matches *bufio.Reader (and thin wrappers) so streaming compilation reuses
// the caller's existing 4 KiB read buffer directly without allocating a second rbuf.
type peekDiscarder interface {
	Buffered() int
	Peek(n int) ([]byte, error)
	Discard(n int) (int, error)
}

type lexState struct {
	src            string // full source (r == nil) or active stream chunk view (r != nil)
	pos            int
	r              io.Reader   // streaming ZIO path (nil on string fast path)
	rbuf           *[4096]byte // allocated only when r does not implement peekDiscarder
	reof           bool        // true once r has returned io.EOF
	compatGlobal   bool
	anchorHasFirst bool
	anchorHasEmpty bool
	pendingErr     error // deferred non-EOF error from r after draining buffered bytes
	current        int   // current byte (0..255) or eoz (-1)
	linenumber     int
	lastline       int
	t              token
	lookahead      token
	buff           []byte
	source         string

	maxRecursion int
	localDepth   int
	callDepth    *int
	recursion    RecursionCounter
	checkMem     func(int64) error
	checkGC      func() error
	anchorFirst  string
	anchor       *parseAnchor
	memUsed      int64

	fs  *funcState
	dyd dynData
}

func (ls *lexState) initRecursion(cfg *Config, callDepth *int) {
	maxRec := cfg.MaxRecursion
	if cfg.Recursion != nil {
		ls.recursion = cfg.Recursion
		ls.callDepth = callDepth
		if maxRec <= 0 {
			maxRec = cfg.Recursion.RecursionLimit()
		}
	}
	if maxRec <= 0 {
		maxRec = DefaultMaxRecursion
	}
	ls.maxRecursion = maxRec
	if ls.callDepth == nil {
		ls.callDepth = &ls.localDepth
	}
}

func (ls *lexState) ensureAnchor() *parseAnchor {
	if ls.anchor == nil {
		ls.accountMem(int64(unsafe.Sizeof(parseAnchor{})))
		ls.anchor = &parseAnchor{}
	}
	return ls.anchor
}

func newLexState(name string, src string, cfg *Config, callDepth *int) *lexState {
	const initBuffCap = 64
	ls := &lexState{
		src:          src,
		linenumber:   1,
		lastline:     1,
		compatGlobal: cfg.CompatGlobal,
		checkMem:     cfg.CheckMem,
		checkGC:      cfg.CheckGC,
	}
	ls.accountMem(int64(unsafe.Sizeof(lexState{})) + initBuffCap + int64(len(name)))
	if cfg.CloneSource && name != "" {
		ls.source = strings.Clone(name)
	} else {
		ls.source = name
	}
	ls.buff = make([]byte, 0, initBuffCap)
	ls.initRecursion(cfg, callDepth)
	ls.lookahead.tok = tkEOS

	// Handle optional UTF-8 BOM and initial shebang / '#' comment line.
	allowBOM := true
	allowAnyHash := strings.HasPrefix(name, "@")
	allowShebang := true
	if cfg.HasSkipHeaderOpt {
		allowBOM = cfg.SkipFileHeader
		allowAnyHash = cfg.SkipFileHeader
		allowShebang = cfg.SkipFileHeader
	}

	if allowBOM && strings.HasPrefix(ls.src, "\xef\xbb\xbf") {
		ls.pos = 3
	}
	if ls.pos < len(ls.src) && ls.src[ls.pos] == '#' {
		isShebang := ls.pos+1 < len(ls.src) && ls.src[ls.pos+1] == '!'
		if allowAnyHash || (allowShebang && isShebang) {
			for ls.pos < len(ls.src) && ls.src[ls.pos] != '\n' {
				ls.pos++
			}
			// Leave the '\n' for the lexer so line 2 stays line 2 (matching luaL_loadfilex).
			// If EOF occurred before '\n', still advance linenumber to match lauxlib.c:838-839.
			if ls.pos >= len(ls.src) {
				ls.linenumber++
			}
		}
	}

	ls.nextChar()
	return ls
}

func newLexStateReader(name string, r io.Reader, cfg *Config, callDepth *int) *lexState {
	const (
		initBuffCap = 64
		rbufSize    = 4096
	)
	ls := &lexState{
		r:            r,
		linenumber:   1,
		lastline:     1,
		compatGlobal: cfg.CompatGlobal,
		checkMem:     cfg.CheckMem,
		checkGC:      cfg.CheckGC,
	}
	_, isBuffered := r.(peekDiscarder)
	initBytes := int64(unsafe.Sizeof(lexState{})) + initBuffCap + int64(len(name))
	if !isBuffered {
		initBytes += rbufSize
	}
	ls.accountMem(initBytes)
	if cfg.CloneSource && name != "" {
		ls.source = strings.Clone(name)
	} else {
		ls.source = name
	}
	ls.buff = make([]byte, 0, initBuffCap)
	if !isBuffered {
		ls.rbuf = new([rbufSize]byte)
	}
	ls.initRecursion(cfg, callDepth)
	ls.lookahead.tok = tkEOS

	allowBOM := true
	allowAnyHash := strings.HasPrefix(name, "@")
	allowShebang := true
	if cfg.HasSkipHeaderOpt {
		allowBOM = cfg.SkipFileHeader
		allowAnyHash = cfg.SkipFileHeader
		allowShebang = cfg.SkipFileHeader
	}

	if allowBOM {
		ls.ensureStreamBytes(3)
		if len(ls.src)-ls.pos >= 3 && ls.src[ls.pos] == 0xef && ls.src[ls.pos+1] == 0xbb && ls.src[ls.pos+2] == 0xbf {
			ls.pos += 3
		}
	}
	if allowAnyHash || allowShebang {
		ls.ensureStreamBytes(2)
		if ls.pos < len(ls.src) && ls.src[ls.pos] == '#' {
			isShebang := ls.pos+1 < len(ls.src) && ls.src[ls.pos+1] == '!'
			if allowAnyHash || (allowShebang && isShebang) {
				ls.nextChar()
				for ls.current != eoz && ls.current != '\n' {
					ls.nextChar()
				}
				if ls.current == eoz {
					ls.linenumber++
				}
				return ls
			}
		}
	}

	ls.nextChar()
	return ls
}

func (ls *lexState) accountMem(delta int64) {
	if ls.checkMem == nil || delta <= 0 {
		return
	}
	if err := ls.checkMem(ls.memUsed + delta); err != nil {
		panic(compilePanic{err: err})
	}
	ls.memUsed += delta
}

// recordAnchor mirrors llex.c:135-158 (anchorstr / luaX_newstring): records a key in the
// per-parse anchor set (copying b only on a miss when fromBytes is true) and runs CheckGC
// on its first occurrence. Shared by parser-synthesized names and lexer tokens.
func (ls *lexState) recordAnchor(name string, b []byte, fromBytes bool) string {
	n := len(name)
	if fromBytes {
		n = len(b)
	}
	if n == 0 {
		if !ls.anchorHasEmpty {
			ls.anchorHasEmpty = true
			if err := ls.checkGC(); err != nil {
				panic(compilePanic{err: err})
			}
		}
		return ""
	}
	if !ls.anchorHasFirst {
		if fromBytes {
			ls.accountMem(int64(n))
			name = string(b)
		}
		ls.anchorFirst = name
		ls.anchorHasFirst = true
		if err := ls.checkGC(); err != nil {
			panic(compilePanic{err: err})
		}
		return name
	}
	if (!fromBytes && ls.anchorFirst == name) || (fromBytes && ls.anchorFirst == string(b)) {
		return ls.anchorFirst
	}
	return ls.ensureAnchor().anchor(ls, name, b, fromBytes)
}

func (ls *lexState) anchorName(name string) {
	if ls.checkGC != nil {
		ls.recordAnchor(name, nil, false)
	}
}

func (ls *lexState) copyTokenBytes(b []byte) string {
	if ls.checkGC != nil {
		return ls.recordAnchor("", b, true)
	}
	if ls.checkMem != nil && len(b) > 0 {
		if err := ls.checkMem(ls.memUsed + int64(len(b)) + 48); err != nil {
			panic(compilePanic{err: err})
		}
	}
	return string(b)
}

// ensureStreamBytes fills ls.src until at least need unread bytes are buffered or EOF is reached.
func (ls *lexState) ensureStreamBytes(need int) {
	if ls.rbuf == nil {
		br := ls.r.(peekDiscarder)
		if ls.pos > 0 {
			_, _ = br.Discard(ls.pos)
			ls.pos = 0
			ls.src = ""
		}
		if len(ls.src) >= need || ls.reof {
			return
		}
		b, err := br.Peek(need)
		if len(b) > 0 {
			ls.src = unsafe.String(unsafe.SliceData(b), len(b))
			return
		}
		if err == nil || errors.Is(err, io.EOF) {
			ls.reof = true
			return
		}
		panic(compilePanic{err: err})
	}
	emptyReads := 0
	for len(ls.src)-ls.pos < need && !ls.reof {
		rlen := len(ls.src)
		if ls.pos > 0 {
			rlen = copy(ls.rbuf[:], ls.rbuf[ls.pos:rlen])
			ls.pos = 0
			ls.src = unsafe.String(&ls.rbuf[0], rlen)
		}
		if ls.pendingErr != nil {
			if rlen > 0 {
				return
			}
			err := ls.pendingErr
			ls.pendingErr = nil
			panic(compilePanic{err: err})
		}
		n, err := ls.r.Read(ls.rbuf[rlen:])
		if n > 0 {
			rlen += n
			ls.src = unsafe.String(&ls.rbuf[0], rlen)
			emptyReads = 0
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				ls.reof = true
				return
			}
			if rlen-ls.pos > 0 {
				ls.pendingErr = err
				return
			}
			panic(compilePanic{err: err})
		}
		if n == 0 {
			emptyReads++
			if emptyReads >= 100 {
				panic(compilePanic{err: io.ErrNoProgress})
			}
		}
	}
}

func (ls *lexState) nextChar() int {
	if ls.pos < len(ls.src) {
		ls.current = int(ls.src[ls.pos])
		ls.pos++
		return ls.current
	}
	if ls.r == nil {
		ls.current = eoz
		return eoz
	}
	return ls.nextCharStream()
}

func (ls *lexState) nextCharStream() int {
	if ls.rbuf == nil {
		br := ls.r.(peekDiscarder)
		if ls.pos > 0 {
			_, _ = br.Discard(ls.pos)
			ls.pos = 0
			ls.src = ""
		}
		if ls.reof {
			ls.current = eoz
			return eoz
		}
		avail := br.Buffered()
		if avail == 0 {
			b, err := br.Peek(1)
			if len(b) == 0 {
				if err == nil || errors.Is(err, io.EOF) {
					ls.reof = true
					ls.current = eoz
					return eoz
				}
				panic(compilePanic{err: err})
			}
			avail = br.Buffered()
		}
		chunk, _ := br.Peek(avail)
		ls.src = unsafe.String(unsafe.SliceData(chunk), len(chunk))
		ls.pos = 1
		ls.current = int(ls.src[0])
		return ls.current
	}
	if ls.pendingErr != nil {
		err := ls.pendingErr
		ls.pendingErr = nil
		panic(compilePanic{err: err})
	}
	if ls.reof {
		ls.current = eoz
		return eoz
	}
	emptyReads := 0
	for {
		n, err := ls.r.Read(ls.rbuf[:])
		if n > 0 {
			ls.src = unsafe.String(&ls.rbuf[0], n)
			ls.pos = 1
			ls.current = int(ls.src[0])
			if err != nil {
				if errors.Is(err, io.EOF) {
					ls.reof = true
				} else {
					ls.pendingErr = err
				}
			}
			return ls.current
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				ls.reof = true
				ls.current = eoz
				return eoz
			}
			panic(compilePanic{err: err})
		}
		emptyReads++
		if emptyReads >= 100 {
			panic(compilePanic{err: io.ErrNoProgress})
		}
	}
}

func (ls *lexState) currIsNewline() bool {
	return ls.current == '\n' || ls.current == '\r'
}

func (ls *lexState) growBuff() {
	newCap := max(cap(ls.buff)*2, 64)
	ls.accountMem(int64(newCap - cap(ls.buff)))
	next := make([]byte, len(ls.buff), newCap)
	copy(next, ls.buff)
	ls.buff = next
}

func (ls *lexState) save(c int) {
	if ls.checkMem != nil && len(ls.buff) == cap(ls.buff) {
		ls.growBuff()
	}
	ls.buff = append(ls.buff, byte(c))
}

func (ls *lexState) saveAndNext() {
	ls.save(ls.current)
	ls.nextChar()
}

func (ls *lexState) buffRemove(n int) {
	ls.buff = ls.buff[:len(ls.buff)-n]
}

func (ls *lexState) resetBuffer() {
	ls.buff = ls.buff[:0]
}

func (ls *lexState) token2Str(tok int) string {
	if tok < firstReserved {
		if isPrint(tok) {
			return fmt.Sprintf("'%c'", tok)
		}
		return fmt.Sprintf("'<\\%d>'", tok)
	}
	s := tokenStrings[tok-firstReserved]
	if tok < tkEOS {
		return fmt.Sprintf("'%s'", s)
	}
	return s
}

func (ls *lexState) txtToken(tok int) string {
	switch tok {
	case tkName, tkString, tkFlt, tkInt:
		b := ls.buff
		if idx := bytes.IndexByte(b, 0); idx >= 0 {
			b = b[:idx]
		}
		return fmt.Sprintf("'%s'", string(b))
	default:
		return ls.token2Str(tok)
	}
}

func (ls *lexState) lexError(msg string, tok int) {
	near := ""
	if tok != 0 {
		near = ls.txtToken(tok)
	}
	panic(compilePanic{err: &SyntaxError{
		Source: ls.source,
		Line:   ls.linenumber,
		Msg:    msg,
		Near:   near,
	}})
}

func (ls *lexState) syntaxError(msg string) {
	ls.lexError(msg, ls.t.tok)
}

func (ls *lexState) semError(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	ls.t.tok = 0
	ls.linenumber = ls.lastline
	ls.syntaxError(msg)
}

func (ls *lexState) incLineNumber() {
	old := ls.current
	ls.nextChar()
	if ls.currIsNewline() && ls.current != old {
		ls.nextChar()
	}
	ls.linenumber++
	if ls.linenumber >= math.MaxInt32 {
		ls.lexError("chunk has too many lines", 0)
	}
}

func (ls *lexState) checkNext1(c int) bool {
	if ls.current == c {
		ls.nextChar()
		return true
	}
	return false
}

func (ls *lexState) checkNext2(a, b int) bool {
	if ls.current == a || ls.current == b {
		ls.saveAndNext()
		return true
	}
	return false
}

func (ls *lexState) readNumeral(tok *token) int {
	expoA, expoB := int('E'), int('e')
	first := ls.current
	ls.saveAndNext()
	if first == '0' && ls.checkNext2('x', 'X') {
		expoA, expoB = int('P'), int('p')
	}
	for {
		if ls.checkNext2(expoA, expoB) {
			ls.checkNext2('-', '+')
		} else if isXDigit(ls.current) || ls.current == '.' {
			ls.saveAndNext()
		} else {
			break
		}
	}
	if isAlpha(ls.current) {
		ls.saveAndNext() // force an error
	}
	iv, fv, isInt, ok := str2Num(string(ls.buff))
	if !ok {
		ls.lexError("malformed number", tkFlt)
	}
	if isInt {
		tok.num = uint64(iv)
		return tkInt
	}
	tok.num = math.Float64bits(fv)
	return tkFlt
}

func (ls *lexState) skipSep() int {
	count := 0
	s := ls.current
	ls.saveAndNext()
	for ls.current == '=' {
		ls.saveAndNext()
		count++
	}
	if ls.current == s {
		return count + 2
	}
	if count == 0 {
		return 1
	}
	return 0
}

func (ls *lexState) readLongString(tok *token, sep int) {
	line := ls.linenumber
	ls.saveAndNext() // skip 2nd '['
	if ls.currIsNewline() {
		ls.incLineNumber()
	}
	for {
		switch ls.current {
		case eoz:
			what := "comment"
			if tok != nil {
				what = "string"
			}
			ls.lexError(fmt.Sprintf("unfinished long %s (starting at line %d)", what, line), tkEOS)
		case ']':
			if ls.skipSep() == sep {
				ls.saveAndNext() // skip 2nd ']'
				if tok != nil {
					tok.s = ls.copyTokenBytes(ls.buff[sep : len(ls.buff)-sep])
				}
				return
			}
			if tok == nil {
				ls.resetBuffer()
			}
		case '\n', '\r':
			ls.save('\n')
			ls.incLineNumber()
			if tok == nil {
				ls.resetBuffer()
			}
		default:
			if tok != nil {
				ls.saveAndNext()
			} else {
				ls.nextChar()
			}
		}
	}
}

func (ls *lexState) escCheck(cond bool, msg string) {
	if !cond {
		if ls.current != eoz {
			ls.saveAndNext()
		}
		ls.lexError(msg, tkString)
	}
}

func (ls *lexState) getHexa() int {
	ls.saveAndNext()
	ls.escCheck(isXDigit(ls.current), "hexadecimal digit expected")
	return hexValue(ls.current)
}

func (ls *lexState) readHexaEsc() int {
	r := ls.getHexa()
	r = (r << 4) + ls.getHexa()
	ls.buffRemove(2)
	return r
}

func (ls *lexState) readUTF8Esc() uint32 {
	i := 4
	ls.saveAndNext() // skip 'u'
	ls.escCheck(ls.current == '{', "missing '{'")
	r := uint32(ls.getHexa())
	for {
		ls.saveAndNext()
		if !isXDigit(ls.current) {
			break
		}
		i++
		ls.escCheck(r <= (0x7FFFFFFF>>4), "UTF-8 value too large")
		r = (r << 4) + uint32(hexValue(ls.current))
	}
	ls.escCheck(ls.current == '}', "missing '}'")
	ls.nextChar() // skip '}'
	ls.buffRemove(i)
	return r
}

func (ls *lexState) utf8Esc() {
	bytes, _ := utf8Esc(ls.readUTF8Esc())
	for _, b := range bytes {
		ls.save(int(b))
	}
}

func (ls *lexState) readDecEsc() int {
	r := 0
	i := 0
	for ; i < 3 && isDigit(ls.current); i++ {
		r = 10*r + (ls.current - '0')
		ls.saveAndNext()
	}
	ls.escCheck(r <= 255, "decimal escape too large")
	ls.buffRemove(i)
	return r
}

func (ls *lexState) readString(del int, tok *token) {
	ls.saveAndNext() // keep delimiter
	for ls.current != del {
		switch ls.current {
		case eoz:
			ls.lexError("unfinished string", tkEOS)
		case '\n', '\r':
			ls.lexError("unfinished string", tkString)
		case '\\':
			var c int
			ls.saveAndNext() // keep '\\'
			switch ls.current {
			case 'a':
				c = '\a'
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 'b':
				c = '\b'
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 'f':
				c = '\f'
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 'n':
				c = '\n'
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 'r':
				c = '\r'
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 't':
				c = '\t'
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 'v':
				c = '\v'
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 'x':
				c = ls.readHexaEsc()
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case 'u':
				ls.utf8Esc()
			case '\n', '\r':
				ls.incLineNumber()
				c = '\n'
				ls.buffRemove(1)
				ls.save(c)
			case '\\', '"', '\'':
				c = ls.current
				ls.nextChar()
				ls.buffRemove(1)
				ls.save(c)
			case eoz:
				// will raise error on next loop iteration
			case 'z':
				ls.buffRemove(1) // remove '\\'
				ls.nextChar()    // skip 'z'
				for isSpace(ls.current) {
					if ls.currIsNewline() {
						ls.incLineNumber()
					} else {
						ls.nextChar()
					}
				}
			default:
				ls.escCheck(isDigit(ls.current), "invalid escape sequence")
				c = ls.readDecEsc()
				ls.buffRemove(1)
				ls.save(c)
			}
		default:
			ls.saveAndNext()
		}
	}
	ls.saveAndNext() // skip closing delimiter
	tok.s = ls.copyTokenBytes(ls.buff[1 : len(ls.buff)-1])
}

func (ls *lexState) llex(tok *token) int {
	ls.resetBuffer()
	for {
		switch ls.current {
		case '\n', '\r':
			ls.incLineNumber()
		case ' ', '\f', '\t', '\v':
			ls.nextChar()
		case '-':
			ls.nextChar()
			if ls.current != '-' {
				return '-'
			}
			// comment
			ls.nextChar()
			if ls.current == '[' {
				sep := ls.skipSep()
				ls.resetBuffer()
				if sep >= 2 {
					ls.readLongString(nil, sep)
					ls.resetBuffer()
					continue
				}
			}
			// short comment
			for !ls.currIsNewline() && ls.current != eoz {
				ls.nextChar()
			}
		case '[':
			sep := ls.skipSep()
			if sep >= 2 {
				ls.readLongString(tok, sep)
				return tkString
			} else if sep == 0 {
				ls.lexError("invalid long string delimiter", tkString)
			}
			return '['
		case '=':
			ls.nextChar()
			if ls.checkNext1('=') {
				return tkEq
			}
			return '='
		case '<':
			ls.nextChar()
			if ls.checkNext1('=') {
				return tkLe
			}
			if ls.checkNext1('<') {
				return tkShl
			}
			return '<'
		case '>':
			ls.nextChar()
			if ls.checkNext1('=') {
				return tkGe
			}
			if ls.checkNext1('>') {
				return tkShr
			}
			return '>'
		case '/':
			ls.nextChar()
			if ls.checkNext1('/') {
				return tkIdiv
			}
			return '/'
		case '~':
			ls.nextChar()
			if ls.checkNext1('=') {
				return tkNe
			}
			return '~'
		case ':':
			ls.nextChar()
			if ls.checkNext1(':') {
				return tkDbColon
			}
			return ':'
		case '"', '\'':
			ls.readString(ls.current, tok)
			return tkString
		case '.':
			ls.saveAndNext()
			if ls.checkNext1('.') {
				if ls.checkNext1('.') {
					return tkDots
				}
				return tkConcat
			}
			if !isDigit(ls.current) {
				return '.'
			}
			return ls.readNumeral(tok)
		case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
			return ls.readNumeral(tok)
		case eoz:
			return tkEOS
		default:
			if isAlpha(ls.current) {
				for {
					ls.saveAndNext()
					if !isAlnum(ls.current) {
						break
					}
				}
				if kw, ok := reservedWords[string(ls.buff)]; ok {
					if kw != tkGlobal || !ls.compatGlobal {
						return kw
					}
				}
				tok.s = ls.copyTokenBytes(ls.buff)
				return tkName
			}
			c := ls.current
			ls.nextChar()
			return c
		}
	}
}

func (ls *lexState) next() {
	ls.lastline = ls.linenumber
	if ls.lookahead.tok != tkEOS {
		ls.t = ls.lookahead
		ls.lookahead.tok = tkEOS
	} else {
		ls.t.tok = ls.llex(&ls.t)
	}
}

func (ls *lexState) lookAhead() int {
	ls.lookahead.tok = ls.llex(&ls.lookahead)
	return ls.lookahead.tok
}
