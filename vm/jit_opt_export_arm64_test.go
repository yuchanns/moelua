//go:build !moeluanojit && !moeluafloatnil && !moeluafaithful && !moeluaregcheck

package vm

import (
	"github.com/yuchanns/moelua/bytecode"
	"github.com/yuchanns/moelua/internal/jit/ir"
)

// OptimizedLoops reports how many loops of p (excluding nested protos) the
// Tier-1 compiler lowers into optimized native loops.
func OptimizedLoops(p *bytecode.Proto, simd bool) int {
	return len(ir.OptimizeProto(p, &ir.Feedback{EnableSIMD: simd}, a64OptNumGPR, a64OptNumFP, a64OptMaxSpills))
}
