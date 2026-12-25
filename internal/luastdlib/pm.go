package luastdlib

import (
	"errors"
	"fmt"
	"strings"
	"unsafe"
)

const (
	// MaxCaptures matches LUA_MAXCAPTURES in Lua 5.5.1 lstrlib.c.
	MaxCaptures = 32
	// MaxCCalls matches MAXCCALLS in Lua 5.5.1 lstrlib.c.
	MaxCCalls = 200

	capUnfinished = -1
	capPosition   = -2

	lEsc     = '%'
	specials = "^$*+?.([%-"
)

var (
	errPatternTooComplex  = errors.New("pattern too complex")
	errTooManyCaptures    = errors.New("too many captures")
	errInvalidCapture     = errors.New("invalid pattern capture")
	errUnfinishedCapture  = errors.New("unfinished capture")
	errMalformedEndsEsc   = errors.New("malformed pattern (ends with '%')")
	errMalformedMissingBr = errors.New("malformed pattern (missing ']')")
	errMalformedBalance   = errors.New("malformed pattern (missing arguments to '%b')")
	errMalformedFrontier  = errors.New("missing '[' after '%f' in pattern")
	errInvalidReplEsc     = errors.New("invalid use of '%' in replacement string")
	errResultTooLarge     = errors.New("resulting string too large")
)

// LuaBufferSize matches PUC-Rio luaconf.h:724 (LUAL_BUFFERSIZE = 16 * sizeof(void*) * sizeof(lua_Number)).
const LuaBufferSize = 16 * int(unsafe.Sizeof(uintptr(0))) * int(unsafe.Sizeof(float64(0)))

// NextBufferSize mirrors PUC-Rio lauxlib.c:559-569 (newbuffsize) when a logical Lua
// buffer grows past its current capacity.
func NextBufferSize(curCap, curLen, extra, maxLen int) (int, bool) {
	if int64(extra) >= int64(maxLen)-int64(curLen) {
		return 0, false
	}
	newCap := curCap
	if newCap <= maxLen/3*2 {
		newCap += newCap >> 1
	}
	if need := curLen + extra + 1; newCap < need {
		newCap = need
	}
	return newCap, true
}

// CaptureVal represents a Lua pattern capture: either a substring capture
// or a 1-based byte position capture produced by "()".
type CaptureVal struct {
	IsPos bool
	Str   string
	Pos   int64
}

type pmCapture struct {
	init int
	len  int // >= 0 substring length, capUnfinished, or capPosition
}

type matchState struct {
	src        string
	pat        string
	matchDepth int
	level      int
	capture    [MaxCaptures]pmCapture
}

func (ms *matchState) prep(src, pat string) {
	ms.src = src
	ms.pat = pat
}

func (ms *matchState) reprep() {
	ms.matchDepth = MaxCCalls
	ms.level = 0
}

// posrelatI translates a Lua 1-based relative initial position (negative counts
// back from end), clipping the result to [1, inf). Mirrors posrelatI in lstrlib.c.
func posrelatI(pos int64, l int) int {
	if pos > 0 {
		if pos > int64(l)+1 {
			return l + 2
		}
		return int(pos)
	}
	if pos == 0 {
		return 1
	}
	if pos < -int64(l) {
		return 1
	}
	return l + int(pos) + 1
}

func (ms *matchState) checkCapture(ch byte) (int, error) {
	l := int(ch) - '1'
	if l < 0 || l >= ms.level || ms.capture[l].len == capUnfinished {
		return 0, fmt.Errorf("invalid capture index %%%d", l+1)
	}
	return l, nil
}

func (ms *matchState) captureToClose() (int, error) {
	for level := ms.level - 1; level >= 0; level-- {
		if ms.capture[level].len == capUnfinished {
			return level, nil
		}
	}
	return 0, errInvalidCapture
}

func (ms *matchState) classEnd(p int) (int, error) {
	c := ms.pat[p]
	p++
	switch c {
	case lEsc:
		if p == len(ms.pat) {
			return 0, errMalformedEndsEsc
		}
		return p + 1, nil
	case '[':
		if p < len(ms.pat) && ms.pat[p] == '^' {
			p++
		}
		for {
			if p == len(ms.pat) {
				return 0, errMalformedMissingBr
			}
			ch := ms.pat[p]
			p++
			if ch == lEsc && p < len(ms.pat) {
				p++ // skip escapes (e.g. '%]')
			}
			if p < len(ms.pat) && ms.pat[p] == ']' {
				break
			}
		}
		return p + 1, nil
	default:
		return p, nil
	}
}

func matchClass(c, cl byte) bool {
	var res bool
	switch toLowerASCII(cl) {
	case 'a':
		res = isAlpha(c)
	case 'c':
		res = isCntrl(c)
	case 'd':
		res = isDigit(c)
	case 'g':
		res = isGraph(c)
	case 'l':
		res = isLower(c)
	case 'p':
		res = isPunct(c)
	case 's':
		res = isSpace(c)
	case 'u':
		res = isUpper(c)
	case 'w':
		res = isAlnum(c)
	case 'x':
		res = isXDigit(c)
	case 'z':
		res = (c == 0)
	default:
		return cl == c
	}
	if isLower(cl) {
		return res
	}
	return !res
}

func (ms *matchState) matchBracketClass(c byte, p, ec int) bool {
	sig := true
	if ms.pat[p+1] == '^' {
		sig = false
		p++ // skip '^'
	}
	for p++; p < ec; p++ {
		if ms.pat[p] == lEsc {
			p++
			if matchClass(c, ms.pat[p]) {
				return sig
			}
		} else if p+2 < ec && ms.pat[p+1] == '-' {
			lo := ms.pat[p]
			hi := ms.pat[p+2]
			p += 2
			if lo <= c && c <= hi {
				return sig
			}
		} else if ms.pat[p] == c {
			return sig
		}
	}
	return !sig
}

func (ms *matchState) singleMatch(s, p, ep int) bool {
	if s >= len(ms.src) {
		return false
	}
	c := ms.src[s]
	switch ms.pat[p] {
	case '.':
		return true
	case lEsc:
		return matchClass(c, ms.pat[p+1])
	case '[':
		return ms.matchBracketClass(c, p, ep-1)
	default:
		return ms.pat[p] == c
	}
}

func (ms *matchState) matchBalance(s, p int) (int, error) {
	if p >= len(ms.pat)-1 {
		return -1, errMalformedBalance
	}
	if s >= len(ms.src) || ms.src[s] != ms.pat[p] {
		return -1, nil
	}
	b := ms.pat[p]
	e := ms.pat[p+1]
	cont := 1
	for s++; s < len(ms.src); s++ {
		if ms.src[s] == e {
			cont--
			if cont == 0 {
				return s + 1, nil
			}
		} else if ms.src[s] == b {
			cont++
		}
	}
	return -1, nil
}

func (ms *matchState) maxExpand(s, p, ep int) (int, error) {
	i := 0
	for ms.singleMatch(s+i, p, ep) {
		i++
	}
	for i >= 0 {
		res, err := ms.match(s+i, ep+1)
		if err != nil {
			return -1, err
		}
		if res >= 0 {
			return res, nil
		}
		i--
	}
	return -1, nil
}

func (ms *matchState) minExpand(s, p, ep int) (int, error) {
	for {
		res, err := ms.match(s, ep+1)
		if err != nil {
			return -1, err
		}
		if res >= 0 {
			return res, nil
		}
		if !ms.singleMatch(s, p, ep) {
			return -1, nil
		}
		s++
	}
}

func (ms *matchState) startCapture(s, p, what int) (int, error) {
	level := ms.level
	if level >= MaxCaptures {
		return -1, errTooManyCaptures
	}
	ms.capture[level].init = s
	ms.capture[level].len = what
	ms.level = level + 1
	res, err := ms.match(s, p)
	if err != nil {
		ms.level--
		return -1, err
	}
	if res < 0 {
		ms.level--
	}
	return res, nil
}

func (ms *matchState) endCapture(s, p int) (int, error) {
	l, err := ms.captureToClose()
	if err != nil {
		return -1, err
	}
	ms.capture[l].len = s - ms.capture[l].init
	res, err := ms.match(s, p)
	if err != nil {
		ms.capture[l].len = capUnfinished
		return -1, err
	}
	if res < 0 {
		ms.capture[l].len = capUnfinished
	}
	return res, nil
}

func (ms *matchState) matchCapture(s int, ch byte) (int, error) {
	l, err := ms.checkCapture(ch)
	if err != nil {
		return -1, err
	}
	capLen := ms.capture[l].len
	if capLen < 0 {
		// Position capture has CAP_POSITION (-2); in Lua C cast to size_t is huge so never matches.
		return -1, nil
	}
	init := ms.capture[l].init
	if len(ms.src)-s >= capLen && ms.src[init:init+capLen] == ms.src[s:s+capLen] {
		return s + capLen, nil
	}
	return -1, nil
}

func (ms *matchState) match(s, p int) (int, error) {
	if ms.matchDepth == 0 {
		return -1, errPatternTooComplex
	}
	ms.matchDepth--
	defer func() { ms.matchDepth++ }()

	for {
		if p == len(ms.pat) {
			return s, nil
		}
		switch ms.pat[p] {
		case '(':
			if p+1 < len(ms.pat) && ms.pat[p+1] == ')' {
				return ms.startCapture(s, p+2, capPosition)
			}
			return ms.startCapture(s, p+1, capUnfinished)
		case ')':
			return ms.endCapture(s, p+1)
		case '$':
			if p+1 != len(ms.pat) {
				goto dflt
			}
			if s == len(ms.src) {
				return s, nil
			}
			return -1, nil
		case lEsc:
			if p+1 == len(ms.pat) {
				goto dflt
			}
			switch ms.pat[p+1] {
			case 'b':
				ns, err := ms.matchBalance(s, p+2)
				if err != nil {
					return -1, err
				}
				if ns < 0 {
					return -1, nil
				}
				s = ns
				p += 4
				continue
			case 'f':
				p += 2
				if p >= len(ms.pat) || ms.pat[p] != '[' {
					return -1, errMalformedFrontier
				}
				ep, err := ms.classEnd(p)
				if err != nil {
					return -1, err
				}
				var prev, curr byte
				if s > 0 {
					prev = ms.src[s-1]
				}
				if s < len(ms.src) {
					curr = ms.src[s]
				}
				if !ms.matchBracketClass(prev, p, ep-1) && ms.matchBracketClass(curr, p, ep-1) {
					p = ep
					continue
				}
				return -1, nil
			case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
				ns, err := ms.matchCapture(s, ms.pat[p+1])
				if err != nil {
					return -1, err
				}
				if ns < 0 {
					return -1, nil
				}
				s = ns
				p += 2
				continue
			default:
				goto dflt
			}
		}

	dflt:
		ep, err := ms.classEnd(p)
		if err != nil {
			return -1, err
		}
		var suffix byte
		if ep < len(ms.pat) {
			suffix = ms.pat[ep]
		}
		if !ms.singleMatch(s, p, ep) {
			if suffix == '*' || suffix == '?' || suffix == '-' {
				p = ep + 1
				continue
			}
			return -1, nil
		}
		switch suffix {
		case '?':
			res, err := ms.match(s+1, ep+1)
			if err != nil {
				return -1, err
			}
			if res >= 0 {
				return res, nil
			}
			p = ep + 1
			continue
		case '+':
			return ms.maxExpand(s+1, p, ep)
		case '*':
			return ms.maxExpand(s, p, ep)
		case '-':
			return ms.minExpand(s, p, ep)
		default:
			s++
			p = ep
			continue
		}
	}
}

func (ms *matchState) getOneCapture(i, s, e int) (CaptureVal, error) {
	if i >= ms.level {
		if i != 0 {
			return CaptureVal{}, fmt.Errorf("invalid capture index %%%d", i+1)
		}
		return CaptureVal{Str: ms.src[s:e]}, nil
	}
	capLen := ms.capture[i].len
	init := ms.capture[i].init
	if capLen == capUnfinished {
		return CaptureVal{}, errUnfinishedCapture
	}
	if capLen == capPosition {
		return CaptureVal{IsPos: true, Pos: int64(init) + 1}, nil
	}
	return CaptureVal{Str: ms.src[init : init+capLen]}, nil
}

func (ms *matchState) collectCaptures(s, e int, includeWhole bool) ([]CaptureVal, error) {
	nlevels := ms.level
	if nlevels == 0 && includeWhole {
		nlevels = 1
	}
	if nlevels == 0 {
		return nil, nil
	}
	res := make([]CaptureVal, nlevels)
	for i := 0; i < nlevels; i++ {
		cv, err := ms.getOneCapture(i, s, e)
		if err != nil {
			return nil, err
		}
		res[i] = cv
	}
	return res, nil
}

// Find implements Lua 5.5.1 string.find(s, pattern [, init [, plain]]).
// init is a 1-based Lua index (negative counts from end; 0 clips to 1).
// Returns 1-based inclusive start and end byte positions, any explicit captures,
// whether a match was found, and any pattern error.
func Find(s, pattern string, init int, plain bool) (start, end int, captures []CaptureVal, found bool, err error) {
	init0 := posrelatI(int64(init), len(s)) - 1
	if init0 > len(s) {
		return 0, 0, nil, false, nil
	}
	if plain || !strings.ContainsAny(pattern, specials) {
		idx := strings.Index(s[init0:], pattern)
		if idx < 0 {
			return 0, 0, nil, false, nil
		}
		st := init0 + idx
		return st + 1, st + len(pattern), nil, true, nil
	}
	var ms matchState
	anchor := len(pattern) > 0 && pattern[0] == '^'
	p := pattern
	if anchor {
		p = pattern[1:]
	}
	ms.prep(s, p)
	s1 := init0
	for {
		ms.reprep()
		res, merr := ms.match(s1, 0)
		if merr != nil {
			return 0, 0, nil, false, merr
		}
		if res >= 0 {
			caps, cerr := ms.collectCaptures(0, 0, false)
			if cerr != nil {
				return 0, 0, nil, false, cerr
			}
			return s1 + 1, res, caps, true, nil
		}
		if s1 >= len(s) || anchor {
			break
		}
		s1++
	}
	return 0, 0, nil, false, nil
}

// Match implements Lua 5.5.1 string.match(s, pattern [, init]).
// init is a 1-based Lua index (negative counts from end; 0 clips to 1).
// If the pattern specifies no captures, the single returned capture is the whole match.
func Match(s, pattern string, init int) (captures []CaptureVal, found bool, err error) {
	init0 := posrelatI(int64(init), len(s)) - 1
	if init0 > len(s) {
		return nil, false, nil
	}
	var ms matchState
	anchor := len(pattern) > 0 && pattern[0] == '^'
	p := pattern
	if anchor {
		p = pattern[1:]
	}
	ms.prep(s, p)
	s1 := init0
	for {
		ms.reprep()
		res, merr := ms.match(s1, 0)
		if merr != nil {
			return nil, false, merr
		}
		if res >= 0 {
			caps, cerr := ms.collectCaptures(s1, res, true)
			if cerr != nil {
				return nil, false, cerr
			}
			return caps, true, nil
		}
		if s1 >= len(s) || anchor {
			break
		}
		s1++
	}
	return nil, false, nil
}

// GMatchIter iterates over all matches of a Lua pattern in a subject string.
type GMatchIter struct {
	srcPos    int
	lastMatch int
	ms        matchState
}

// GMatch implements Lua 5.5.1 string.gmatch(s, pattern [, init]).
// Note: like Lua 5.4/5.5, leading '^' is treated literally rather than as an anchor.
func GMatch(s, pattern string, init int) *GMatchIter {
	init0 := posrelatI(int64(init), len(s)) - 1
	if init0 > len(s) {
		init0 = len(s) + 1
	}
	it := &GMatchIter{
		srcPos:    init0,
		lastMatch: -1,
	}
	it.ms.prep(s, pattern)
	return it
}

// CloneDetached returns an independent copy of it with cloned subject/pattern strings
func (it *GMatchIter) CloneDetached() *GMatchIter {
	if it == nil {
		return nil
	}
	cp := *it
	cp.ms.src = strings.Clone(it.ms.src)
	cp.ms.pat = strings.Clone(it.ms.pat)
	return &cp
}

// Clone copies the cursor and shares the immutable strings from the template.
func (it *GMatchIter) Clone() *GMatchIter {
	if it == nil {
		return nil
	}
	cp := *it
	return &cp
}

// Next advances the iterator to the next match.
func (it *GMatchIter) Next() (captures []CaptureVal, ok bool, err error) {
	for src := it.srcPos; src <= len(it.ms.src); src++ {
		it.ms.reprep()
		e, merr := it.ms.match(src, 0)
		if merr != nil {
			return nil, false, merr
		}
		if e >= 0 && e != it.lastMatch {
			it.srcPos = e
			it.lastMatch = e
			caps, cerr := it.ms.collectCaptures(src, e, true)
			if cerr != nil {
				return nil, false, cerr
			}
			return caps, true, nil
		}
	}
	it.srcPos = len(it.ms.src) + 1
	return nil, false, nil
}

// GSubConfig configures GSubRun with Lua 5.5.1 replacement and logical buffer hooks.
type GSubConfig struct {
	MaxRepl   int
	MaxLen    int
	OnGrow    func(newCap, curLen int, addVal bool) ([]byte, error)
	GetRepl   func() (string, error)
	FormatPos func(pos int64) (string, error)
	Lookup    func(key CaptureVal) (string, bool, error)
	FnRepl    func(captures []CaptureVal) (string, bool, error)
}

// gsubState separates Lua 5.5.1's logical luaL_Buffer threshold (LuaBufferSize + NextBufferSize,
// triggering OnGrow/box creation at the exact official point) from Go's physical staging slice
// (which stays on the stack for short strings and avoids copying unmatched prefixes until a
// replacement actually changes the string). When OnGrow returns a backing slice, gsubState
// switches directly to it so custom MemoryResource allocations hold the actual working buffer.
type gsubState struct {
	logicalCap int
	logicalLen int
	maxLen     int
	srcHint    int
	heapBuf    []byte
	onGrow     func(newCap, curLen int, addVal bool) ([]byte, error)
	formatPos  func(pos int64) (string, error)
}

//go:noinline
func (g *gsubState) growLogicalSlow(buf []byte, extra int, addVal bool) ([]byte, error) {
	nextCap, ok := NextBufferSize(g.logicalCap, g.logicalLen, extra, g.maxLen)
	if !ok {
		return nil, errResultTooLarge
	}
	if g.onGrow != nil {
		nb, err := g.onGrow(nextCap, len(buf), addVal)
		if err != nil {
			return nil, err
		}
		if nb != nil {
			if len(nb) < len(buf) {
				copy(nb[:len(buf)], buf)
			}
			buf = nb[:len(buf):cap(nb)]
			g.heapBuf = buf
		}
	}
	g.logicalCap = nextCap
	g.logicalLen += extra
	return buf, nil
}

func (g *gsubState) advanceLogical(buf []byte, extra int, addVal bool) ([]byte, error) {
	if extra <= 0 {
		return buf, nil
	}
	if g.logicalLen+extra <= g.logicalCap {
		g.logicalLen += extra
		return buf, nil
	}
	return g.growLogicalSlow(buf, extra, addVal)
}

//go:noinline
func (g *gsubState) growPhysBuf(buf []byte, extra int) []byte {
	need := len(buf) + extra
	newCap := max(cap(buf)*2, need)
	if g.srcHint > newCap {
		newCap = g.srcHint
	}
	next := make([]byte, len(buf), newCap)
	copy(next, buf)
	g.heapBuf = next
	return next
}

func (g *gsubState) appendPhysStr(buf []byte, str string) []byte {
	if len(str) == 0 {
		return buf
	}
	if len(buf)+len(str) > cap(buf) {
		buf = g.growPhysBuf(buf, len(str))
	}
	return append(buf, str...)
}

func (g *gsubState) appendPiece(buf []byte, str string, addVal bool) ([]byte, error) {
	if len(str) == 0 {
		return buf, nil
	}
	var err error
	if buf, err = g.advanceLogical(buf, len(str), addVal); err != nil {
		return nil, err
	}
	return g.appendPhysStr(buf, str), nil
}

func (g *gsubState) appendByte(buf []byte, c byte) ([]byte, error) {
	var err error
	if buf, err = g.advanceLogical(buf, 1, false); err != nil {
		return nil, err
	}
	if len(buf)+1 > cap(buf) {
		buf = g.growPhysBuf(buf, 1)
	}
	return append(buf, c), nil
}

func (g *gsubState) expandReplTemplate(ms *matchState, buf []byte, news string, s, e int) ([]byte, error) {
	var err error
	for len(news) > 0 {
		idx := strings.IndexByte(news, lEsc)
		if idx < 0 {
			return g.appendPiece(buf, news, false)
		}
		if buf, err = g.appendPiece(buf, news[:idx], false); err != nil {
			return nil, err
		}
		if idx+1 >= len(news) {
			return nil, errInvalidReplEsc
		}
		ch := news[idx+1]
		switch {
		case ch == lEsc:
			if buf, err = g.appendByte(buf, lEsc); err != nil {
				return nil, err
			}
		case ch == '0':
			if buf, err = g.appendPiece(buf, ms.src[s:e], false); err != nil {
				return nil, err
			}
		case isDigit(ch):
			cv, cerr := ms.getOneCapture(int(ch-'1'), s, e)
			if cerr != nil {
				return nil, cerr
			}
			if cv.IsPos {
				posStr, ferr := g.formatPos(cv.Pos)
				if ferr != nil {
					return nil, ferr
				}
				if buf, err = g.appendPiece(buf, posStr, true); err != nil {
					return nil, err
				}
			} else {
				if buf, err = g.appendPiece(buf, cv.Str, false); err != nil {
					return nil, err
				}
			}
		default:
			return nil, errInvalidReplEsc
		}
		news = news[idx+2:]
	}
	return buf, nil
}

// GSubRun executes Lua 5.5.1 string.gsub with exact logical luaL_Buffer growth timing.
// Reports whether any replacement changed the string so callers can return live slot 1
// directly when !changed (matching lstrlib.c:985-991).
func GSubRun(s, pattern string, cfg GSubConfig) (string, int, bool, error) {
	maxRepl := cfg.MaxRepl
	maxLen := cfg.MaxLen
	anchor := len(pattern) > 0 && pattern[0] == '^'
	p := pattern
	if anchor {
		p = pattern[1:]
	}
	var ms matchState
	ms.prep(s, p)

	var stack [64]byte
	buf := stack[:0]
	gs := gsubState{
		logicalCap: LuaBufferSize,
		maxLen:     maxLen,
		srcHint:    min(len(s), LuaBufferSize),
		onGrow:     cfg.OnGrow,
		formatPos:  cfg.FormatPos,
	}
	src := 0
	copied := 0
	lastMatch := -1
	n := 0
	changed := false

	for n < maxRepl {
		ms.reprep()
		e, err := ms.match(src, 0)
		if err != nil {
			return "", 0, false, err
		}
		if e >= 0 && e != lastMatch {
			n++
			if cfg.GetRepl != nil {
				repl, rerr := cfg.GetRepl()
				if rerr != nil {
					return "", 0, false, rerr
				}
				buf = gs.appendPhysStr(buf, s[copied:src])
				if buf, err = gs.expandReplTemplate(&ms, buf, repl, src, e); err != nil {
					return "", 0, false, err
				}
				changed = true
				copied = e
			} else {
				var (
					rep string
					ok  bool
				)
				if cfg.Lookup != nil {
					key, kerr := ms.getOneCapture(0, src, e)
					if kerr != nil {
						return "", 0, false, kerr
					}
					rep, ok, err = cfg.Lookup(key)
				} else {
					caps, cerr := ms.collectCaptures(src, e, true)
					if cerr != nil {
						return "", 0, false, cerr
					}
					rep, ok, err = cfg.FnRepl(caps)
				}
				if err != nil {
					return "", 0, false, err
				}
				if ok {
					if buf, err = gs.advanceLogical(buf, len(rep), true); err != nil {
						return "", 0, false, err
					}
					buf = gs.appendPhysStr(buf, s[copied:src])
					buf = gs.appendPhysStr(buf, rep)
					changed = true
					copied = e
				} else if buf, err = gs.advanceLogical(buf, e-src, false); err != nil {
					return "", 0, false, err
				}
			}
			src = e
			lastMatch = e
		} else if src < len(s) {
			if buf, err = gs.advanceLogical(buf, 1, false); err != nil {
				return "", 0, false, err
			}
			src++
		} else {
			break
		}
		if anchor {
			break
		}
	}
	if !changed {
		return s, n, false, nil
	}
	var tailErr error
	if buf, tailErr = gs.advanceLogical(buf, len(s)-src, false); tailErr != nil {
		return "", 0, false, tailErr
	}
	buf = gs.appendPhysStr(buf, s[copied:])
	if gs.heapBuf != nil {
		return unsafe.String(unsafe.SliceData(buf), len(buf)), n, true, nil
	}
	return string(buf), n, true, nil
}
