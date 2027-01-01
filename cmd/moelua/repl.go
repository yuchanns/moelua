package main

import (
	"fmt"
	"io"
	"os"

	"github.com/chzyer/readline"
	"github.com/yuchanns/moelua"
)

type replInput struct {
	state  *moelua.State
	editor *readline.Instance
}

// Read one byte at a time so the editor does not retain input past the submitted
// line. Lua's io.read must see that input through the same buffered stdin reader.
type terminalInput struct {
	io.Reader
}

func (r terminalInput) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return r.Reader.Read(p)
}

func isStdinTerminal() bool {
	return readline.IsTerminal(int(os.Stdin.Fd()))
}

func newREPLInput(s *moelua.State) (*replInput, error) {
	r := &replInput{state: s}
	if isStdinTerminal() && readline.IsTerminal(int(os.Stdout.Fd())) {
		editor, err := readline.NewEx(&readline.Config{
			Stdin:        io.NopCloser(terminalInput{s.StdinReader()}),
			Stdout:       os.Stdout,
			Stderr:       os.Stderr,
			HistoryLimit: 100,
		})
		if err != nil {
			return nil, err
		}
		r.editor = editor
	}
	return r, nil
}

func (r *replInput) readLine(prompt string) (string, error) {
	if r.editor == nil {
		fmt.Fprint(os.Stdout, prompt)
		return r.state.ReadStdinLine()
	}
	r.editor.SetPrompt(prompt)
	return r.editor.Readline()
}
