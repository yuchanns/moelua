//go:build moeluafloatnil

package vm

import "math"

// PolarityName identifies the active Value polarity for benchmark reporting.
const PolarityName = "floatnil"

const (
	tagFloat uint64 = 0
	tagInt   uint64 = 1
)

// FloatValue constructs an unboxed full 64-bit float Value (tag == 0).
func FloatValue(f float64) Value { return Value{bits: math.Float64bits(f), tag: tagFloat} }

// IntValue constructs an unboxed full 64-bit integer Value (tag == 1).
func IntValue(i int64) Value { return Value{bits: uint64(i), tag: tagInt} }

func (v Value) IsFloat() bool { return v.tag == tagFloat }
func (v Value) IsInt() bool   { return v.tag == tagInt }

func (v Value) Float() float64 { return math.Float64frombits(v.bits) }
func (v Value) Int() int64     { return int64(v.bits) }

func bothInt(a, b Value) bool {
	return a.tag == tagInt && b.tag == tagInt
}

// bothFloat tests two operands in 1 OR + 1 JNZ.
func bothFloat(a, b Value) bool {
	return (a.tag | b.tag) == 0
}

// setInt stores an int64 with zero branches and zero Go GC write barrier.
func (v *Value) setInt(i int64) {
	v.bits = uint64(i)
	v.tag = tagInt
}

// setFloat stores a float64 with zero branches and zero Go GC write barrier.
func (v *Value) setFloat(f float64) {
	v.bits = math.Float64bits(f)
	v.tag = tagFloat
}
