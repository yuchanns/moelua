package vm

import "testing"

// Root and WithMeta must tolerate shrinkMaps resetting an emptied map to nil
// (as an emergency GC inside checkMemWithRoots can) before they insert.
func TestShapeMapsNilAfterShrink(t *testing.T) {
	s := NewState()
	defer s.Close()
	sr := &s.shapes
	sr.metaRootsPeak, sr.metaTransPeak = 100, 100
	sr.shrinkMaps()
	if sr.metaRoots != nil || sr.metaTrans != nil {
		t.Fatalf("shrinkMaps kept empty maps: roots=%v trans=%v", sr.metaRoots, sr.metaTrans)
	}
	cl, err := s.LoadChunk([]byte(`
		local mt = {}
		local t = setmetatable({}, mt)
		t.a, t.b = 1, 2
		local u = setmetatable({x = 1, y = 2}, mt)
		return t.a + t.b + u.x + u.y
	`), "=shape_nil_maps")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Call(cl)
	if err != nil || len(res) != 1 || res[0].intVal() != 6 {
		t.Fatalf("res=%v err=%v", res, err)
	}
}
