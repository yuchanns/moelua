package luastdlib

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runLua55(t *testing.T, script string) string {
	t.Helper()
	bin := os.Getenv("LUA55_BIN")
	if bin == "" {
		bin = filepath.Join("..", "..", "build", "lua55_o2")
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skipf("reference lua55_o2 binary missing at %s (run `make tools LUA55_SRC=...`)", bin)
	}
	cmd := exec.Command(bin, "-")
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("lua55_o2 failed: %v\nstderr:\n%s\nstdout:\n%s", err, stderr.String(), stdout.String())
	}
	return stdout.String()
}

func luaQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, "\\x%02x", s[i])
	}
	b.WriteByte('"')
	return b.String()
}

func encodeCaps(caps []CaptureVal) string {
	parts := make([]string, len(caps))
	for i, c := range caps {
		if c.IsPos {
			parts[i] = fmt.Sprintf("P:%d", c.Pos)
		} else {
			parts[i] = "S:" + hex.EncodeToString([]byte(c.Str))
		}
	}
	return strings.Join(parts, ",")
}

func testGSub(s, pat string, repl func([]CaptureVal) (string, bool, error), maxRepl int) (string, int, error) {
	var sb strings.Builder
	n, changed, err := GSubTo(&sb, s, pat, repl, maxRepl, nil)
	if err != nil {
		return "", 0, err
	}
	if !changed {
		return s, n, nil
	}
	return sb.String(), n, nil
}

func testGSubString(s, pat, repl string, maxRepl int) (string, int, error) {
	var sb strings.Builder
	n, changed, err := GSubStringTo(&sb, s, pat, repl, maxRepl, nil)
	if err != nil {
		return "", 0, err
	}
	if !changed {
		return s, n, nil
	}
	return sb.String(), n, nil
}

func testGSubTable(s, pat string, lookup func(CaptureVal) (string, bool, error), maxRepl int) (string, int, error) {
	var sb strings.Builder
	n, changed, err := GSubTableTo(&sb, s, pat, lookup, maxRepl, nil)
	if err != nil {
		return "", 0, err
	}
	if !changed {
		return s, n, nil
	}
	return sb.String(), n, nil
}

// =============================================================================
// 1. Pattern Matching Tests (pm.go)
// =============================================================================

func TestPMBasicAndOfficial(t *testing.T) {
	// Empty patterns and embedded NULs (pm.lua lines 22-40)
	s, e, caps, ok, err := FindWithCancel("", "", 1, false, nil)
	if err != nil || !ok || s != 1 || e != 0 || len(caps) != 0 {
		t.Fatalf("Find('', '') = (%d,%d,%v,%v,%v)", s, e, caps, ok, err)
	}
	s, e, _, ok, err = FindWithCancel("alo", "", 1, false, nil)
	if err != nil || !ok || s != 1 || e != 0 {
		t.Fatalf("Find('alo', '') = (%d,%d,%v,%v)", s, e, ok, err)
	}
	s, e, _, ok, err = FindWithCancel("a\x00o a\x00o a\x00o", "a\x00o", 2, false, nil)
	if err != nil || !ok || s != 5 || e != 7 {
		t.Fatalf("Find embedded nul = (%d,%d,%v,%v)", s, e, ok, err)
	}
	s, e, _, ok, err = FindWithCancel("a\x00a\x00a\x00a\x00\x00ab", "\x00ab", 2, false, nil)
	if err != nil || !ok || s != 9 || e != 11 {
		t.Fatalf("Find nul at end = (%d,%d,%v,%v)", s, e, ok, err)
	}
	_, _, _, ok, err = FindWithCancel("a\x00a\x00a\x00a\x00\x00ab", "b\x00", 1, false, nil)
	if err != nil || ok {
		t.Fatalf("Find('...ab', 'b\\0') expected not found")
	}
	_, _, _, ok, err = FindWithCancel("", "\x00", 1, false, nil)
	if err != nil || ok {
		t.Fatalf("Find('', '\\0') expected not found")
	}
	s, e, _, ok, err = FindWithCancel("alo(.)alo", "(.)", 1, true, nil)
	if err != nil || !ok || s != 4 || e != 6 {
		t.Fatalf("Find plain = (%d,%d,%v,%v)", s, e, ok, err)
	}
	s, _, _, ok, err = FindWithCancel("abc\x00\x00", "\x00.", 1, false, nil)
	if err != nil || !ok || s != 4 {
		t.Fatalf("Find magic char after nul = (%d,%v,%v)", s, ok, err)
	}
	s, _, _, ok, err = FindWithCancel("b$a", "$\x00?", 1, false, nil)
	if err != nil || !ok || s != 2 {
		t.Fatalf("Find $\\0? = (%d,%v,%v)", s, ok, err)
	}

	// Big strings without stack/complexity overflow (pm.lua lines 264-267)
	bigA := strings.Repeat("a", 300000)
	_, _, _, ok, err = FindWithCancel(bigA, "^a*.?$", 1, false, nil)
	if err != nil || !ok {
		t.Fatalf("big ^a*.?$ failed: ok=%v err=%v", ok, err)
	}
	_, _, _, ok, err = FindWithCancel(bigA, "^a*.?b$", 1, false, nil)
	if err != nil || ok {
		t.Fatalf("big ^a*.?b$ expected false: ok=%v err=%v", ok, err)
	}
	_, _, _, ok, err = FindWithCancel(bigA, "^a-.?$", 1, false, nil)
	if err != nil || !ok {
		t.Fatalf("big ^a-.?$ failed: ok=%v err=%v", ok, err)
	}

	// Recursion depth cap MAXCCALLS = 200 (cstack.lua lines 35-44)
	c80, ok, err := MatchWithCancel(strings.Repeat("a", 80), strings.Repeat(".?", 80), 1, nil)
	if err != nil || !ok || len(c80) != 1 || len(c80[0].Str) != 80 {
		t.Fatalf("depth 80 failed: ok=%v err=%v", ok, err)
	}
	_, _, err = MatchWithCancel(strings.Repeat("a", 2000), strings.Repeat(".?", 2000), 1, nil)
	if err == nil || !strings.Contains(err.Error(), "pattern too complex") {
		t.Fatalf("expected 'pattern too complex', got %v", err)
	}

	// GMatch repeated call after pattern-too-complex error (pm.lua lines 350-357)
	it := GMatchWithCancel(strings.Repeat("a", 20000), strings.Repeat("a?", 20000), 1, nil)
	_, _, err1 := it.Next()
	_, _, err2 := it.Next()
	if err1 == nil || !strings.Contains(err1.Error(), "too complex") ||
		err2 == nil || !strings.Contains(err2.Error(), "too complex") {
		t.Fatalf("expected repeated complexity errors, got %v / %v", err1, err2)
	}

	// MaxCaptures = 32 limit
	pat32 := strings.Repeat("(a)", 32)
	caps32, ok, err := MatchWithCancel(strings.Repeat("a", 32), pat32, 1, nil)
	if err != nil || !ok || len(caps32) != 32 {
		t.Fatalf("32 captures failed: len=%d ok=%v err=%v", len(caps32), ok, err)
	}
	pat33 := strings.Repeat("(a)", 33)
	_, _, err = MatchWithCancel(strings.Repeat("a", 33), pat33, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "too many captures") {
		t.Fatalf("expected 'too many captures', got %v", err)
	}

	// Malformed patterns (pm.lua lines 389-406)
	malformed := []struct {
		pat string
		sub string
	}{
		{"(.", "unfinished capture"},
		{".)", "invalid pattern capture"},
		{"[a", "malformed"},
		{"[]", "malformed"},
		{"[^]", "malformed"},
		{"[a%]", "malformed"},
		{"[a%", "malformed"},
		{"%b", "malformed"},
		{"%ba", "malformed"},
		{"%", "malformed"},
		{"%f", "missing"},
		{"(%0)", "invalid capture index %0"},
		{"(%1)", "invalid capture index %1"},
	}
	for _, tc := range malformed {
		_, _, _, _, err := FindWithCancel("a", tc.pat, 1, false, nil)
		if err == nil || !strings.Contains(err.Error(), tc.sub) {
			t.Errorf("Find('a', %q): expected error containing %q, got %v", tc.pat, tc.sub, err)
		}
	}

	// GSub function and table replacements + maxRepl + unchanged optimization
	res, n, err := testGSub("um (dois) tres (quatro)", "(%(%w+%))", func(caps []CaptureVal) (string, bool, error) {
		return strings.ToUpper(caps[0].Str), true, nil
	}, -1)
	if err != nil || res != "um (DOIS) tres (QUATRO)" || n != 2 {
		t.Fatalf("GSub func = (%q, %d, %v)", res, n, err)
	}

	// GSub with callback returning changed=false keeps original text while counting matches
	var seen []string
	res, n, err = testGSub("first second word", "%w+", func(caps []CaptureVal) (string, bool, error) {
		seen = append(seen, caps[0].Str)
		return "", false, nil
	}, 2)
	if err != nil || res != "first second word" || n != 2 || strings.Join(seen, ",") != "first,second" {
		t.Fatalf("GSub unchanged = (%q, %d, %v, %v)", res, n, seen, err)
	}

	// GSub with maxRepl == 0 performs 0 replacements
	res, n, err = testGSubString("abc", ".", "x", 0)
	if err != nil || res != "abc" || n != 0 {
		t.Fatalf("GSub maxRepl=0 = (%q, %d, %v)", res, n, err)
	}

	// GSubTable with position capture and substring capture (pm.lua lines 284-290)
	tbl := map[string]string{"a": "AA", "l": ""}
	res, n, err = testGSubTable("alo alo", "(.)", func(key CaptureVal) (string, bool, error) {
		v, ok := tbl[key.Str]
		return v, ok, nil
	}, -1)
	if err != nil || res != "AAo AAo" || n != 7 {
		t.Fatalf("GSubTable = (%q, %d, %v)", res, n, err)
	}
	posTbl := map[int64]string{1: "x", 2: "yy", 3: "zzz"}
	res, _, err = testGSubTable("alo alo", "().", func(key CaptureVal) (string, bool, error) {
		if !key.IsPos {
			t.Fatalf("expected position key")
		}
		v, ok := posTbl[key.Pos]
		return v, ok, nil
	}, -1)
	if err != nil || res != "xyyzzz alo" {
		t.Fatalf("GSubTable pos = (%q, %v)", res, err)
	}

	// GSubString errors (pm.lua lines 256-259)
	for _, tc := range []struct {
		pat, repl, wantErr string
	}{
		{".", "%2", "invalid capture index %2"},
		{".", "%x", "invalid use of '%'"},
		{"a", "%", "invalid use of '%'"},
		{"(a", "%1", "unfinished capture"},
	} {
		_, _, err := testGSubString("alo", tc.pat, tc.repl, -1)
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("GSubString(%q, %q): want err %q, got %v", tc.pat, tc.repl, tc.wantErr, err)
		}
	}
}

func TestPMDifferential(t *testing.T) {
	// Build all 256 bytes string for full character class equivalence
	var allBytesBuf [256]byte
	for i := 0; i < 256; i++ {
		allBytesBuf[i] = byte(i)
	}
	allBytes := string(allBytesBuf[:])

	type findCase struct {
		s, pat string
		init   int
		plain  bool
	}
	findCases := []findCase{
		{"", "", 1, false},
		{"", "", 2, false},
		{"alo", "", 1, false},
		{"alo123alo", "12", 1, false},
		{"alo123alo", "^12", 1, false},
		{"alo123alo", "alo", -3, false},
		{"alo123alo", "alo", 0, false},
		{"alo123alo", "alo", -100, false},
		{"1234567890123456789", ".45", -9, false},
		{"alo(.)alo", "(.)", 1, true},
		{"a\x00o a\x00o", "a\x00o", 2, false},
		{"a", "%f[a]", 1, false},
		{"a", "%f[^%z]", 1, false},
		{"a", "%f[^%l]", 1, false},
		{"aba", "%f[a%z]", 1, false},
		{"aba", "%f[%z]", 1, false},
		{"aba", "%f[%l%z]", 1, false},
		{"aba", "%f[^%l%z]", 1, false},
		{" alo aalo allo", "%f[%S].-%f[%s].-%f[%S]", 1, false},
		{"abc\x00efg", "%\x00", 1, false},
		{"b$a", "$\x00?", 1, false},
		{"hello (world)", "(%w+) %((%w+)%)", 1, false},
		{"0123456789", "(.+(.?)())", 1, false},
	}

	type matchCase struct {
		s, pat string
		init   int
	}
	matchCases := []matchCase{
		{"aaab", ".*b", 1},
		{"aaa", ".*a", 1},
		{"b", ".*b", 1},
		{"aaab", ".+b", 1},
		{"b", ".+b", 1},
		{"aaab", ".?b", 1},
		{"aa", "^aa?a?a", 1},
		{"aabaaabaaabaaaba", "b.*b", 1},
		{"aabaaabaaabaaaba", "b.-b", 1},
		{"alo alx 123 b\x00o b\x00o", "((..*) %2)", 1},
		{"axz123= 4= 4 34", "((.+)=(.*)=%3 %2)", 1},
		{"=======", "^(=*)=%1$", 1},
		{"==========", "^([=]*)=%1$", 1},
		{"0123456789", "(.+(.?)())", 1},
		{"a", "()%1", 1},
		{"ab\x00\x01\x02c", "[\x00-\x02]+", 1},
		{"abc\x00efg\x00\x01e\x01g", "%b\x00\x01", 1},
		{"alo (a (b) c) d", "%b()", 1},
		{" alo aalo allo", "%f[%S](.-%f[%s].-%f[%S])", 1},
		{"  \n\r*&\n\r   xuxu  \n\n", "%g%g%g+", 1},
		{"]]]ab", "[^]]+", 1},
	}

	type gmatchCase struct {
		s, pat string
		init   int
	}
	gmatchCases := []gmatchCase{
		{"abcde", "()", 1},
		{"first second word", "%w+", 1},
		{"xuxx uu ppar r", "()(.)%2", 1},
		{"13 14 10 = 11, 15= 16, 22=23", "(%d+)%s*=%s*(%d+)", 1},
		{"10 20 30", "%d+", 3},
		{"11 21 31", "%d+", -4},
		{"11 21 31", "%w*", 9},
		{"11 21 31", "%w*", 10},
		{"a  \nbc\t\td", "()%s*()", 1},
		{"alo alo th02 is 1hat", "()%f[%w%d]", 1},
		{"a^b^c", "^", 1},
	}

	type gsubCase struct {
		s, pat, repl string
		maxRepl      int // -1 means default/omitted
	}
	gsubCases := []gsubCase{
		{"a b cd", " *", "-", -1},
		{"  alo alo  ", "^%s*(.-)%s*$", "%1", -1},
		{"alo  alo  \n 123\n ", "%s+", " ", -1},
		{"alo alo", "()[al]", "%1", -1},
		{"abc=xyz", "(%w*)(%p)(%w+)", "%3%2%1-%0", -1},
		{"abc", "%w", "%1%0", -1},
		{"abc", "%w+", "%0%1", -1},
		{"abc", "$", "\x00xy", -1},
		{"", "^", "r", -1},
		{"", "$", "r", -1},
		{"abcde", ".", "%0@", 2},
		{"abcde", ".", "%0@", 0},
		{"aaa aa a aaa a", "%f[%w]a", "x", -1},
		{"[[]] [][] [[[[", "%f[[].", "x", -1},
		{"01abc45de3", "%f[%d]", ".", -1},
		{"01abc45 de3x", "%f[%D]%w", ".", -1},
		{"function", "%f[\x01-\xff]%w", ".", -1},
		{"function", "%f[^\x01-\xff]", ".", -1},
		{"alo 'oi' alo", "%b''", `"`, -1},
		{"a", "(a", "x", -1}, // unfinished capture ignored when template doesn't use %1
		// All character classes over all 256 bytes!
		{allBytes, "%a", "", -1},
		{allBytes, "%A", "", -1},
		{allBytes, "%c", "", -1},
		{allBytes, "%C", "", -1},
		{allBytes, "%d", "", -1},
		{allBytes, "%D", "", -1},
		{allBytes, "%g", "", -1},
		{allBytes, "%G", "", -1},
		{allBytes, "%l", "", -1},
		{allBytes, "%L", "", -1},
		{allBytes, "%p", "", -1},
		{allBytes, "%P", "", -1},
		{allBytes, "%s", "", -1},
		{allBytes, "%S", "", -1},
		{allBytes, "%u", "", -1},
		{allBytes, "%U", "", -1},
		{allBytes, "%w", "", -1},
		{allBytes, "%W", "", -1},
		{allBytes, "%x", "", -1},
		{allBytes, "%X", "", -1},
		{allBytes, "%z", "", -1},
		{allBytes, "%Z", "", -1},
		{allBytes, "[a-]", "", -1},
		{allBytes, "[]%%]", "", -1},
		{allBytes, "[a%-z]", "", -1},
		{allBytes, "[%^%[%-a%]%-b]", "", -1},
		{allBytes, "[\xc8-\xd2]", "", -1},
	}

	var script strings.Builder
	script.WriteString(`
local function tohex(s)
  return (s:gsub(".", function(c) return string.format("%02x", c:byte()) end))
end
local function enc(t, start)
  local parts = {}
  for i = start, t.n do
    local v = t[i]
    if type(v) == "number" then parts[#parts+1] = "P:" .. tostring(v)
    else parts[#parts+1] = "S:" .. tohex(v) end
  end
  return table.concat(parts, ",")
end
`)
	for i, tc := range findCases {
		fmt.Fprintf(&script, "do local r=table.pack(string.find(%s,%s,%d,%v)); if not r[1] then print('F%d=NONE') else print('F%d='..r[1]..':'..r[2]..'|'..enc(r,3)) end end\n",
			luaQuote(tc.s), luaQuote(tc.pat), tc.init, tc.plain, i, i)
	}
	for i, tc := range matchCases {
		fmt.Fprintf(&script, "do local r=table.pack(string.match(%s,%s,%d)); if not r[1] then print('M%d=NONE') else print('M%d='..enc(r,1)) end end\n",
			luaQuote(tc.s), luaQuote(tc.pat), tc.init, i, i)
	}
	for i, tc := range gmatchCases {
		fmt.Fprintf(&script, "do local items={}; for a,b,c in string.gmatch(%s,%s,%d) do local r=table.pack(a,b,c); while r.n>0 and r[r.n]==nil do r.n=r.n-1 end; items[#items+1]=enc(r,1) end; print('G%d='..table.concat(items,';')) end\n",
			luaQuote(tc.s), luaQuote(tc.pat), tc.init, i)
	}
	for i, tc := range gsubCases {
		if tc.maxRepl < 0 {
			fmt.Fprintf(&script, "do local r,n=string.gsub(%s,%s,%s); print('S%d='..n..'|'..tohex(r)) end\n",
				luaQuote(tc.s), luaQuote(tc.pat), luaQuote(tc.repl), i)
		} else {
			fmt.Fprintf(&script, "do local r,n=string.gsub(%s,%s,%s,%d); print('S%d='..n..'|'..tohex(r)) end\n",
				luaQuote(tc.s), luaQuote(tc.pat), luaQuote(tc.repl), tc.maxRepl, i)
		}
	}

	out := runLua55(t, script.String())
	gotLua := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			gotLua[k] = v
		}
	}

	for i, tc := range findCases {
		st, en, caps, ok, err := FindWithCancel(tc.s, tc.pat, tc.init, tc.plain, nil)
		if err != nil {
			t.Fatalf("Find case %d unexpected err: %v", i, err)
		}
		var got string
		if !ok {
			got = "NONE"
		} else {
			got = fmt.Sprintf("%d:%d|%s", st, en, encodeCaps(caps))
		}
		want := gotLua[fmt.Sprintf("F%d", i)]
		if got != want {
			t.Errorf("Find[%d] (%q, %q, %d, %v): got %q, lua55 %q", i, tc.s, tc.pat, tc.init, tc.plain, got, want)
		}
	}

	for i, tc := range matchCases {
		caps, ok, err := MatchWithCancel(tc.s, tc.pat, tc.init, nil)
		if err != nil {
			t.Fatalf("Match case %d unexpected err: %v", i, err)
		}
		var got string
		if !ok {
			got = "NONE"
		} else {
			got = encodeCaps(caps)
		}
		want := gotLua[fmt.Sprintf("M%d", i)]
		if got != want {
			t.Errorf("Match[%d] (%q, %q, %d): got %q, lua55 %q", i, tc.s, tc.pat, tc.init, got, want)
		}
	}

	for i, tc := range gmatchCases {
		it := GMatchWithCancel(tc.s, tc.pat, tc.init, nil)
		var items []string
		for {
			caps, ok, err := it.Next()
			if err != nil {
				t.Fatalf("GMatch case %d unexpected err: %v", i, err)
			}
			if !ok {
				break
			}
			items = append(items, encodeCaps(caps))
		}
		got := strings.Join(items, ";")
		want := gotLua[fmt.Sprintf("G%d", i)]
		if got != want {
			t.Errorf("GMatch[%d] (%q, %q, %d): got %q, lua55 %q", i, tc.s, tc.pat, tc.init, got, want)
		}
	}

	for i, tc := range gsubCases {
		r, n, err := testGSubString(tc.s, tc.pat, tc.repl, tc.maxRepl)
		if err != nil {
			t.Fatalf("GSubString case %d unexpected err: %v", i, err)
		}
		got := fmt.Sprintf("%d|%s", n, hex.EncodeToString([]byte(r)))
		want := gotLua[fmt.Sprintf("S%d", i)]
		if got != want {
			t.Errorf("GSubString[%d] (pat=%q, repl=%q): mismatch\n  got:   %s\n  lua55: %s", i, tc.pat, tc.repl, got, want)
		}
	}
}

// =============================================================================
// 2. Binary Pack Primitive Tests (pack.go)
// =============================================================================

func TestPackPrimitives(t *testing.T) {
	wantSizes := map[string]int64{
		"b": 1, "B": 1, "h": 2, "H": 2, "i": 4, "I": 4,
		"l": 8, "L": 8, "j": 8, "J": 8, "T": 8,
		"f": 4, "d": 8, "n": 8, "x": 1, "c0": 0, "c7": 7,
		"!xXi16": 8, "!8 xXi8": 8, "!8 xXi2": 2, "!2 xXi2": 2, "!2 xXi8": 2, "!16 xXi16": 16,
		" b b Xd b Xb x": 4,
		"<! c3":          3,
		"B\x00B":         1, // NUL-terminated format
	}
	for f, want := range wantSizes {
		got, err := PackSizeWithCancel(f, nil)
		if err != nil || got != want {
			t.Errorf("PackSizeWithCancel(%q) = (%d, %v), want %d", f, got, err, want)
		}
	}

	maxSize := int64(math.MaxInt64)
	if gotSz, err := PackSizeWithCancel(fmt.Sprintf("c%d", maxSize-9), nil); err != nil || gotSz != maxSize-9 {
		t.Fatalf("PackSizeWithCancel(c(max-9)) = (%d, %v)", gotSz, err)
	}
	if _, err := PackSizeWithCancel(fmt.Sprintf("c%dc10", maxSize-9), nil); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected 'too large', got %v", err)
	}
	if _, err := PackSizeWithCancel("c1"+strings.Repeat("0", 40), nil); err == nil || !strings.Contains(err.Error(), "invalid format") {
		t.Fatalf("expected 'invalid format', got %v", err)
	}
	for _, f := range []string{"s", "z", "s4"} {
		if _, err := PackSizeWithCancel(f, nil); err == nil || !strings.Contains(err.Error(), "variable-length format") {
			t.Errorf("PackSizeWithCancel(%q) expected variable-length error, got %v", f, err)
		}
	}

	// Sign extension & arbitrary integer sizes 1..16 (LE & BE) via EncodePackInt / DecodePackInt
	for sz := 1; sz <= 16; sz++ {
		var buf [PackMaxIntSize]byte
		EncodePackInt(buf[:sz], ^uint64(0), true, sz, true)
		if string(buf[:sz]) != strings.Repeat("\xff", sz) {
			t.Fatalf("EncodePackInt(i%d, -1, LE) = %x", sz, buf[:sz])
		}
		if v, err := DecodePackInt(string(buf[:sz]), true, sz, true); err != nil || v != -1 {
			t.Fatalf("DecodePackInt(i%d, 0xff..., LE) = (%d, %v)", sz, v, err)
		}

		EncodePackInt(buf[:sz], 0xAA, true, sz, false)
		wantLE := "\xaa" + strings.Repeat("\x00", sz-1)
		if string(buf[:sz]) != wantLE {
			t.Fatalf("EncodePackInt(I%d, 0xAA, LE) = %x", sz, buf[:sz])
		}
		if v, err := DecodePackInt(wantLE, true, sz, false); err != nil || v != 0xAA {
			t.Fatalf("DecodePackInt(I%d, LE) = (%d, %v)", sz, v, err)
		}

		EncodePackInt(buf[:sz], 0xAA, false, sz, false)
		wantBE := strings.Repeat("\x00", sz-1) + "\xaa"
		if string(buf[:sz]) != wantBE {
			t.Fatalf("EncodePackInt(I%d, 0xAA, BE) = %x", sz, buf[:sz])
		}
		if v, err := DecodePackInt(wantBE, false, sz, false); err != nil || v != 0xAA {
			t.Fatalf("DecodePackInt(I%d, BE) = (%d, %v)", sz, v, err)
		}
	}

	if _, err := DecodePackInt(strings.Repeat("\xff", 8)+"\x01", true, 9, true); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Fatalf("expected 9-byte signed overflow, got %v", err)
	}
	if _, err := DecodePackInt(strings.Repeat("\x00", 8)+"\x01", true, 9, false); err == nil || !strings.Contains(err.Error(), "does not fit") {
		t.Fatalf("expected 9-byte unsigned overflow, got %v", err)
	}
}

// =============================================================================
// 3. UTF-8 Library Tests (utf8.go) — including Lua 5.5.1 two-return Offset
// =============================================================================

func TestUTF8OfficialAndDifferential(t *testing.T) {
	encodeCPs := func(cps []int64) string {
		var buf []byte
		for _, cp := range cps {
			buf = AppendUTF8Esc(buf, uint32(cp))
		}
		return string(buf)
	}
	if s := encodeCPs([]int64{0x4000000, 0x7FFFFFFF}); s != "\xfc\x84\x80\x80\x80\x80\xfd\xbf\xbf\xbf\xbf\xbf" {
		t.Fatalf("AppendUTF8Esc extended UTF-8 = %x", s)
	}

	// Verify CharPattern matches every single character of strict and extended strings
	samples := []struct {
		s   string
		cps []int64
		lax bool
	}{
		{"", []int64{}, false},
		{"hello World", []int64{'h', 'e', 'l', 'l', 'o', ' ', 'W', 'o', 'r', 'l', 'd'}, false},
		{"汉字/漢字", []int64{27721, 23383, 47, 28450, 23383}, false},
		{"日本語a-4\x00éó", []int64{26085, 26412, 35486, 97, 45, 52, 0, 233, 243}, false},
		{"𣲷𠜎𠱓𡁻𠵼ab𠺢", []int64{0x23CB7, 0x2070E, 0x20C53, 0x2107B, 0x20D7C, 0x61, 0x62, 0x20EA2}, false},
		{"\x00\x7f\xc2\x80\xdf\xbf\xe0\xa0\x80\xef\xbf\xbf\xf0\x90\x80\x80\xf4\x8f\xbf\xbf", []int64{0, 0x7F, 0x80, 0x7FF, 0x800, 0xFFFF, 0x10000, 0x10FFFF}, false},
		{"\xf0\x90\x80\x80\xf7\xbf\xbf\xbf\xf8\x88\x80\x80\x80\xfb\xbf\xbf\xbf\xbf\xfc\x84\x80\x80\x80\x80\xfd\xbf\xbf\xbf\xbf\xbf", []int64{0x10000, 0x1FFFFF, 0x200000, 0x3FFFFFF, 0x4000000, 0x7FFFFFFF}, true},
	}

	for _, tc := range samples {
		if encoded := encodeCPs(tc.cps); encoded != tc.s {
			t.Fatalf("AppendUTF8Esc(%v) = %x, want %x", tc.cps, encoded, tc.s)
		}

		cnt, errPos, err := LenWithCancel(tc.s, 1, -1, tc.lax, nil)
		if err != nil || errPos != 0 || cnt != int64(len(tc.cps)) {
			t.Fatalf("LenWithCancel(%x) = (%d, %d, %v), want %d", tc.s, cnt, errPos, err, len(tc.cps))
		}

		var gotCPs []int64
		if err := CodepointEach(tc.s, 1, -1, tc.lax, func(cp int64) error {
			gotCPs = append(gotCPs, cp)
			return nil
		}); err != nil || len(gotCPs) != len(tc.cps) {
			t.Fatalf("CodepointEach(%x) = (%v, %v), want %v", tc.s, gotCPs, err, tc.cps)
		}
		for i := range tc.cps {
			if gotCPs[i] != tc.cps[i] {
				t.Fatalf("CodepointEach[%d] = %d, want %d", i, gotCPs[i], tc.cps[i])
			}
		}

		if len(tc.s) > 0 && IsUTF8Cont(tc.s[0]) {
			t.Fatalf("sample %x unexpectedly starts with continuation byte", tc.s)
		}
		var pos int64
		idx := 0
		for {
			np, cp, ok, err := NextWithCancel(tc.s, pos, tc.lax, nil)
			if err != nil {
				t.Fatalf("NextWithCancel(%x, %d) err: %v", tc.s, pos, err)
			}
			if !ok {
				break
			}
			offStart, _, offOk, offErr := OffsetWithCancel(tc.s, int64(idx+1), 1, nil)
			if offErr != nil || !offOk || offStart != np || cp != tc.cps[idx] {
				t.Fatalf("NextWithCancel mismatch at %d: np=%d cp=%d offStart=%d", idx, np, cp, offStart)
			}
			pos = np
			idx++
		}
		if idx != len(tc.cps) {
			t.Fatalf("NextWithCancel yielded %d items, want %d", idx, len(tc.cps))
		}

		it := GMatchWithCancel(tc.s, CharPattern, 1, nil)
		idx = 0
		for {
			caps, ok, err := it.Next()
			if err != nil {
				t.Fatalf("GMatch(CharPattern) err: %v", err)
			}
			if !ok {
				break
			}
			wantChar := encodeCPs([]int64{tc.cps[idx]})
			if caps[0].Str != wantChar {
				t.Fatalf("GMatch(CharPattern)[%d] = %x, want %x", idx, caps[0].Str, wantChar)
			}
			idx++
		}
		if idx != len(tc.cps) {
			t.Fatalf("GMatch(CharPattern) count = %d, want %d", idx, len(tc.cps))
		}

		expected := int64(1)
		for i := int64(1); i <= cnt+1; i++ {
			p, e, ok, err := OffsetWithCancel(tc.s, i, 1, nil)
			if err != nil || !ok || p != expected {
				t.Fatalf("OffsetWithCancel(%x, %d, 1) = (%d,%d,%v,%v), want p=%d", tc.s, i, p, e, ok, err, expected)
			}
			if i <= cnt {
				for j := p; j <= e; j++ {
					o1, o2, ok0, err0 := OffsetWithCancel(tc.s, 0, j, nil)
					if err0 != nil || !ok0 || o1 != p || o2 != e {
						t.Fatalf("OffsetWithCancel(%x, 0, %d) = (%d,%d,%v,%v), want (%d,%d)", tc.s, j, o1, o2, ok0, err0, p, e)
					}
				}
			}
			expected = e + 1
		}
		if expected-1 != int64(len(tc.s)+1) {
			t.Fatalf("final expected-1 = %d, want %d", expected-1, len(tc.s)+1)
		}
	}

	// Differential test against lua55_o2 for utf8.offset (2 returns!), utf8.len, utf8.codepoint, utf8.codes
	type offsetCase struct {
		s      string
		n, i   int64
		hasArg bool
	}
	offsetCases := []offsetCase{
		{"", 0, 1, true},
		{"", 1, 1, true},
		{"", -1, 1, true},
		{"", 2, 1, true},
		{"alo", 5, 1, true},
		{"alo", -4, 4, true},
		{"abc", 0, 4, true},
		{"abc", 1, 4, true},
		{"abc", 2, 4, true},
		{"abc", -1, 4, true},
		{"abc", -3, 4, true},
		{"abc", -4, 4, true},
		{"汉字/漢字", 1, 1, true},
		{"汉字/漢字", 2, 1, true},
		{"汉字/漢字", 3, 1, true},
		{"汉字/漢字", 5, 1, true},
		{"汉字/漢字", 6, 1, true},
		{"汉字/漢字", 7, 1, true},
		{"汉字/漢字", 0, 1, true},
		{"汉字/漢字", 0, 2, true},
		{"汉字/漢字", 0, 3, true},
		{"汉字/漢字", 0, 5, true},
		{"汉字/漢字", -1, 14, true},
		{"汉字/漢字", -2, -1, true},
		{"\xe0", 1, 1, true},
		{"\xe0\x9e", -1, 3, true},
		{"a\x80", 0, 2, true},
		{"\xe0\x80", 0, 2, true},
		{"\x80", 0, 1, true},
		{"\x80\x80", 0, 2, true},
		{"\x80", 1, 1, true},
		{"\x9c", -1, 2, true},
		{"𦧺", 1, 2, true},
		{"abc", 1, 5, true},
		{"abc", 1, -4, true},
		{"", 1, 2, true},
		{"", 1, -1, true},
	}

	type lenCase struct {
		s    string
		i, j int64
		lax  bool
	}
	lenCases := []lenCase{
		{"", 1, -1, false},
		{"abc", 4, 3, false},
		{"abc", 4, 4, false},
		{"abc", 0, 2, false},
		{"abc\xe3def", 1, -1, false},
		{"\xf4\x9f\xbf", 1, -1, false},
		{"\xf4\x9f\xbf\xbf", 1, -1, false},
		{"\xf4\x9f\xbf\xbf", 1, -1, true},
		{"汉字\x80", 1, -1, false},
		{"\x80hello", 1, -1, false},
		{"hel\x80lo", 1, -1, false},
		{"\xc0\x80", 1, -1, false},
		{"\xc1\xbf", 1, -1, false},
		{"\xe0\x9f\xbf", 1, -1, false},
		{"\xf0\x8f\xbf\xbf", 1, -1, false},
		{"\xed\xa0\x80", 1, -1, false}, // U+D800 surrogate
		{"\xed\xa0\x80", 1, -1, true},
		{"\xff\x8f\x8f\x8f\x8f\x8f\x8f\x8f", 1, -1, true},
	}

	var script strings.Builder
	for i, tc := range offsetCases {
		fmt.Fprintf(&script, "do local ok,a,b=pcall(utf8.offset,%s,%d,%d); if not ok then print('O%d=ERR') elseif a==nil then print('O%d=NIL') else print('O%d='..a..':'..b) end end\n",
			luaQuote(tc.s), tc.n, tc.i, i, i, i)
	}
	for i, tc := range lenCases {
		fmt.Fprintf(&script, "do local ok,a,b=pcall(utf8.len,%s,%d,%d,%v); if not ok then print('L%d=ERR') elseif a==nil then print('L%d=FAIL:'..b) else print('L%d=OK:'..a) end end\n",
			luaQuote(tc.s), tc.i, tc.j, tc.lax, i, i, i)
	}

	out := runLua55(t, script.String())
	luaMap := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			luaMap[k] = v
		}
	}

	for i, tc := range offsetCases {
		st, en, ok, err := OffsetWithCancel(tc.s, tc.n, tc.i, nil)
		var got string
		if err != nil {
			got = "ERR"
		} else if !ok {
			got = "NIL"
		} else {
			got = fmt.Sprintf("%d:%d", st, en)
		}
		want := luaMap[fmt.Sprintf("O%d", i)]
		if got != want {
			t.Errorf("OffsetWithCancel[%d] (%x, n=%d, i=%d): got %q (err=%v), lua55 %q", i, tc.s, tc.n, tc.i, got, err, want)
		}
	}

	for i, tc := range lenCases {
		cnt, errPos, err := LenWithCancel(tc.s, tc.i, tc.j, tc.lax, nil)
		var got string
		if err != nil {
			got = "ERR"
		} else if errPos > 0 {
			got = fmt.Sprintf("FAIL:%d", errPos)
		} else {
			got = fmt.Sprintf("OK:%d", cnt)
		}
		want := luaMap[fmt.Sprintf("L%d", i)]
		if got != want {
			t.Errorf("LenWithCancel[%d] (%x, %d, %d, lax=%v): got %q (err=%v), lua55 %q", i, tc.s, tc.i, tc.j, tc.lax, got, err, want)
		}
	}

	// NextWithCancel & CodepointEach edge cases (utf8.lua lines 125-145)
	if !IsUTF8Cont(0x80) {
		t.Fatalf("IsUTF8Cont(0x80) expected true")
	}
	if _, _, _, err := NextWithCancel("a\x80", 0, false, nil); err == nil || !strings.Contains(err.Error(), "invalid UTF-8 code") {
		t.Fatalf("NextWithCancel('a\\x80', 0) expected invalid UTF-8 error, got %v", err)
	}
	for _, badPos := range []int64{2, -1, math.MinInt64} {
		_, _, ok, err := NextWithCancel("", badPos, false, nil)
		if err != nil || ok {
			t.Fatalf("NextWithCancel('', %d) = (%v, %v), want (false, nil)", badPos, ok, err)
		}
	}
	if err := CodepointEach("abc", 3, 2, false, func(int64) error { t.Fatal("unexpected emit"); return nil }); err != nil {
		t.Fatalf("CodepointEach empty interval err: %v", err)
	}
	if err := CodepointEach("abc", -4, 1, false, func(int64) error { return nil }); err == nil || !strings.Contains(err.Error(), "out of bounds") {
		t.Fatalf("CodepointEach low bound: got %v", err)
	}
	if err := CodepointEach("abc", 1, 4, false, func(int64) error { return nil }); err == nil || !strings.Contains(err.Error(), "out of bounds") {
		t.Fatalf("CodepointEach high bound: got %v", err)
	}
	if err := CodepointEach("\x80", 1, 1, false, func(int64) error { return nil }); err == nil || !strings.Contains(err.Error(), "invalid UTF-8 code") {
		t.Fatalf("CodepointEach invalid utf8: got %v", err)
	}
}

// =============================================================================
// 4. Number Parsing & FormatFloat Tests (numstr.go)
// =============================================================================

func TestNumStrDifferential(t *testing.T) {
	numInputs := []string{
		"0", "-0", "+0", "42", " -2 ", "\t\n\v\f\r 123 \r\n\t",
		"9223372036854775807", "-9223372036854775808",
		"9223372036854775808", "-9223372036854775809",
		"1" + strings.Repeat("0", 30), "-1" + strings.Repeat("0", 30),
		"0x0", "-0x0", "+0x2", " -0xaA ", "0xffffffffffffffff", "-0xffffffffffffffff",
		"0x1" + strings.Repeat("0", 30), "-0x8000000000000000", "0x8000000000000000",
		"0.0", "-0.0", "+0.01", "+.01", ".01", "-1.", "+1.", "0e12", ".2e2", "2.E-1",
		"-1.2e2", "+1.23E18", "1e10000", "-1e10000", "1e-10000", "-1e-10000",
		"0x1.fp-3", "  0x2.5  ", "  -0x2.5  ", "  +0x0.51p+8  ", "0x.FfffFFFF",
		"0xA.a", "0xa.aP4", "0x4P-2", "0x1.", "+0x.1", "0Xabcdef.0", "0x.ABCDEFp+24",
		"0x0p12", "-0x0p12", "0x.0p-3", "0x1p10000", "-0x1p10000", "0x1p-10000", "-0x1p-10000",
		"0x1p999999999999999", "0x1p-999999999999999", "0x0p999999999999999",
		"0x1p-1022", "0x1p-1023", "0x1p-1074", "0x1p-1075", "0x1.0000000000001p-1075",
		"0x1.fffffffffffffp+1023", "0x1.fffffffffffff8p+1023",
		"0x1.00000000000008p0", "0x1.00000000000018p0", "0x1.00000000000008000001p0",
		// Very long hex floats (math.lua lines 442-454)
		"0x" + strings.Repeat("f", 13) + ".0",
		"0x" + strings.Repeat("f", 150) + ".0",
		"0x" + strings.Repeat("f", 300) + ".0",
		"0x3." + strings.Repeat("0", 1000),
		"0x" + strings.Repeat("0", 1000) + "a",
		"0x0." + strings.Repeat("0", 13) + "1",
		"0x0." + strings.Repeat("0", 150) + "1",
		"0x0." + strings.Repeat("0", 300) + "1",
		"0xe03" + strings.Repeat("0", 1000) + "p-4000",
		"0x." + strings.Repeat("0", 1000) + "74p4004",
		// Invalid inputs (must ALL fail!)
		"", "  ", "-", "+", ".", "+ 0.01", "+.e1", "1e", "1.0e+", "1_000", "0x1_0", "0x1_0p0",
		"inf", "+inf", "-inf", "INF", "infinity", "Infinity", "nan", "NaN", "-nan", "+nan",
		"0x", " -0x ", "x", "x3", "0x3.3.3", "00x2", "0x 2", "0 x2", "23x", "- 0xaa",
		"-0xaaP ", "0x0.51p", "0x5p+-2", "0x.p1", "1  a", "1\x00", "1 \x00", "1\x00 ",
		"e1", "e  1", " 3.4.5 ",
	}

	var script strings.Builder
	script.WriteString(`
local function encnum(v)
  if v == nil then return "NIL" end
  if math.type(v) == "integer" then return "I:" .. tostring(v) end
  local b = string.pack("<d", v)
  return "F:" .. (b:gsub(".", function(c) return string.format("%02x", c:byte()) end))
end
`)
	for i, s := range numInputs {
		fmt.Fprintf(&script, "print('N%d='..encnum(tonumber(%s)))\n", i, luaQuote(s))
	}

	// FormatFloat differential cases
	floatCases := []struct {
		v   float64
		lua string
	}{
		{0.0, "0.0"},
		{math.Copysign(0, -1), "-0.0"},
		{1.0, "1.0"},
		{-1.0, "-1.0"},
		{1.1, "1.1"},
		{0.1, "0.1"},
		{0.3, "0.3"},
		{1.0 / 3.0, "1/3"},
		{math.Pi, "math.pi"},
		{1203.125, "1203.125"},
		{-1203.0, "-1203.0"},
		{1e13, "1e13"},
		{1e14, "1e14"},
		{1e15, "1e15"},
		{1e-4, "1e-4"},
		{1e-5, "1e-5"},
		{math.MaxFloat64, "1.7976931348623157e308"},
		{2.2250738585072014e-308, "2.2250738585072014e-308"},
		{math.SmallestNonzeroFloat64, "5e-324"},
		{math.Inf(1), "1/0"},
		{math.Inf(-1), "-1/0"},
		{math.NaN(), "0/0"},
	}
	for i, fc := range floatCases {
		fmt.Fprintf(&script, "print('T%d='..tostring(%s))\n", i, fc.lua)
	}

	// StrToIntBase differential cases (math.lua lines 421-438, 467-474)
	baseCases := []struct {
		s    string
		base int
	}{
		{"  001010  ", 2},
		{"  -1010  ", 2},
		{"10", 36},
		{"  -10  ", 36},
		{"  +1Z  ", 36},
		{"  -1z  ", 36},
		{"-fFfa", 16},
		{"ffffFFFF", 16},
		{"-0ffffffFFFF", 16},
		{"\t10000000000\t", 10},
		{"fFfa", 15},
		{"099", 8},
		{"1\x00", 2},
		{"", 8},
		{"  ", 9},
		{"0xf", 10},
		{"1  a", 2},
	}
	for i, bc := range baseCases {
		fmt.Fprintf(&script, "print('B%d='..encnum(tonumber(%s,%d)))\n", i, luaQuote(bc.s), bc.base)
	}

	out := runLua55(t, script.String())
	luaMap := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			luaMap[k] = v
		}
	}

	for i, s := range numInputs {
		iv, fv, isInt, ok := StrToNum(s)
		var got string
		if !ok {
			got = "NIL"
		} else if isInt {
			got = fmt.Sprintf("I:%d", iv)
		} else {
			var b [8]byte
			binary.LittleEndian.PutUint64(b[:], math.Float64bits(fv))
			got = "F:" + hex.EncodeToString(b[:])
		}
		want := luaMap[fmt.Sprintf("N%d", i)]
		if got != want {
			t.Errorf("StrToNum[%d] (%q): got %s, lua55 %s", i, s, got, want)
		}
	}

	for i, fc := range floatCases {
		got := FormatFloat(fc.v)
		want := luaMap[fmt.Sprintf("T%d", i)]
		if normalizeNaNOutput(got) != normalizeNaNOutput(want) {
			t.Errorf("FormatFloat[%d] (%v): got %q, lua55 %q", i, fc.v, got, want)
		}
	}

	for i, bc := range baseCases {
		iv, ok, err := StrToIntBaseWithCancel(bc.s, bc.base, nil)
		if err != nil {
			t.Fatalf("StrToIntBaseWithCancel[%d] unexpected err: %v", i, err)
		}
		got := "NIL"
		if ok {
			got = fmt.Sprintf("I:%d", iv)
		}
		want := luaMap[fmt.Sprintf("B%d", i)]
		if got != want {
			t.Errorf("StrToIntBaseWithCancel[%d] (%q, %d): got %s, lua55 %s", i, bc.s, bc.base, got, want)
		}
	}
	if _, ok, _ := StrToIntBaseWithCancel("10", 1, nil); ok {
		t.Fatalf("StrToIntBaseWithCancel invalid base 1 should fail")
	}
	if _, ok, _ := StrToIntBaseWithCancel("10", 37, nil); ok {
		t.Fatalf("StrToIntBaseWithCancel invalid base 37 should fail")
	}
}

func normalizeNaNOutput(s string) string {
	// x86_64 glibc formats negative-signbit quiet NaN (0.0/0.0) as "-nan"/"-NAN",
	// whereas arm64/macOS emits "nan"/"NAN". Preserve field width when normalizing.
	s = strings.ReplaceAll(s, " -NAN", "  NAN")
	s = strings.ReplaceAll(s, " -nan", "  nan")
	s = strings.ReplaceAll(s, "-NAN", "NAN")
	s = strings.ReplaceAll(s, "-nan", "nan")
	return s
}

// =============================================================================
// 5. Format Primitives & Cooperative Cancellation Tests
// =============================================================================

func TestFormatPrimitives(t *testing.T) {
	// Exact ISO C99 round-to-nearest-even for FormatHexFloat
	for _, tc := range []struct {
		spec string
		val  float64
		want string
	}{
		{"%.0a", 1.5, "0x2p+0"},
		{"%.0a", 1.4999999, "0x1p+0"},
		{"%.0a", 1.5000001, "0x2p+0"},
		{"%.1a", 0x1.ffp0, "0x2.0p+0"},
		{"%.0a", 0x1.ffp0, "0x2p+0"},
		{"%.1a", 0x1.08p0, "0x1.0p+0"},
		{"%.1a", 0x1.18p0, "0x1.2p+0"},
		{"%.1a", 0x1.080001p0, "0x1.1p+0"},
	} {
		pf, err := CheckAndParseFormat(tc.spec, FmtFlagsF, true)
		if err != nil {
			t.Fatalf("CheckAndParseFormat(%q) err: %v", tc.spec, err)
		}
		var sb strings.Builder
		FormatHexFloat(&sb, pf, tc.val)
		if sb.String() != tc.want {
			t.Errorf("FormatHexFloat(%q, %x) = %q, want %q", tc.spec, tc.val, sb.String(), tc.want)
		}
	}

	// NaN sign/space/width formatting
	nan := math.NaN()
	for _, tc := range []struct {
		spec string
		hex  bool
		want string
	}{
		{"%+f", false, "+nan"},
		{"% f", false, " nan"},
		{"%+a", true, "+nan"},
		{"% G", false, " NAN"},
		{"%+10f", false, "      +nan"},
		{"% 10A", true, "       NAN"},
	} {
		pf, err := CheckAndParseFormat(tc.spec, FmtFlagsF, true)
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		if tc.hex {
			FormatHexFloat(&sb, pf, nan)
		} else {
			FormatDecFloat(&sb, pf, nan)
		}
		if sb.String() != tc.want {
			t.Errorf("NaN %q = %q, want %q", tc.spec, sb.String(), tc.want)
		}
	}

	// FormatInteger + WriteQuotedString + HasZeroByteChunked + ScanFormatSpec
	pfHex, err := CheckAndParseFormat("%#08x", FmtFlagsX, true)
	if err != nil {
		t.Fatal(err)
	}
	var sb strings.Builder
	FormatInteger(&sb, pfHex, 42)
	if sb.String() != "0x00002a" {
		t.Fatalf("FormatInteger(%%#08x, 42) = %q", sb.String())
	}

	sb.Reset()
	if err := WriteQuotedString(&sb, "a\x001\n\"\\", nil); err != nil || sb.String() != "\"a\\0001\\\n\\\"\\\\\"" {
		t.Fatalf("WriteQuotedString = (%q, %v)", sb.String(), err)
	}
	if has, err := HasZeroByteChunked("abc\x00def", nil); err != nil || !has {
		t.Fatalf("HasZeroByteChunked = (%v, %v)", has, err)
	}
	if _, _, err := ScanFormatSpec("%"+strings.Repeat("0", 600)+"d", 1); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("ScanFormatSpec overflow expected error, got %v", err)
	}
}

func TestMatchWithCancelAndErrorPropagation(t *testing.T) {
	sentinel := fmt.Errorf("boom")
	if _, _, err := testGSub("abc", ".", func([]CaptureVal) (string, bool, error) { return "", false, sentinel }, -1); err != sentinel {
		t.Fatalf("GSubTo err propagation = %v", err)
	}
	if _, _, err := testGSubTable("abc", ".", func(CaptureVal) (string, bool, error) { return "", false, sentinel }, -1); err != sentinel {
		t.Fatalf("GSubTableTo err propagation = %v", err)
	}
	if _, ok, err := MatchWithCancel("abc", "a", 10, nil); err != nil || ok {
		t.Fatalf("MatchWithCancel init>len = (%v, %v)", ok, err)
	}

	cancelErr := fmt.Errorf("cancelled")
	polls := 0
	check := func() error {
		polls++
		if polls >= 2 {
			return cancelErr
		}
		return nil
	}
	_, _, err := MatchWithCancel(strings.Repeat("a", 10000), "^["+strings.Repeat("b", 10000)+"a]*$", 1, check)
	if err != cancelErr {
		t.Fatalf("expected cancelErr from expensive bracket loop, got %v (polls=%d)", err, polls)
	}
	polls = 0
	_, _, err = MatchWithCancel("("+strings.Repeat("x", 10000)+")", "^%b()$", 1, check)
	if err != cancelErr {
		t.Fatalf("expected cancelErr from expensive balance loop, got %v (polls=%d)", err, polls)
	}
}
