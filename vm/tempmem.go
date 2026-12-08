package vm

// tempMem charges native-side scratch memory (string builders, read buffers,
// compiler state) to the State, so the memory limit and GC pacing account for
// it while the native runs. Start one with s.beginTempMem and release it with
// defer; release is idempotent, so it may also be called early.
type tempMem struct {
	s     *State
	bytes int64
}

func (s *State) beginTempMem() tempMem { return tempMem{s: s} }

// check verifies that growing the scratch total to n bytes, plus overhead,
// fits the memory limit, without charging it.
func (t *tempMem) check(n, overhead int64) error {
	return t.s.checkMem(max(n-t.bytes, 0) + overhead)
}

// track charges the scratch total up to n bytes without a limit check.
func (t *tempMem) track(n int64) {
	if n > t.bytes {
		t.s.tempBytes += n - t.bytes
		t.bytes = n
	}
}

// reserve is check followed by track.
func (t *tempMem) reserve(n, overhead int64) error {
	if n <= t.bytes && overhead == 0 {
		return nil
	}
	if err := t.check(n, overhead); err != nil {
		return err
	}
	t.track(n)
	return nil
}

// release returns the charged bytes.
func (t *tempMem) release() {
	t.s.tempBytes -= t.bytes
	t.bytes = 0
}

// limitFunc returns reserve as a size-limit callback for luastdlib, compiler
// and bytecode, or nil when the State has no memory limit or AllocHook.
func (t *tempMem) limitFunc(overhead int64) func(int64) error {
	if !t.s.memCtrl {
		return nil
	}
	return func(n int64) error { return t.reserve(n, overhead) }
}
