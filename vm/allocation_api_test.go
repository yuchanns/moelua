package vm

import "testing"

func TestNewNativePreservesStaticReferenceUnderMemoryLimit(t *testing.T) {
	s := NewState()
	defer s.Close()
	static := s.GetGlobal("type")
	fn := s.AsNative(static)
	if fn == nil || !static.IsStaticNative() {
		t.Fatal("expected a static type builtin")
	}
	s.SetMemoryLimit(1)
	got, err := s.NewNative(fn)
	if err != nil || got != static {
		t.Fatalf("static reference = %v, %v; want %v", got, err, static)
	}
	got, err = s.NewNative(&NativeFunc{
		Name: "dynamic",
		Fn:   func(*State, []Value) ([]Value, error) { return nil, nil },
	})
	if !got.IsNil() || !isMemError(err) {
		t.Fatalf("dynamic allocation = %v, %v; want nil and memory error", got, err)
	}
}

func TestNewTableReturnsMemoryFailure(t *testing.T) {
	s := NewState()
	defer s.Close()
	s.SetMemoryLimit(1)
	table, err := s.NewTable(0, 8)
	if table != nil || !isMemError(err) {
		t.Fatalf("NewTable = %v, %v; want nil and memory error", table, err)
	}
}
