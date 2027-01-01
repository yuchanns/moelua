//go:build (arm64 || amd64) && !purego && !moeluafloatnil && !moeluafaithful && !moeluaregcheck

package vm

import (
	"bytes"
	"fmt"
	"unsafe"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/bytecode"
)

type asmLayoutEntry struct {
	name  string
	value int64
	expr  string
	hex   bool
}

type asmLayoutGroup struct {
	comment string
	entries []asmLayoutEntry
}

// asmLayoutSpec is the single source of truth for internal/vm/asm_offsets.h and
// internal/vm/asm_layout_assert_gen.go. Any struct layout, tag, or arena encoding change
// updates both files mechanically via `go generate ./internal/vm/...`.
func asmLayoutSpec() []asmLayoutGroup {
	return []asmLayoutGroup{
		{
			comment: fmt.Sprintf("asmExecCtx offsets (sizeof == %d)", unsafe.Sizeof(asmExecCtx{})),
			entries: []asmLayoutEntry{
				{"CTX_SIZE", int64(unsafe.Sizeof(asmExecCtx{})), "unsafe.Sizeof(asmExecCtx{})", false},
				{"CTX_REGS", int64(unsafe.Offsetof(asmExecCtx{}.regs)), "unsafe.Offsetof(asmExecCtx{}.regs)", false},
				{"CTX_INSNS", int64(unsafe.Offsetof(asmExecCtx{}.insns)), "unsafe.Offsetof(asmExecCtx{}.insns)", false},
				{"CTX_CONSTS", int64(unsafe.Offsetof(asmExecCtx{}.consts)), "unsafe.Offsetof(asmExecCtx{}.consts)", false},
				{"CTX_PAGEPTRS", int64(unsafe.Offsetof(asmExecCtx{}.pagePtrs)), "unsafe.Offsetof(asmExecCtx{}.pagePtrs)", false},
				{"CTX_LARGESPANS", int64(unsafe.Offsetof(asmExecCtx{}.largeSpans)), "unsafe.Offsetof(asmExecCtx{}.largeSpans)", false},
				{"CTX_STACK", int64(unsafe.Offsetof(asmExecCtx{}.stack)), "unsafe.Offsetof(asmExecCtx{}.stack)", false},
				{"CTX_FRAMES", int64(unsafe.Offsetof(asmExecCtx{}.frames)), "unsafe.Offsetof(asmExecCtx{}.frames)", false},
				{"CTX_PROTOS", int64(unsafe.Offsetof(asmExecCtx{}.protos)), "unsafe.Offsetof(asmExecCtx{}.protos)", false},
				{"CTX_IC", int64(unsafe.Offsetof(asmExecCtx{}.ic)), "unsafe.Offsetof(asmExecCtx{}.ic)", false},
				{"CTX_ICSLOTS", int64(unsafe.Offsetof(asmExecCtx{}.icSlots)), "unsafe.Offsetof(asmExecCtx{}.icSlots)", false},
				{"CTX_CLUPVALS", int64(unsafe.Offsetof(asmExecCtx{}.clUpvals)), "unsafe.Offsetof(asmExecCtx{}.clUpvals)", false},
				{"CTX_CURBP", int64(unsafe.Offsetof(asmExecCtx{}.curBP)), "unsafe.Offsetof(asmExecCtx{}.curBP)", false},
				{"CTX_TH", int64(unsafe.Offsetof(asmExecCtx{}.th)), "unsafe.Offsetof(asmExecCtx{}.th)", false},
				{"CTX_PROTOEPOCH", int64(unsafe.Offsetof(asmExecCtx{}.protoEpoch)), "unsafe.Offsetof(asmExecCtx{}.protoEpoch)", false},
				{"CTX_PC", int64(unsafe.Offsetof(asmExecCtx{}.pc)), "unsafe.Offsetof(asmExecCtx{}.pc)", false},
				{"CTX_POLL", int64(unsafe.Offsetof(asmExecCtx{}.poll)), "unsafe.Offsetof(asmExecCtx{}.poll)", false},
				{"CTX_CI", int64(unsafe.Offsetof(asmExecCtx{}.ci)), "unsafe.Offsetof(asmExecCtx{}.ci)", false},
				{"CTX_BASE", int64(unsafe.Offsetof(asmExecCtx{}.base)), "unsafe.Offsetof(asmExecCtx{}.base)", false},
				{"CTX_ENTRYDEPTH", int64(unsafe.Offsetof(asmExecCtx{}.entryDepth)), "unsafe.Offsetof(asmExecCtx{}.entryDepth)", false},
				{"CTX_THSELF", int64(unsafe.Offsetof(asmExecCtx{}.thSelf)), "unsafe.Offsetof(asmExecCtx{}.thSelf)", false},
				{"CTX_SQRTIDX", int64(unsafe.Offsetof(asmExecCtx{}.sqrtIdx)), "unsafe.Offsetof(asmExecCtx{}.sqrtIdx)", false},
				{"CTX_ABSIDX", int64(unsafe.Offsetof(asmExecCtx{}.absIdx)), "unsafe.Offsetof(asmExecCtx{}.absIdx)", false},
			},
		},
		{
			comment: "Assembly return exit codes",
			entries: []asmLayoutEntry{
				{"ASM_EXIT_DONE", int64(asmExitDone), "asmExitDone", false},
				{"ASM_EXIT_POLL", int64(asmExitPoll), "asmExitPoll", false},
				{"ASM_EXIT_RELOAD", int64(asmExitReload), "asmExitReload", false},
				{"ASM_EXIT_COLD", int64(asmExitCold), "asmExitCold", false},
			},
		},
		{
			comment: fmt.Sprintf("Value layout (sizeof == %d, !moeluafloatnil polarity)", unsafe.Sizeof(Value{})),
			entries: []asmLayoutEntry{
				{"VAL_SIZE", int64(unsafe.Sizeof(Value{})), "unsafe.Sizeof(Value{})", false},
				{"VAL_BITS", int64(unsafe.Offsetof(Value{}.bits)), "unsafe.Offsetof(Value{}.bits)", false},
				{"VAL_TAG", int64(unsafe.Offsetof(Value{}.tag)), "unsafe.Offsetof(Value{}.tag)", false},
			},
		},
		{
			comment: "Value tags",
			entries: []asmLayoutEntry{
				{"TAG_INT", int64(tagInt), "tagInt", false},
				{"TAG_FLOAT", int64(tagFloat), "tagFloat", false},
				{"TAG_NIL", int64(tagNil), "tagNil", false},
				{"TAG_FALSE", int64(tagFalse), "tagFalse", false},
				{"TAG_TRUE", int64(tagTrue), "tagTrue", false},
				{"TAG_LIGHTUD", int64(tagLightUD), "tagLightUD", false},
				{"TAG_TOKENLUD", int64(tagTokenLightUD), "tagTokenLightUD", false},
				{"TAG_STATICNAT", int64(tagStaticNative), "tagStaticNative", false},
				{"TAG_FROZENSTR", int64(tagFrozenString), "tagFrozenString", false},
				{"TAG_STRING", int64(tagString), "tagString", false},
				{"TAG_CLOSURE", int64(tagClosure), "tagClosure", false},
				{"TAG_NATIVE", int64(tagNative), "tagNative", false},
				{"TAG_TABLE", int64(tagTable), "tagTable", false},
				{"TAG_USERDATA", int64(tagUserdata), "tagUserdata", false},
				{"TAG_THREAD", int64(tagThread), "tagThread", false},
				{"TAG_FIRST_GC", int64(tagFirstGC), "tagFirstGC", false},
				{"TAG_LAST_GC", int64(tagLastGC), "tagLastGC", false},
			},
		},
		{
			comment: "Arena ObjRef bit layout",
			entries: []asmLayoutEntry{
				{"ARENA_WORDBITS", int64(arena.WordBits), "arena.WordBits", false},
				{"ARENA_WORDMASK", int64(arena.WordMask), "arena.WordMask", true},
				{"ARENA_ALIGNSHIFT", int64(arena.AlignShift), "arena.AlignShift", false},
				{"ARENA_LARGEBIT", int64(arena.LargeBit), "arena.LargeBit", false},
				{"MARK_BLACK_BIT", int64(arena.MarkBlackBit), "arena.MarkBlackBit", false},
			},
		},
		{
			comment: fmt.Sprintf("Table layout (sizeof == %d)", unsafe.Sizeof(Table{})),
			entries: []asmLayoutEntry{
				{"TBL_SIZE", int64(unsafe.Sizeof(Table{})), "unsafe.Sizeof(Table{})", false},
				{"TBL_MARK", int64(unsafe.Offsetof(Table{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Mark)), "unsafe.Offsetof(Table{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Mark)", false},
				{"TBL_FLAGS", int64(unsafe.Offsetof(Table{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Flags)), "unsafe.Offsetof(Table{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Flags)", false},
				{"TBL_SELF", int64(unsafe.Offsetof(Table{}.self)), "unsafe.Offsetof(Table{}.self)", false},
				{"TBL_SHAPEREF", int64(unsafe.Offsetof(Table{}.shapeRef)), "unsafe.Offsetof(Table{}.shapeRef)", false},
				{"TBL_METAREF", int64(unsafe.Offsetof(Table{}.metaRef)), "unsafe.Offsetof(Table{}.metaRef)", false},
				{"TBL_ARRREF", int64(unsafe.Offsetof(Table{}.arrRef)), "unsafe.Offsetof(Table{}.arrRef)", false},
				{"TBL_STORAGEREF", int64(unsafe.Offsetof(Table{}.storageRef)), "unsafe.Offsetof(Table{}.storageRef)", false},
				{"TBL_ARRLEN", int64(unsafe.Offsetof(Table{}.arrLen)), "unsafe.Offsetof(Table{}.arrLen)", false},
				{"TBL_ARRCAP", int64(unsafe.Offsetof(Table{}.arrCap)), "unsafe.Offsetof(Table{}.arrCap)", false},
				{"TBL_SLOTSLEN", int64(unsafe.Offsetof(Table{}.slotsLen)), "unsafe.Offsetof(Table{}.slotsLen)", false},
				{"TBL_SLOTSCAP", int64(unsafe.Offsetof(Table{}.slotsCap)), "unsafe.Offsetof(Table{}.slotsCap)", false},
				{"TBL_ARRKIND", int64(unsafe.Offsetof(Table{}.arrKind)), "unsafe.Offsetof(Table{}.arrKind)", false},
				{"TBL_TMFLAGS", int64(unsafe.Offsetof(Table{}.tmFlags)), "unsafe.Offsetof(Table{}.tmFlags)", false},
				{"TBL_INLINESLOTS", int64(unsafe.Offsetof(Table{}.inlineSlots)), "unsafe.Offsetof(Table{}.inlineSlots)", false},
				{"TBL_FLAG_HASH_BIT", int64(tblFlagHasHashBit), "tblFlagHasHashBit", false},
				{"TBL_FLAG_ISPROTO_BIT", int64(tblFlagIsProtoBit), "tblFlagIsProtoBit", false},
			},
		},
		{
			comment: "Table array kinds",
			entries: []asmLayoutEntry{
				{"ARR_EMPTY", int64(arrEmpty), "arrEmpty", false},
				{"ARR_INT", int64(arrInt), "arrInt", false},
				{"ARR_FLOAT", int64(arrFloat), "arrFloat", false},
				{"ARR_BOOL", int64(arrBool), "arrBool", false},
				{"ARR_GENERIC", int64(arrGeneric), "arrGeneric", false},
			},
		},
		{
			comment: fmt.Sprintf("Closure layout (sizeof == %d)", unsafe.Sizeof(Closure{})),
			entries: []asmLayoutEntry{
				{"CL_SIZE", int64(unsafe.Sizeof(Closure{})), "unsafe.Sizeof(Closure{})", false},
				{"CL_SELF", int64(unsafe.Offsetof(Closure{}.self)), "unsafe.Offsetof(Closure{}.self)", false},
				{"CL_PROTOREF", int64(unsafe.Offsetof(Closure{}.protoRef)), "unsafe.Offsetof(Closure{}.protoRef)", false},
				{"CL_UPVALSREF", int64(unsafe.Offsetof(Closure{}.upvalsRef)), "unsafe.Offsetof(Closure{}.upvalsRef)", false},
				{"CL_PROTOIDX", int64(unsafe.Offsetof(Closure{}.protoIdx)), "unsafe.Offsetof(Closure{}.protoIdx)", false},
				{"CL_NUPVALS", int64(unsafe.Offsetof(Closure{}.nUpvals)), "unsafe.Offsetof(Closure{}.nUpvals)", false},
			},
		},
		{
			comment: fmt.Sprintf("Upvalue layout (sizeof == %d)", unsafe.Sizeof(Upvalue{})),
			entries: []asmLayoutEntry{
				{"UV_SIZE", int64(unsafe.Sizeof(Upvalue{})), "unsafe.Sizeof(Upvalue{})", false},
				{"UV_MARK", int64(unsafe.Offsetof(Upvalue{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Mark)), "unsafe.Offsetof(Upvalue{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Mark)", false},
				{"UV_SELF", int64(unsafe.Offsetof(Upvalue{}.self)), "unsafe.Offsetof(Upvalue{}.self)", false},
				{"UV_OWNERREF", int64(unsafe.Offsetof(Upvalue{}.ownerRef)), "unsafe.Offsetof(Upvalue{}.ownerRef)", false},
				{"UV_CLOSED", int64(unsafe.Offsetof(Upvalue{}.closed)), "unsafe.Offsetof(Upvalue{}.closed)", false},
				{"UV_STACKIDX", int64(unsafe.Offsetof(Upvalue{}.stackIdx)), "unsafe.Offsetof(Upvalue{}.stackIdx)", false},
			},
		},
		{
			comment: fmt.Sprintf("ICEntry layout (sizeof == %d)", unsafe.Sizeof(ICEntry{})),
			entries: []asmLayoutEntry{
				{"IC_SIZE", int64(unsafe.Sizeof(ICEntry{})), "unsafe.Sizeof(ICEntry{})", false},
				{"IC_VAL", int64(unsafe.Offsetof(ICEntry{}.val)), "unsafe.Offsetof(ICEntry{}.val)", false},
				{"IC_EPOCH", int64(unsafe.Offsetof(ICEntry{}.epoch)), "unsafe.Offsetof(ICEntry{}.epoch)", false},
				{"IC_SHAPEREF", int64(unsafe.Offsetof(ICEntry{}.shapeRef)), "unsafe.Offsetof(ICEntry{}.shapeRef)", false},
				{"IC_TARGETSHAPE", int64(unsafe.Offsetof(ICEntry{}.targetShapeRef)), "unsafe.Offsetof(ICEntry{}.targetShapeRef)", false},
				{"IC_HOLDERREF", int64(unsafe.Offsetof(ICEntry{}.holderRef)), "unsafe.Offsetof(ICEntry{}.holderRef)", false},
				{"IC_POLYREF", int64(unsafe.Offsetof(ICEntry{}.polyRef)), "unsafe.Offsetof(ICEntry{}.polyRef)", false},
				{"IC_SLOT", int64(unsafe.Offsetof(ICEntry{}.slot)), "unsafe.Offsetof(ICEntry{}.slot)", false},
				{"IC_KIND", int64(unsafe.Offsetof(ICEntry{}.kind)), "unsafe.Offsetof(ICEntry{}.kind)", false},
				{"IC_NOMETA", int64(unsafe.Offsetof(ICEntry{}.noMeta)), "unsafe.Offsetof(ICEntry{}.noMeta)", false},
				{"IC_PROTOABSENT", int64(unsafe.Offsetof(ICEntry{}.protoAbsent)), "unsafe.Offsetof(ICEntry{}.protoAbsent)", false},
				{"IC_POLYCOUNT", int64(unsafe.Offsetof(ICEntry{}.polyCount)), "unsafe.Offsetof(ICEntry{}.polyCount)", false},
				{"IC_EMPTY", int64(icEmpty), "icEmpty", false},
				{"IC_OWNSLOT", int64(icOwnSlot), "icOwnSlot", false},
				{"IC_PROTOVAL", int64(icProtoVal), "icProtoVal", false},
				{"IC_ADDSLOT", int64(icAddSlot), "icAddSlot", false},
				{"IC_ENVSLOT", int64(icEnvSlot), "icEnvSlot", false},
			},
		},
		{
			comment: fmt.Sprintf("polyEntry layout (sizeof == %d)", unsafe.Sizeof(polyEntry{})),
			entries: []asmLayoutEntry{
				{"POLY_SIZE", int64(unsafe.Sizeof(polyEntry{})), "unsafe.Sizeof(polyEntry{})", false},
				{"POLY_VAL", int64(unsafe.Offsetof(polyEntry{}.val)), "unsafe.Offsetof(polyEntry{}.val)", false},
				{"POLY_EPOCH", int64(unsafe.Offsetof(polyEntry{}.epoch)), "unsafe.Offsetof(polyEntry{}.epoch)", false},
				{"POLY_SHAPEREF", int64(unsafe.Offsetof(polyEntry{}.shapeRef)), "unsafe.Offsetof(polyEntry{}.shapeRef)", false},
				{"POLY_TARGETSHAPE", int64(unsafe.Offsetof(polyEntry{}.targetShapeRef)), "unsafe.Offsetof(polyEntry{}.targetShapeRef)", false},
				{"POLY_SLOT", int64(unsafe.Offsetof(polyEntry{}.slot)), "unsafe.Offsetof(polyEntry{}.slot)", false},
				{"POLY_KIND", int64(unsafe.Offsetof(polyEntry{}.kind)), "unsafe.Offsetof(polyEntry{}.kind)", false},
				{"POLY_NOMETA", int64(unsafe.Offsetof(polyEntry{}.noMeta)), "unsafe.Offsetof(polyEntry{}.noMeta)", false},
				{"POLY_PROTOABSENT", int64(unsafe.Offsetof(polyEntry{}.protoAbsent)), "unsafe.Offsetof(polyEntry{}.protoAbsent)", false},
			},
		},
		{
			comment: fmt.Sprintf("tableHash layout (sizeof == %d)", unsafe.Sizeof(tableHash{})),
			entries: []asmLayoutEntry{
				{"THASH_NODESREF", int64(unsafe.Offsetof(tableHash{}.nodesRef)), "unsafe.Offsetof(tableHash{}.nodesRef)", false},
				{"THASH_LASTFREE", int64(unsafe.Offsetof(tableHash{}.lastfree)), "unsafe.Offsetof(tableHash{}.lastfree)", false},
				{"THASH_DICTGEN", int64(unsafe.Offsetof(tableHash{}.dictGen)), "unsafe.Offsetof(tableHash{}.dictGen)", false},
				{"THASH_LSIZE", int64(unsafe.Offsetof(tableHash{}.lsize)), "unsafe.Offsetof(tableHash{}.lsize)", false},
			},
		},
		{
			comment: fmt.Sprintf("hashNode layout (sizeof == %d)", unsafe.Sizeof(hashNode{})),
			entries: []asmLayoutEntry{
				{"HNODE_SIZE", int64(unsafe.Sizeof(hashNode{})), "unsafe.Sizeof(hashNode{})", false},
				{"HNODE_KEY", int64(unsafe.Offsetof(hashNode{}.key)), "unsafe.Offsetof(hashNode{}.key)", false},
				{"HNODE_VAL", int64(unsafe.Offsetof(hashNode{}.val)), "unsafe.Offsetof(hashNode{}.val)", false},
				{"HNODE_NEXT", int64(unsafe.Offsetof(hashNode{}.next)), "unsafe.Offsetof(hashNode{}.next)", false},
			},
		},
		{
			comment: "boundProto layout (!moeluaregcheck)",
			entries: []asmLayoutEntry{
				{"BP_INSNS", int64(unsafe.Offsetof(boundProto{}.insns)), "unsafe.Offsetof(boundProto{}.insns)", false},
				{"BP_CONSTS", int64(unsafe.Offsetof(boundProto{}.consts)), "unsafe.Offsetof(boundProto{}.consts)", false},
				{"BP_ICSLOTS", int64(unsafe.Offsetof(boundProto{}.icSlots)), "unsafe.Offsetof(boundProto{}.icSlots)", false},
				{"BP_IC", int64(unsafe.Offsetof(boundProto{}.ic)), "unsafe.Offsetof(boundProto{}.ic)", false},
				{"BP_NUMPARAMS", int64(unsafe.Offsetof(boundProto{}.numParams)), "unsafe.Offsetof(boundProto{}.numParams)", false},
				{"BP_MAXSTACK", int64(unsafe.Offsetof(boundProto{}.maxStack)), "unsafe.Offsetof(boundProto{}.maxStack)", false},
				{"BP_ISVARARG", int64(unsafe.Offsetof(boundProto{}.isVararg)), "unsafe.Offsetof(boundProto{}.isVararg)", false},
			},
		},
		{
			comment: fmt.Sprintf("callFrame layout (sizeof == %d)", unsafe.Sizeof(callFrame{})),
			entries: []asmLayoutEntry{
				{"CF_SIZE", int64(unsafe.Sizeof(callFrame{})), "unsafe.Sizeof(callFrame{})", false},
				{"CF_KIND", int64(unsafe.Offsetof(callFrame{}.kind)), "unsafe.Offsetof(callFrame{}.kind)", false},
				{"CF_CLREF", int64(unsafe.Offsetof(callFrame{}.clRef)), "unsafe.Offsetof(callFrame{}.clRef)", false},
				{"CF_VARARGTABREF", int64(unsafe.Offsetof(callFrame{}.varargTabRef)), "unsafe.Offsetof(callFrame{}.varargTabRef)", false},
				{"CF_BASE", int64(unsafe.Offsetof(callFrame{}.base)), "unsafe.Offsetof(callFrame{}.base)", false},
				{"CF_FUNCIDX", int64(unsafe.Offsetof(callFrame{}.funcIdx)), "unsafe.Offsetof(callFrame{}.funcIdx)", false},
				{"CF_PC", int64(unsafe.Offsetof(callFrame{}.pc)), "unsafe.Offsetof(callFrame{}.pc)", false},
				{"CF_NRESULTS", int64(unsafe.Offsetof(callFrame{}.nresults)), "unsafe.Offsetof(callFrame{}.nresults)", false},
				{"CF_NEXTRAARGS", int64(unsafe.Offsetof(callFrame{}.nextraargs)), "unsafe.Offsetof(callFrame{}.nextraargs)", false},
				{"CF_FINISH", int64(unsafe.Offsetof(callFrame{}.finish)), "unsafe.Offsetof(callFrame{}.finish)", false},
				{"CF_DIRTY", int64(unsafe.Offsetof(callFrame{}.dirty)), "unsafe.Offsetof(callFrame{}.dirty)", false},
				{"CF_ISTAILCALL", int64(unsafe.Offsetof(callFrame{}.isTailCall)), "unsafe.Offsetof(callFrame{}.isTailCall)", false},
				{"CF_EXTRAARGS", int64(unsafe.Offsetof(callFrame{}.extraArgs)), "unsafe.Offsetof(callFrame{}.extraArgs)", false},
				{"CF_OLDPC", int64(unsafe.Offsetof(callFrame{}.oldPC)), "unsafe.Offsetof(callFrame{}.oldPC)", false},
				{"FRAME_LUA", int64(frameLua), "frameLua", false},
				{"FINISH_NONE", int64(finishNone), "finishNone", false},
			},
		},
		{
			comment: "Thread layout",
			entries: []asmLayoutEntry{
				{"TH_SELF", int64(unsafe.Offsetof(Thread{}.self)), "unsafe.Offsetof(Thread{}.self)", false},
				{"TH_STACKLEN", int64(unsafe.Offsetof(Thread{}.stackLen)), "unsafe.Offsetof(Thread{}.stackLen)", false},
				{"TH_TOP", int64(unsafe.Offsetof(Thread{}.top)), "unsafe.Offsetof(Thread{}.top)", false},
				{"TH_HIGHSTACK", int64(unsafe.Offsetof(Thread{}.highStack)), "unsafe.Offsetof(Thread{}.highStack)", false},
				{"TH_FRAMESCAP", int64(unsafe.Offsetof(Thread{}.framesCap)), "unsafe.Offsetof(Thread{}.framesCap)", false},
				{"TH_NFRAME", int64(unsafe.Offsetof(Thread{}.nframe)), "unsafe.Offsetof(Thread{}.nframe)", false},
				{"TH_HIGHFRAMES", int64(unsafe.Offsetof(Thread{}.highFrames)), "unsafe.Offsetof(Thread{}.highFrames)", false},
			},
		},
		{
			comment: fmt.Sprintf("LuaString layout (sizeof == %d)", unsafe.Sizeof(LuaString{})),
			entries: []asmLayoutEntry{
				{"STR_KIND", int64(unsafe.Offsetof(LuaString{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Kind)), "unsafe.Offsetof(LuaString{}.hdr) + unsafe.Offsetof(arena.GCHeader{}.Kind)", false},
				{"STR_LEN", int64(unsafe.Offsetof(LuaString{}.Len)), "unsafe.Offsetof(LuaString{}.Len)", false},
				{"GCKIND_SHORTSTR", int64(gcKindShortStr), "gcKindShortStr", false},
			},
		},
		{
			comment: "VM stack headroom and bytecode immediate offsets",
			entries: []asmLayoutEntry{
				{"STACK_SLACK", int64(stackSlack), "stackSlack", false},
				{"OFFSET_SC", int64(bytecode.OffsetSC), "bytecode.OffsetSC", false},
				{"OFFSET_SBX", int64(bytecode.OffsetSBx), "bytecode.OffsetSBx", false},
				{"OFFSET_SJ", int64(bytecode.OffsetSJ), "bytecode.OffsetSJ", false},
			},
		},
	}
}

func formatAsmValue(e asmLayoutEntry) string {
	if e.hex {
		return fmt.Sprintf("0x%x", e.value)
	}
	return fmt.Sprintf("%d", e.value)
}

func renderAsmOffsetsHeader(groups []asmLayoutGroup) []byte {
	var b bytes.Buffer
	b.WriteString("// Code generated by internal/gen/layoutgen from internal/vm/asm_layout_spec.go; DO NOT EDIT.\n")
	b.WriteString("//\n")
	b.WriteString("// Shared memory layout offsets, tags, and exit codes for Plan 9 direct-threaded\n")
	b.WriteString("// bytecode interpreters (arm64 and amd64). Every constant here is verified at\n")
	b.WriteString("// compile time by internal/vm/asm_layout_assert_gen.go and checked by TestAsmOffsetsHeaderSync.\n")
	for _, g := range groups {
		b.WriteString("\n// ")
		b.WriteString(g.comment)
		b.WriteByte('\n')
		maxName := 0
		for _, e := range g.entries {
			if len(e.name) > maxName {
				maxName = len(e.name)
			}
		}
		for _, e := range g.entries {
			fmt.Fprintf(&b, "#define %-*s %s\n", maxName, e.name, formatAsmValue(e))
		}
	}
	return b.Bytes()
}

func renderAsmLayoutAssertions(groups []asmLayoutGroup) []byte {
	var b bytes.Buffer
	b.WriteString("// Code generated by internal/gen/layoutgen from internal/vm/asm_layout_spec.go; DO NOT EDIT.\n\n")
	b.WriteString("//go:build (arm64 || amd64) && !purego && !moeluafloatnil && !moeluafaithful && !moeluaregcheck && !layoutgen\n\n")
	b.WriteString("package vm\n\n")
	b.WriteString("import (\n")
	b.WriteString("\t\"unsafe\"\n\n")
	b.WriteString("\t\"github.com/yuchanns/moelua/internal/arena\"\n")
	b.WriteString("\t\"github.com/yuchanns/moelua/internal/bytecode\"\n")
	b.WriteString(")\n\n")
	b.WriteString("// Compile-time layout assertions matching internal/vm/asm_offsets.h byte-for-byte.\n")
	b.WriteString("const (\n")
	for i, g := range groups {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "\t// %s\n", g.comment)
		for _, e := range g.entries {
			val := formatAsmValue(e)
			fmt.Fprintf(&b, "\t_ = uint((%s) - %s)\n", e.expr, val)
			fmt.Fprintf(&b, "\t_ = uint(%s - (%s))\n", val, e.expr)
		}
	}
	b.WriteString("\n\t// Arena & Table flag invariants required by assembly bit tests\n")
	b.WriteString("\t_ = uint(arena.PageSize - (1 << arena.PageShift))\n")
	b.WriteString("\t_ = uint((1 << arena.PageShift) - arena.PageSize)\n")
	b.WriteString("\t_ = uint(arena.Align - (1 << arena.AlignShift))\n")
	b.WriteString("\t_ = uint((1 << arena.AlignShift) - arena.Align)\n")
	b.WriteString("\t_ = uint(arena.MarkBlack - (1 << arena.MarkBlackBit))\n")
	b.WriteString("\t_ = uint((1 << arena.MarkBlackBit) - arena.MarkBlack)\n")
	b.WriteString("\t_ = uint(tblFlagIsProto - (1 << tblFlagIsProtoBit))\n")
	b.WriteString("\t_ = uint((1 << tblFlagIsProtoBit) - tblFlagIsProto)\n")
	b.WriteString(")\n")
	return b.Bytes()
}
