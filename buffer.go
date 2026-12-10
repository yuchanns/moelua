package moelua

import "github.com/yuchanns/moelua/vm"

// Buffer is a streaming Lua 5.5.1 string builder matching lauxlib.h:luaL_Buffer.
// It implements io.Writer, io.ByteWriter, and io.StringWriter.
// Small payloads (<= 1024 B) stay inline without heap growth; larger payloads grow via
// State-accounted temporary memory and transfer ownership zero-copy into an external Lua
// string on Result / ResultSize without inflating collectgarbage("count").
type Buffer = vm.Buffer

// NewBuffer creates a streaming Buffer on s. If an initial size > 0 is given,
// space is reserved immediately (matching luaL_buffinitsize).
func (s *State) NewBuffer(size ...int) (*Buffer, error) {
	return s.vm.NewBuffer(size...)
}
