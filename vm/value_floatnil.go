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

// IsFloat reports whether v is a Lua 64-bit float.
func (v Value) IsFloat() bool { return v.tag == tagFloat }

// IsInt reports whether v is a Lua 64-bit integer.
func (v Value) IsInt() bool { return v.tag == tagInt }

func (v Value) floatVal() float64 { return math.Float64frombits(v.bits) }
func (v Value) intVal() int64     { return int64(v.bits) }

// Float returns (f, true) if v is a Lua float, or (0, false) otherwise.
func (v Value) Float() (float64, bool) {
	if v.tag == tagFloat {
		return math.Float64frombits(v.bits), true
	}
	return 0, false
}

// Int returns (i, true) if v is a Lua integer, or (0, false) otherwise.
func (v Value) Int() (int64, bool) {
	if v.tag == tagInt {
		return int64(v.bits), true
	}
	return 0, false
}

func BothInt(a, b Value) bool {
	return a.tag == tagInt && b.tag == tagInt
}

// BothFloat tests two operands in 1 OR + 1 JNZ.
func BothFloat(a, b Value) bool {
	return (a.tag | b.tag) == 0
}

// setInt stores an int64 with zero branches and zero Go GC write barrier.
func (v *Value) setInt(i int64) {
	v.bits = uint64(i)
	v.tag = tagInt
}

// setIntBits stores an int64 into a slot known to already hold an int64.
func (v *Value) setIntBits(i int64) {
	v.bits = uint64(i)
}

// setFloat stores a float64 with zero branches and zero Go GC write barrier.
func (v *Value) setFloat(f float64) {
	v.bits = math.Float64bits(f)
	v.tag = tagFloat
}

// setFloatBits stores a float64 into a slot known to already hold a float64.
func (v *Value) setFloatBits(f float64) {
	v.bits = math.Float64bits(f)
}
