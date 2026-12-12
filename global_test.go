package moelua_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/yuchanns/moelua"
)

func TestGlobalMetamethods(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup string
	}{
		{
			"function",
			`existing = 11
local env = _G
local writes = {}
setmetatable(env, {
 __index = function(t, k)
  assert(t == env)
  collectgarbage("collect")
  if k == "missing" then return 23 end
 end,
 __newindex = function(t, k, v)
  assert(t == env)
  collectgarbage("collect")
  writes[#writes + 1] = { k, v }
 end
})
return function()
 assert(existing == 12)
 assert(rawget(env, "missing") == nil)
 assert(#writes == 2)
 assert(writes[1][1] == "missing" and writes[1][2] == 42)
 assert(writes[2][1] == "unseen_nil" and writes[2][2] == nil)
end`,
		},
		{
			"table",
			`existing = 11
local env = _G
local backing = { missing = 23 }
setmetatable(env, { __index = backing, __newindex = backing })
return function()
 assert(existing == 12)
 assert(backing.missing == 42)
 assert(rawget(env, "missing") == nil)
end`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := moelua.New()
			defer s.Close()
			result, err := s.DoString(tc.setup)
			if err != nil {
				t.Fatal(err)
			}
			verify, err := s.Pin(result[0])
			if err != nil {
				t.Fatal(err)
			}
			defer verify.Release()
			if got, err := s.GetGlobal("existing"); err != nil || got.Int() != 11 {
				t.Fatalf("existing = %v, %v", got, err)
			}
			if got, err := s.GetGlobal("missing"); err != nil || got.Int() != 23 {
				t.Fatalf("missing = %v, %v", got, err)
			}
			for _, entry := range []struct {
				name  string
				value moelua.Value
			}{
				{"existing", moelua.Int(12)}, {"missing", moelua.Int(42)}, {"unseen_nil", moelua.Nil()},
			} {
				if err := s.SetGlobal(entry.name, entry.value); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.Call(result[0]); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestGlobalMetamethodErrors(t *testing.T) {
	s := moelua.New()
	defer s.Close()
	if _, err := s.DoString(`
 setmetatable(_G, {
  __index = function() error("global read failed") end,
  __newindex = function() error("global write failed") end
 })
 `); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetGlobal("missing"); err == nil || !strings.Contains(err.Error(), "global read failed") {
		t.Fatalf("GetGlobal error = %v", err)
	}
	for _, value := range []moelua.Value{moelua.Int(1), moelua.Nil()} {
		if err := s.SetGlobal("missing", value); err == nil || !strings.Contains(err.Error(), "global write failed") {
			t.Fatalf("SetGlobal error = %v", err)
		}
	}
	if _, err := s.DoString(`setmetatable(_G, nil)`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGlobal("recovered", moelua.Int(9)); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetGlobal("recovered"); err != nil || got.Int() != 9 {
		t.Fatalf("recovered = %v, %v", got, err)
	}
	s.Close()
	if _, err := s.GetGlobal("closed"); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatal(err)
	}
	if err := s.SetGlobal("closed", moelua.Int(1)); !errors.Is(err, moelua.ErrStateClosed) {
		t.Fatal(err)
	}
}

func TestGlobalRegistryReplacement(t *testing.T) {
	s := moelua.New()
	defer s.Close()
	results, err := s.DoString(`
 local replacement = { direct = 17 }
 local backing = { missing = 29 }
 setmetatable(replacement, { __index = backing, __newindex = backing })
 debug.getregistry()[2] = replacement
 return function()
  assert(replacement.direct == 18)
  assert(backing.missing == 30)
  assert(rawget(_G, "direct") == nil)
 end
 `)
	if err != nil {
		t.Fatal(err)
	}
	verify, err := s.Pin(results[0])
	if err != nil {
		t.Fatal(err)
	}
	defer verify.Release()
	if got, err := s.GetGlobal("direct"); err != nil || got.Int() != 17 {
		t.Fatalf("%v, %v", got, err)
	}
	if got, err := s.GetGlobal("missing"); err != nil || got.Int() != 29 {
		t.Fatalf("%v, %v", got, err)
	}
	if err := s.SetGlobal("direct", moelua.Int(18)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGlobal("missing", moelua.Int(30)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call(results[0]); err != nil {
		t.Fatal(err)
	}
}

func TestGlobalKeyAllocationErrors(t *testing.T) {
	for _, operation := range []string{"get", "set", "set_nil"} {
		t.Run(operation, func(t *testing.T) {
			s := moelua.New()
			defer s.Close()
			s.CollectGarbage()
			s.SetMemoryLimit(s.MemoryUsage() + 1024)
			name := strings.Repeat("global-key", 8192)
			var err error
			switch operation {
			case "get":
				_, err = s.GetGlobal(name)
			case "set":
				err = s.SetGlobal(name, moelua.Int(1))
			case "set_nil":
				err = s.SetGlobal(name, moelua.Nil())
			}
			if err == nil || !strings.Contains(err.Error(), "not enough memory") {
				t.Fatalf("error = %v", err)
			}
			s.SetMemoryLimit(0)
			if got, err := s.GetGlobal(name); err != nil || !got.IsNil() {
				t.Fatalf("failed allocation changed global: %v, %v", got, err)
			}
			if err := s.SetGlobal(name, moelua.Int(7)); err != nil {
				t.Fatal(err)
			}
			if got, err := s.GetGlobal(name); err != nil || got.Int() != 7 {
				t.Fatalf("recovery: %v, %v", got, err)
			}
		})
	}
}

func TestGlobalMetamethodRoots(t *testing.T) {
	s := moelua.New()
	defer s.Close()
	results, err := s.DoString(`
 local saved
 setmetatable(_G, {
  __index = function(t, k)
   debug.getregistry()[2] = {}
   collectgarbage("collect")
   return k
  end,
  __newindex = function(t, k, v)
   collectgarbage("collect")
   saved = { k, v }
  end
 })
 return function() return saved[1], saved[2].marker end
 `)
	if err != nil {
		t.Fatal(err)
	}
	verify, err := s.Pin(results[0])
	if err != nil {
		t.Fatal(err)
	}
	defer verify.Release()
	value, err := s.NewTable(0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := value.SetString("marker", moelua.Int(73)); err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("uninterned-global-key-", 8)
	mark := s.Raw().PinTempMark()
	if err := s.SetGlobal(key, value.Value()); err != nil {
		t.Fatal(err)
	}
	checked, err := s.Call(results[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(checked) != 2 {
		t.Fatalf("setter results: %v", checked)
	}
	savedKey, ok := s.ToString(checked[0])
	if !ok || savedKey != key || checked[1].Int() != 73 {
		t.Fatalf("collected setter inputs: %v", checked)
	}
	got, err := s.GetGlobal(key)
	if err != nil {
		t.Fatal(err)
	}
	gotKey, ok := s.ToString(got)
	if !ok || gotKey != key {
		t.Fatalf("collected getter key: %v, %v", got, err)
	}
	if depth := s.Raw().PinTempMark(); depth != mark {
		t.Fatalf("temporary roots leaked: %d != %d", depth, mark)
	}
}
