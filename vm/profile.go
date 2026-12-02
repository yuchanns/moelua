package vm

import (
	"strconv"
	"strings"
	"time"

	"github.com/yuchanns/moelua/internal/arena"
	"github.com/yuchanns/moelua/internal/profiling"
)

type executionProfile struct {
	session  *profiling.CPU
	span     profiling.CPUSpan
	lastWall time.Time
}

func (s *State) runPortableProfile(th *Thread, entryDepth int) error {
	if s.profile == nil && th.nframe > entryDepth {
		return s.runProfile(th, entryDepth, s.runHooked)
	}
	return s.runHooked(th, entryDepth)
}

// ProfileStack is called by this State's Arena on the executing goroutine.
func (s *State) ProfileStack() []profiling.Frame {
	if s.curRef == arena.NullRef {
		return nil
	}
	return s.profileStack(s.cur(), -1, -1)
}

func (s *State) profileStack(th *Thread, currentFrame, currentPC int) []profiling.Frame {
	frames := th.framesSlice(s.arena)
	stack := make([]profiling.Frame, 0, th.nframe)
	for i := th.nframe - 1; i >= 0; i-- {
		f := &frames[i]
		if f.kind != frameLua {
			continue
		}
		cl := s.frameClosure(f)
		p := s.boundProtoOf(cl).proto
		pc := f.pc - 1
		if i == currentFrame {
			pc = currentPC
		}
		name, _ := s.funcNameFromCall(th, i)
		if name == "" {
			if p.LineDefined == 0 {
				name = "main"
			} else {
				name = "function:" + strconv.Itoa(p.LineDefined)
			}
		}
		source := strings.TrimPrefix(p.Source, "@")
		stack = append(stack, profiling.Frame{Function: name, File: source, Line: int64(getFuncLine(p, pc)), StartLine: int64(p.LineDefined)})
	}
	return stack
}

// runProfile is entered only while collecting. The ordinary execution functions
// have no profiling defer or clock calls when collection is off.
func (s *State) runProfile(th *Thread, entryDepth int, run func(*Thread, int) error) error {
	p := &executionProfile{}
	s.profile = p
	defer func() {
		p.stop()
		s.profile = nil
	}()
	s.profilePoint(th, th.nframe-1, th.framesSlice(s.arena)[th.nframe-1].pc)
	return run(th, entryDepth)
}

func (p *executionProfile) stop() {
	if p.span != nil {
		p.span.End()
		p.span = nil
		p.session = nil
	}
}

// profilePoint refreshes the Lua snapshot used to annotate native Go CPU samples.
func (s *State) profilePoint(th *Thread, ci, pc int) {
	active := profiling.CurrentCPU.Load()
	p := s.profile
	if active != p.session {
		p.stop()
		if active != nil {
			p.session = active
			p.lastWall = time.Now()
			p.span = active.Enter(s.profileStack(th, ci, pc))
		}
		return
	}
	if active == nil {
		return
	}
	wall := time.Now()
	if wall.Sub(p.lastWall) < profiling.CPUPeriod {
		return
	}
	p.span.Sample(s.profileStack(th, ci, pc))
	p.lastWall = wall
}

// profilePoll keeps the disabled path small enough to inline in each interpreter.
func (s *State) profilePoll(th *Thread, ci, pc int) bool {
	return (profiling.CurrentCPU.Load() != nil || s.profile != nil) && s.profilePollActive(th, ci, pc)
}

func (s *State) profilePollActive(th *Thread, ci, pc int) bool {
	if s.profile == nil {
		th.framesSlice(s.arena)[ci].pc = pc
		return true
	}
	s.profilePoint(th, ci, pc)
	return false
}
